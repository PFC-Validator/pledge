package keeper_test

import (
	"fmt"
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// TestRandomSequences runs submits, fills, cancels, expiries and handler
// failures in random order. The context is never discarded, so an error that
// left a write behind would show.
func TestRandomSequences(t *testing.T) {
	outcomes := map[string]int{}
	for seed := int64(1); seed <= 60; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { randomSequence(t, rand.New(rand.NewSource(seed)), outcomes) })
	}
	// The run is worthless if some operation never got through or never failed.
	for _, op := range []string{"submit", "fill", "cancel", "expire"} {
		require.NotZero(t, outcomes[op+" ok"], op)
		require.NotZero(t, outcomes[op+" failed"], op)
	}
}

func randomSequence(t *testing.T, r *rand.Rand, outcomes map[string]int) {
	f := newFixture(t)
	var docs []types.IntentDoc
	var ids []string
	accounts := []account{f.funder, f.servicer, f.stranger}
	anyID := func() string {
		if len(ids) == 0 {
			return pledgeway.HashHex(nil)
		}
		return ids[r.Intn(len(ids))]
	}
	for step := 0; step < 70; step++ {
		f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + int64(r.Intn(3)))
		f.fund.fail, f.fund.failClosed = nil, nil
		switch r.Intn(6) {
		case 0:
			f.fund.fail = errBank
		case 1:
			f.fund.failClosed = errBank
		}
		before, events := f.state(), len(f.ctx.EventManager().Events())
		var op string
		var err error
		switch n := r.Intn(12); {
		case n < 3:
			op = "submit"
			name := fundType
			if r.Intn(3) > 0 {
				name = partType
			}
			d := f.doc(name, int64(1+r.Intn(20)))
			d.Deadline.Height = f.ctx.BlockHeight() + int64(r.Intn(40))
			if len(docs) > 0 && r.Intn(3) == 0 {
				old := docs[r.Intn(len(docs))]
				if r.Intn(2) == 0 {
					d = old
				} else {
					d.Nonce = old.Nonce
				}
			}
			var res *types.MsgSubmitIntentResponse
			res, err = f.msg.SubmitIntent(f.ctx, f.sign(f.funder, accounts[r.Intn(3)].addr, d))
			if err == nil && !res.Existing {
				docs, ids = append(docs, d), append(ids, res.IntentId)
			}
		case n < 9:
			op = "fill"
			quantity, id := int64(1+r.Intn(10)), anyID()
			if len(ids) > 0 && r.Intn(3) == 0 {
				quantity = f.intent(id).Remaining.Int64()
			}
			_, err = f.fill(accounts[r.Intn(3)], id, fmt.Sprintf("f%d", r.Intn(6)), quantity)
		case n < 10:
			op = "cancel"
			err = f.cancel(accounts[r.Intn(2)], anyID())
		default:
			op = "expire"
			err = f.expire(anyID())
		}
		if err != nil {
			outcomes[op+" failed"]++
			require.Equal(t, before, f.state(), "%s failed with %v and still wrote", op, err)
			require.Len(t, f.ctx.EventManager().Events(), events)
		} else {
			outcomes[op+" ok"]++
		}
		checkInvariants(f)
	}
}

func checkInvariants(f *fixture) {
	f.t.Helper()
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(f.t, err)
	require.NoError(f.t, g.Validate())
	paid := sdkmath.ZeroInt()
	for _, i := range g.Intents {
		used := sdkmath.ZeroInt()
		for _, fill := range g.Fills {
			if fill.IntentId == i.Id {
				used = used.Add(fill.Quantity)
			}
		}
		require.Equal(f.t, i.Doc.Quantity.String(), used.Add(i.Remaining).String())
		want := int64(1)
		if i.IsOpen() {
			want = 0
		}
		require.Equal(f.t, want, f.closedCalls(i.Id), "Closed calls for a %s intent", i.State)
		paid = paid.Add(used)
	}
	require.Equal(f.t, paid.Int64(), f.credit())
	require.Equal(f.t, len(g.Fills), f.count(types.EventFilled))
	require.Equal(f.t, len(g.Intents), f.count(types.EventOpened))
}
