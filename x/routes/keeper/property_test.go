package keeper_test

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	channeltypes "github.com/cosmos/ibc-go/v11/modules/core/04-channel/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/routes/types"
)

// TestRandomHistories mixes sends, outcomes, redeliveries, losses, retries
// and recoveries in any order. After each step the records must agree. At the
// end each request has been sent and paid for at most once.
func TestRandomHistories(t *testing.T) {
	for seed := range int64(20) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r := rand.New(rand.NewSource(seed)) //nolint:gosec // the test must repeat
			f := newFixture(t)
			var ids []string
			mints := map[string]string{}
			delivered := map[string]int{}
			var packets []channeltypes.Packet
			sent := map[string]uint64{}
			lost := int64(0)
			start := f.balance(addr(applicant)) + f.balance(types.SimulatedSupply())
			pick := func() string { return ids[r.Intn(len(ids))] }
			for range 150 {
				switch step := r.Intn(12); {
				case step == 0 || len(ids) == 0:
					id := fmt.Sprintf("acme/r%d", len(ids))
					if f.position().Paused {
						f.next()
						continue
					}
					if r.Intn(2) == 0 {
						f.open(f.terms(id, plainID, 40, 40, 0))
					} else {
						mints[id] = f.minted(id, 100, 60+r.Int63n(38), 2)
						f.next()
					}
					ids = append(ids, id)
				case step == 1:
					id := pick()
					_, _ = f.msg.ConfirmMint(f.ctx, &types.MsgConfirmMint{Signer: stranger, Request: id, Mint: mints[id]})
				case step <= 4:
					id := pick()
					res, err := f.msg.Dispatch(f.ctx, &types.MsgDispatch{Signer: operator, Request: id})
					if err != nil {
						continue
					}
					if s, ok := sent[id]; ok {
						require.Equal(t, s, res.Packet.Sequence, "sent twice")
						continue
					}
					require.False(t, f.position().Paused)
					sent[id] = res.Packet.Sequence
					packets = append(packets, f.packet(res.Packet.Sequence))
				case step <= 7 && len(packets) > 0:
					p := packets[r.Intn(len(packets))]
					id := ""
					for k, s := range sent {
						if s == p.Sequence {
							id = k
						}
					}
					was := f.get(id).Request.State
					outcome := []func() error{
						func() error { return f.ack(p, ackOK) }, func() error { return f.ack(p, ackError) }, func() error { return f.timeout(p) },
					}[r.Intn(3)]
					err := outcome()
					require.Equal(t, was == types.RequestState_REQUEST_STATE_IN_FLIGHT, err == nil, "an outcome counts once, paused or not")
					if err == nil && f.get(id).Request.State == types.RequestState_REQUEST_STATE_DELIVERED {
						delivered[id]++
					}
				case step <= 9:
					id := pick()
					was := f.get(id).Request
					_, err := f.recover(id)
					if was.State == types.RequestState_REQUEST_STATE_IN_FLIGHT || was.State == types.RequestState_REQUEST_STATE_AWAITING_MINT {
						require.Error(t, err)
					}
				case step == 10 && f.held() > 0 && r.Intn(4) == 0:
					f.lose(1)
					lost++
				default:
					f.ctx = f.ctx.WithBlockTime(f.ctx.BlockTime().Add(time.Hour))
					f.next()
				}
				f.sound()
				f.next()
			}
			require.Equal(t, start, f.balance(addr(applicant))+f.balance(types.SimulatedSupply())+f.held()+f.balance(escrow)+lost, "no money was made")
			unmatched := int64(0)
			for _, id := range ids {
				res := f.get(id)
				if mints[id] != "" && res.Request.State == types.RequestState_REQUEST_STATE_AWAITING_MINT {
					unmatched += 98
				}
				require.LessOrEqual(t, delivered[id], 1)
				require.Equal(t, res.Request.Ended(), res.Receipt != nil)
				if delivered[id] == 1 {
					require.Equal(t, types.Outcome_OUTCOME_DELIVERED, res.Receipt.Outcome)
				}
			}
			now := f.position().Now
			require.Equal(t, lost-unmatched, now.Expected.Sub(now.Balance).Int64())
		})
	}
}
