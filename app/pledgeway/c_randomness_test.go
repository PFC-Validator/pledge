package pledgeway_test

import (
	"encoding/hex"
	"fmt"
	"math/rand"
	"testing"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/randomness/beacon"
	randomnesskeeper "github.com/terra-money/core/v2/x/randomness/keeper"
	"github.com/terra-money/core/v2/x/randomness/randomnesstest"
	randomness "github.com/terra-money/core/v2/x/randomness/types"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
)

// cBeacon is a chain with a committee of four validators, of which three can
// finish a round. The votes that carry the shares are made here.
type cBeacon struct {
	*Chain
	epoch randomness.Epoch
	files []beacon.KeyFile
	who   []sdk.ConsAddress
}

func cCommittee() (who []sdk.ConsAddress, names []string) {
	for i := range 4 {
		a := sdk.ConsAddress(fmt.Appendf(nil, "c-validator%09d", i))
		who, names = append(who, a), append(names, a.String())
	}
	return who, names
}

func cNewBeacon(c *Chain) *cBeacon {
	c.t.Helper()
	b := &cBeacon{Chain: c}
	var names []string
	b.who, names = cCommittee()
	b.epoch, b.files = randomnesstest.Committee("c", ChainID, randomness.Epoch{Number: 1, ActivationHeight: c.Height() + 2, RoundInterval: 5}, 3, names...)
	c.OK(&randomness.MsgRegisterEpoch{Authority: c.Gov(), Epoch: b.epoch})
	c.NextBlock(2)
	return b
}

func (b *cBeacon) with(c *Chain) *cBeacon { n := *b; n.Chain = c; return &n }

// sign is a validator's share for a round, under any chain ID.
func (b *cBeacon) sign(validator int, chain string, epoch, round uint64) randomness.Share {
	b.t.Helper()
	secret, err := hex.DecodeString(b.files[validator].Secret)
	require.NoError(b.t, err)
	s, err := beacon.Sign(secret, randomness.Round{Epoch: epoch, Number: round, KeyId: b.epoch.KeyId}.Message(chain))
	require.NoError(b.t, err)
	return randomness.Share{Epoch: epoch, Round: round, Signature: s}
}

func (b *cBeacon) vote(validator int, shares ...randomness.Share) voteext.Vote {
	b.t.Helper()
	data, err := (&randomness.BeaconSlot{Shares: shares}).Marshal()
	require.NoError(b.t, err)
	return voteext.Vote{Validator: b.who[validator], Power: 1, Data: data}
}

// apply hands in the votes that were signed at the previous height.
func (b *cBeacon) apply(votes ...voteext.Vote) {
	b.t.Helper()
	require.NoError(b.t, b.App.Keepers.RandomnessKeeper.Slot().Apply(b.Ctx, voteext.Votes{Height: b.Height() - 1, TotalPower: 4, Votes: votes}))
}

func (b *cBeacon) request(draw, input string) *randomness.MsgRequestRandomness {
	return &randomness.MsgRequestRandomness{Requester: b.Actor("operator").String(), Draw: draw, InputCommitment: sum([]byte(input))}
}

func (b *cBeacon) round(n uint64) *randomness.QueryGetRoundResponse {
	b.t.Helper()
	res, err := randomnesskeeper.NewQueryServerImpl(b.App.Keepers.RandomnessKeeper).GetRound(b.Ctx, &randomness.QueryGetRoundRequest{Epoch: 1, Round: n})
	require.NoError(b.t, err)
	return res
}

func (b *cBeacon) draw(id string) *randomness.QueryGetDrawResponse {
	b.t.Helper()
	res, err := randomnesskeeper.NewQueryServerImpl(b.App.Keepers.RandomnessKeeper).GetDraw(b.Ctx, &randomness.QueryGetDrawRequest{Draw: id})
	require.NoError(b.t, err)
	return res
}

// RN1 and RN2: whatever three shares arrive first, in whatever order and over
// whatever heights, the output is the same. Everything else counts for nothing.
func TestC_AnyThreeSharesGiveOneOutput(t *testing.T) {
	c := New(t)
	NewR1(c)
	b := cNewBeacon(c)
	first := Must[randomness.MsgRequestRandomnessResponse](c, b.request("trade/one", "x")).Request
	n := first.Round
	require.Greater(t, first.CutoffHeight, c.Height())
	good := func(i int) randomness.Share { return b.sign(i, ChainID, 1, n) }
	b.apply(b.vote(0, good(0)), b.vote(1, good(1)), b.vote(2, good(2)))
	require.Empty(t, b.round(n).Received, "shares from before the cutoff")
	c.ToHeight(first.CutoffHeight + 1)
	b.apply(b.vote(0, good(0)), b.vote(1, good(1)), b.vote(2, good(2)))
	require.Empty(t, b.round(n).Received, "shares signed at the cutoff itself")
	c.NextBlock(1)

	flipped := good(2)
	flipped.Signature = append([]byte{}, flipped.Signature...)
	flipped.Signature[7] ^= 1
	b.apply(b.vote(0, good(0)), b.vote(0, good(0)), b.vote(1, good(0)), b.vote(1, b.sign(1, "Pledgeway-2", 1, n)), b.vote(1, b.sign(1, ChainID, 1, n+1)),
		b.vote(2, flipped), b.vote(3, good(2)), voteext.Vote{Validator: sdk.ConsAddress("a stranger to them__"), Power: 1, Data: b.vote(1, good(1)).Data})
	require.Equal(t, []uint32{0}, b.round(n).Received, "one valid share")

	// Two are not enough for as long as it takes, also after a restart.
	b.apply(b.vote(3, good(3)))
	c.NextBlock(50)
	b.apply(b.vote(3, good(3)), b.vote(0, good(0)))
	require.Equal(t, randomness.RoundStatus_ROUND_STATUS_PENDING, b.round(n).Round.Status)
	require.Empty(t, b.draw("trade/one").Seed)
	cRefused(c, b.request("trade/one", "y"), pledgeway.ErrConflict, "another input for the draw")

	outputs := map[string]bool{}
	for name, order := range map[string][][]int{
		"0 3 then 1": {{1}}, "0 3 then 2": {{2}}, "all": {{2, 1}}, "later": {{}, {2}},
	} {
		for _, restart := range []bool{false, true} {
			c.Fork(t, fmt.Sprint(name, restart), func(t *testing.T, c *Chain) {
				b := b.with(c)
				if restart {
					cRestart(c)
				}
				for _, step := range order {
					var votes []voteext.Vote
					for _, i := range step {
						votes = append(votes, b.vote(i, good(i)))
					}
					b.apply(votes...)
				}
				d := b.draw("trade/one")
				require.Equal(t, randomness.RoundStatus_ROUND_STATUS_READY, d.Status)
				outputs[hex.EncodeToString(d.Seed)+hex.EncodeToString(b.round(n).Round.Signature)] = true
				state := c.State("randomness")
				b.apply(b.vote(1, good(1)), b.vote(2, good(2)))
				require.Equal(t, state, c.State("randomness"), "a share after the end")
				require.True(t, Must[randomness.MsgRequestRandomnessResponse](c, b.request("trade/one", "x")).Existing)
				c.Fails(b.request("trade/one", "y"), pledgeway.ErrConflict)

				// A draw asked for now cannot use an output that is known.
				late := Must[randomness.MsgRequestRandomnessResponse](c, b.request("trade/two", "x")).Request
				require.Greater(t, late.CutoffHeight, c.Height())
				require.Greater(t, late.Round, n)
			})
		}
	}
	require.Len(t, outputs, 1, "the choice of shares changed the output")
}

// Random draws, shares of every kind, rounds and restarts. No round ends with
// fewer than three good shares, no output ever changes, and no draw is bound
// to a round whose shares could have existed.
func TestC_RandomBeacon(t *testing.T) {
	for _, seed := range cSeeds(61, 62) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { cRandomBeacon(t, rand.New(rand.NewSource(seed))) })
	}
}

func cRandomBeacon(t *testing.T, rng *rand.Rand) {
	c := New(t)
	NewR1(c)
	b := cNewBeacon(c)
	type round struct {
		cutoff int64
		have   map[int]bool
		output string
	}
	rounds := map[uint64]*round{}
	var numbers []uint64
	var draws []string
	counts := map[string]int{}
	for step := range 220 {
		switch op := rng.Intn(8); {
		case op < 2:
			res, err := Try[randomness.MsgRequestRandomnessResponse](c, b.request(fmt.Sprint("trade/d", step), fmt.Sprint(step)))
			if err != nil {
				require.ErrorIs(t, err, pledgeway.ErrLimit)
				break
			}
			require.Greater(t, res.Request.CutoffHeight, c.Height())
			if r := rounds[res.Request.Round]; r == nil {
				rounds[res.Request.Round] = &round{cutoff: res.Request.CutoffHeight, have: map[int]bool{}}
				numbers = append(numbers, res.Request.Round)
			} else {
				require.Empty(t, r.output, "step %d: a draw on a finished round", step)
			}
			draws = append(draws, res.Request.Draw)
		case op < 6 && len(numbers) > 0:
			n := numbers[max(len(numbers)-1-rng.Intn(4), 0)]
			r, i := rounds[n], rng.Intn(4)
			share, valid := b.sign(i, ChainID, 1, n), true
			switch rng.Intn(5) {
			case 0:
				share, valid = b.sign((i+1)%4, ChainID, 1, n), false
			case 1:
				share, valid = b.sign(i, "Pledgeway-2", 1, n), false
			}
			b.apply(b.vote(i, share))
			if valid && c.Height()-1 > r.cutoff && r.output == "" {
				r.have[i] = true
			}
			got := b.round(n)
			require.Equal(t, len(r.have) >= 3, got.Round.Status == randomness.RoundStatus_ROUND_STATUS_READY, "step %d", step)
			if len(r.have) >= 3 {
				out := hex.EncodeToString(got.Round.Output)
				if r.output == "" {
					r.output = out
					counts["ready"]++
				}
				require.Equal(t, r.output, out)
			} else {
				require.Len(t, got.Received, len(r.have))
				require.Empty(t, got.Round.Output)
			}
		case op == 6:
			c.NextBlock(1 + rng.Int63n(5))
		case op == 7 && rng.Intn(6) == 0:
			cRestart(c)
			counts["restarts"]++
		}
	}
	seeds := map[string]bool{}
	for _, id := range draws {
		d := b.draw(id)
		require.Equal(t, d.Status == randomness.RoundStatus_ROUND_STATUS_READY, len(d.Seed) > 0)
		if len(d.Seed) > 0 {
			require.False(t, seeds[string(d.Seed)], "two draws with one seed")
			seeds[string(d.Seed)] = true
		}
	}
	t.Log(counts, len(rounds), len(seeds))
	require.NotZero(t, counts["ready"])
}

// RN2: one audit for a funder and a period. Neither another list, another
// size nor a restart gives a second draw, and only what was funded is drawn.
func TestC_AuditIsDrawnOnce(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	var funded []string
	for i := range 6 {
		n := bFunded(r, fmt.Sprintf("P%d", i), "supplier", 110, 100, nil)
		funded = append(funded, n.Obligation)
	}
	b := cNewBeacon(c)
	period := c.Ctx.BlockTime().UTC().Format("2006-01")
	audit := func(period string, size uint32, ids ...string) *randomness.MsgCommitAudit {
		return &randomness.MsgCommitAudit{Requester: c.Actor("operator").String(), Namespace: r.NS, Funder: c.Actor("funder").String(), Period: period, SampleSize: size, Obligations: ids}
	}
	c.Fails(audit(period, 2, funded...), pledgeway.ErrState, "the month is not over")
	c.SkipTime(31 * 24 * time.Hour)
	c.NextBlock(1)
	c.Fails(audit(period, 2, append([]string{r.Obligation}, funded...)...), nil, "an obligation that is not funded")
	c.Fails(audit("2999-01", 2, funded...), nil, "a month to come")
	c.Fails(audit(period, 2, funded[1], funded[0]), nil, "out of order")
	c.Fails(audit(period, 2, funded[0], funded[0], funded[1]), nil, "twice")
	stranger := audit(period, 2, funded...)
	stranger.Requester = c.Actor("mallory").String()
	c.Fails(stranger, pledgeway.ErrUnauthorized)
	c.Fails(b.request(r.NS+"/"+randomness.AuditName(period, c.Actor("funder").String()), "x"), nil, "an audit's name by the other message")

	req := Must[randomness.MsgCommitAuditResponse](c, audit(period, 2, funded...)).Request
	again := func(c *Chain) {
		c.t.Helper()
		c.Fails(audit(period, 2, funded[:5]...), pledgeway.ErrConflict)
		c.Fails(audit(period, 3, funded...), pledgeway.ErrConflict)
		require.True(c.t, Must[randomness.MsgCommitAuditResponse](c, audit(period, 2, funded...)).Existing)
	}
	again(c)
	c.ToHeight(req.CutoffHeight + 2)
	for i := range 3 {
		b.apply(b.vote(i, b.sign(i, ChainID, 1, req.Round)))
	}
	sample := b.draw(req.Draw).Sample
	require.Len(t, sample, 2)
	require.NotEqual(t, sample[0], sample[1])
	cRestart(c)
	again(c)
	require.Equal(t, sample, b.draw(req.Draw).Sample)
}

// An audit names the month it is about. One that takes invoices funded later
// says something untrue, and gives as many draws over one list as there are
// months gone by.
func TestC_AuditOfAPastMonthTakesOnlyThatMonth(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	n := bFunded(r, "P0", "supplier", 110, 100, nil)
	cNewBeacon(c)
	c.Fails(&randomness.MsgCommitAudit{Requester: c.Actor("operator").String(), Namespace: r.NS, Funder: c.Actor("funder").String(), Period: "2001-01", SampleSize: 1, Obligations: []string{n.Obligation}},
		nil, "an invoice funded in 2027 in the audit of January 2001")
}
