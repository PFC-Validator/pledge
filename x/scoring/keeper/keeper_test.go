package keeper_test

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/scoring/types"
)

const (
	validators = types.Kind_KIND_VALIDATORS
	liquid     = types.Kind_KIND_POOLS
)

func TestSigningAndActive(t *testing.T) {
	f := newFixture(t)
	f.card(one(validators, types.Metric_METRIC_SIGNING, "0", "1"))
	active := one(validators, types.Metric_METRIC_ACTIVE, "0", "1")
	active.Id = "active"
	f.card(active)
	f.join("0.05", 1, 2)
	f.absent[2] = true
	f.blocks(5)
	f.absent[2] = false
	f.join("0.05", 3)
	f.close()
	require.Equal(t, "1.000000000000000000", f.value("card", val(1).String()))
	require.Equal(t, "0.500000000000000000", f.value("card", val(2).String()))
	require.Equal(t, uint32(5_000), f.scores("card")[val(2).String()].Score)
	require.Equal(t, "0.500000000000000000", f.value("active", val(3).String()))
	require.Equal(t, "1.000000000000000000", f.value("active", val(1).String()))
	// Who leaves keeps its numbers and loses its score.
	f.leave(2)
	f.close()
	s := f.scores("card")[val(2).String()]
	require.Zero(t, s.Score)
	require.Equal(t, "not in the active set", s.Refused)
	// The absences move out of the window, which is three periods long.
	f.join("0.05", 2)
	f.close()
	require.Equal(t, "0.750000000000000000", f.value("card", val(2).String()))
	f.close()
	require.Equal(t, "1.000000000000000000", f.value("card", val(2).String()))
}

// A cut on the eve of the publication hardly moves the average.
func TestCommissionIsAnAverage(t *testing.T) {
	f := newFixture(t)
	f.card(one(validators, types.Metric_METRIC_COMMISSION, "0.20", "0"))
	f.join("0.10", 1)
	f.blocks(9)
	require.NoError(t, f.k.Hooks().BeforeValidatorModified(f.ctx, val(1)))
	f.staking.rates[val(1).String()] = dec("0")
	f.close()
	require.Equal(t, "0.090000000000000000", f.value("card", val(1).String()))
	f.close()
	require.Equal(t, "0.045000000000000000", f.value("card", val(1).String()))
}

func TestSlashes(t *testing.T) {
	f := newFixture(t)
	c := one(validators, types.Metric_METRIC_SLASHES, "3", "0")
	c.Criteria[0].AtMost = ptr("1")
	f.card(c)
	f.join("0", 1)
	f.blocks(1)
	slash := func() { require.NoError(t, f.k.Hooks().BeforeValidatorSlashed(f.ctx, val(1), dec("0.01"))) }
	slash()
	f.close()
	require.Equal(t, uint32(6_666), f.scores("card")[val(1).String()].Score)
	slash()
	f.close()
	require.Contains(t, f.scores("card")[val(1).String()].Refused, "METRIC_SLASHES is above")
	f.close()
	f.close()
	require.Equal(t, uint32(6_666), f.scores("card")[val(1).String()].Score)
	// One that the chain never saw is no reason to fail a slash.
	require.NoError(t, f.k.Hooks().BeforeValidatorSlashed(f.ctx, val(9), dec("0.01")))
	require.NoError(t, f.k.Hooks().BeforeValidatorModified(f.ctx, val(9)))
}

func (f *fixture) open(id uint64) {
	now := f.ctx.BlockTime()
	f.proposals[id] = govv1.Proposal{Id: id, Status: govv1.StatusVotingPeriod, VotingStartTime: &now}
}

func (f *fixture) vote(id uint64, who ...int) {
	for _, i := range who {
		require.NoError(f, f.k.GovHooks().AfterProposalVote(f.ctx, id, sdk.AccAddress(val(i))))
	}
}

func (f *fixture) end(id uint64, status govv1.ProposalStatus) {
	p := f.proposals[id]
	p.Status = status
	f.proposals[id] = p
	require.NoError(f, f.k.GovHooks().AfterProposalVotingPeriodEnded(f.ctx, id))
}

func TestGovernanceParticipation(t *testing.T) {
	f := newFixture(t)
	f.card(one(validators, types.Metric_METRIC_GOVERNANCE, "0", "1"))
	f.join("0", 1, 2)
	f.blocks(1)
	// Without proposals there is nothing to mark, and the neutral mark counts.
	f.close()
	require.Empty(t, f.value("card", val(1).String()))
	require.Equal(t, uint32(4_000), f.scores("card")[val(1).String()].Score)

	f.open(1)
	f.blocks(1)
	f.join("0", 3)
	f.blocks(1)
	f.vote(1, 1, 1, 3, 7)
	// An expedited proposal that goes on as an ordinary one is not over.
	f.end(1, govv1.StatusVotingPeriod)
	f.vote(1, 2)
	f.end(1, govv1.StatusRejected)
	f.open(2)
	f.vote(2, 1)
	f.end(2, govv1.StatusPassed)
	f.close()
	require.Equal(t, "1.000000000000000000", f.value("card", val(1).String()))
	require.Equal(t, "0.500000000000000000", f.value("card", val(2).String()))
	// It was not there when the first one opened.
	require.Equal(t, "0.000000000000000000", f.value("card", val(3).String()))
	res, err := f.query.Validator(f.ctx, &types.QueryValidatorRequest{Validator: val(3).String()})
	require.NoError(t, err)
	require.Equal(t, uint64(1), res.Record.Proposals)

	// A cancelled proposal counts for nobody and leaves nothing behind.
	f.open(3)
	f.vote(3, 1)
	delete(f.proposals, 3)
	f.close()
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Empty(t, g.Ballots)
}

// During a change of its consensus key a validator signs with the old one.
func TestKeyRotation(t *testing.T) {
	f := newFixture(t)
	f.card(one(validators, types.Metric_METRIC_ACTIVE, "0", "1"))
	f.join("0", 1)
	f.blocks(3)
	old := sdk.ValAddress("an address of the past")[:20]
	f.staking.old[string(old)] = string(val(1))
	f.set = []sdk.ValAddress{old}
	f.blocks(3)
	f.set = []sdk.ValAddress{val(1)}
	f.close()
	require.Len(t, f.scores("card"), 1)
	require.Equal(t, "1.000000000000000000", f.value("card", val(1).String()))
	res, err := f.query.Validator(f.ctx, &types.QueryValidatorRequest{Validator: val(1).String()})
	require.NoError(t, err)
	require.Equal(t, int64(1_000+6*101), res.Record.ActiveSince)
}

// history is a second implementation that keeps everything and adds it up
// afterwards. The module has to agree with it whatever happens.
func TestValidatorsAgreeWithAPlainHistory(t *testing.T) {
	type day struct{ blocks, missed, proposals, votes, slashes uint64 }
	metrics := []types.Metric{
		types.Metric_METRIC_SIGNING, types.Metric_METRIC_GOVERNANCE, types.Metric_METRIC_COMMISSION, types.Metric_METRIC_ACTIVE, types.Metric_METRIC_SLASHES,
	}
	for seed := range uint64(12) {
		r := rand.New(rand.NewPCG(seed, 7))
		f := newFixture(t)
		c := one(validators, types.Metric_METRIC_SIGNING, "0", "1")
		c.LookbackPeriods, c.Criteria = 1+uint32(r.IntN(5)), nil
		for _, m := range metrics {
			c.Criteria = append(c.Criteria, types.Criterion{Metric: m, Floor: dec("0"), Target: dec("1"), WeightBps: 2_000, MaxWeightBps: 10_000})
		}
		f.card(c)
		const n = 6
		f.join("0.1", 0, 1, 2, 3)
		var days []map[int]*day
		var rates []map[int]sdkmath.LegacyDec
		first, blocks := map[int]int{}, []uint64{}
		since := map[int]time.Time{}
		votes := map[uint64]map[int]bool{}
		next := uint64(1)
		for range 25 {
			today, paid, length := map[int]*day{}, map[int]sdkmath.LegacyDec{}, uint64(0)
			get := func(i int) *day {
				if today[i] == nil {
					today[i], paid[i] = &day{}, sdkmath.LegacyZeroDec()
				}
				return today[i]
			}
			start := f.closed()
			for f.closed() == start {
				present := map[int]bool{}
				for i := range n {
					in := slices.ContainsFunc(f.set, func(v sdk.ValAddress) bool { return v.Equals(val(i)) })
					if in && len(f.set) > 1 && r.IntN(15) == 0 {
						f.leave(i)
						delete(since, i)
						in = false
					} else if !in && r.IntN(6) == 0 {
						f.join(f.rate(i), i)
						in = true
					}
					present[i] = in
					f.absent[i] = r.IntN(4) == 0
				}
				f.blocks(1)
				length++
				for i := range n {
					if !present[i] {
						continue
					}
					if _, ok := first[i]; !ok {
						first[i] = int(start) + 1
					}
					if _, ok := since[i]; !ok {
						since[i] = f.ctx.BlockTime()
					}
					d := get(i)
					d.blocks++
					paid[i] = paid[i].Add(dec(f.rate(i)))
					if f.absent[i] {
						d.missed++
					}
				}
				if f.closed() != start {
					break // What comes now belongs to the next period.
				}
				if i := r.IntN(n); present[i] && r.IntN(3) == 0 {
					require.NoError(t, f.k.Hooks().BeforeValidatorModified(f.ctx, val(i)))
					f.staking.rates[val(i).String()] = sdkmath.LegacyNewDecWithPrec(int64(r.IntN(100)), 2)
				}
				if i := r.IntN(n); first[i] > 0 && r.IntN(8) == 0 {
					require.NoError(t, f.k.Hooks().BeforeValidatorSlashed(f.ctx, val(i), dec("0.1")))
					get(i).slashes++
				}
				switch id := next - 1; r.IntN(5) {
				case 0:
					if votes[id] == nil {
						f.open(next)
						votes[next] = map[int]bool{}
						next++
					}
				case 1:
					if votes[id] != nil {
						i := r.IntN(n)
						f.vote(id, i)
						votes[id][i] = first[i] > 0
					}
				case 2:
					if votes[id] != nil {
						for i, at := range since {
							if present[i] && !at.After(*f.proposals[id].VotingStartTime) {
								get(i).proposals++
								if votes[id][i] {
									get(i).votes++
								}
							}
						}
						f.end(id, govv1.StatusPassed)
						delete(votes, id)
					}
				}
			}
			days, rates, blocks = append(days, today), append(rates, paid), append(blocks, length)
			got := f.scores("card")
			require.Len(t, got, len(first))
			for i := range first {
				var sum day
				all, commission := uint64(0), sdkmath.LegacyZeroDec()
				for j := max(0, len(days)-int(c.LookbackPeriods)); j < len(days); j++ {
					all += blocks[j]
					if d := days[j][i]; d != nil {
						sum.blocks, sum.missed, sum.proposals = sum.blocks+d.blocks, sum.missed+d.missed, sum.proposals+d.proposals
						sum.votes, sum.slashes, commission = sum.votes+d.votes, sum.slashes+d.slashes, commission.Add(rates[j][i])
					}
				}
				part := func(a, b uint64) string {
					if b == 0 {
						return ""
					}
					return sdkmath.LegacyNewDec(int64(a)).QuoInt64(int64(b)).String()
				}
				want := []string{part(sum.blocks-sum.missed, sum.blocks), part(sum.votes, sum.proposals), "", part(sum.blocks, all), sdkmath.LegacyNewDec(int64(sum.slashes)).String()}
				if sum.blocks > 0 {
					want[2] = commission.QuoInt64(int64(sum.blocks)).String()
				}
				line, ok := got[val(i).String()]
				require.True(t, ok)
				for m, w := range want {
					value := ""
					if v := line.Marks[m].Value; v != nil {
						value = v.String()
					}
					require.Equal(t, w, value, "seed %d, period %d, validator %d: %s", seed, len(days), i, metrics[m])
				}
			}
			if r.IntN(4) == 0 {
				f.reimport()
			}
		}
	}
}

func (f *fixture) rate(i int) string {
	if v, ok := f.staking.rates[val(i).String()]; ok {
		return v.String()
	}
	return "0.1"
}

// Records of the past go away when nothing in the history needs them.
func TestHistoryIsPruned(t *testing.T) {
	f := newFixture(t)
	f.card(one(validators, types.Metric_METRIC_ACTIVE, "0", "1"))
	f.join("0", 1, 2)
	f.close()
	f.leave(2)
	for range 11 {
		f.close()
	}
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Len(t, g.Validators, 1)
	require.Len(t, g.Periods, 6)
	require.Len(t, g.ValidatorSnapshots, 7)
	require.Len(t, g.Publications, 6)
	// It comes back as a new one, and old numbers do not count against it.
	f.join("0", 2)
	f.close()
	require.Equal(t, "0.333333333333333333", f.value("card", val(2).String()))
	f.reimport()
}

func TestPeriodLength(t *testing.T) {
	f := newFixture(t)
	length := func(n uint64) {
		p := types.DefaultParams()
		p.PeriodBlocks, p.SampleBlocks = n, 1
		_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: p})
		require.NoError(t, err)
	}
	next := func() int64 {
		res, err := f.query.Status(f.ctx, nil)
		require.NoError(t, err)
		return res.State.NextHeight - f.ctx.BlockHeight()
	}
	f.join("0", 1)
	length(100)
	require.EqualValues(t, 10, next(), "a longer one waits")
	f.close()
	require.EqualValues(t, 100, next())
	f.blocks(50)
	length(20)
	require.EqualValues(t, 20, next())
	length(40)
	require.EqualValues(t, 20, next())
}

func TestMinPeriods(t *testing.T) {
	f := newFixture(t)
	c := one(validators, types.Metric_METRIC_SIGNING, "0", "1")
	c.MinPeriods = 2
	f.card(c)
	f.join("0", 1)
	f.close()
	require.Contains(t, f.scores("card")[val(1).String()].Refused, "too short")
	_, _, err := f.k.ScoresAt(f.ctx, "card", f.ctx.BlockHeight())
	require.ErrorIs(t, err, pledgeway.ErrHeld)
	f.close()
	require.Equal(t, uint32(10_000), f.scores("card")[val(1).String()].Score)
}

// What was published never changes, and a consumer that is late still gets
// the scores that were valid then.
func TestScoresAtAHeight(t *testing.T) {
	f := newFixture(t)
	f.card(one(validators, types.Metric_METRIC_SIGNING, "0", "1"))
	f.join("0", 1)
	_, _, err := f.k.ScoresAt(f.ctx, "card", f.ctx.BlockHeight())
	require.ErrorIs(t, err, pledgeway.ErrNotFound)
	f.close()
	h := f.ctx.BlockHeight()
	f.absent[1] = true
	f.close()
	for height, want := range map[int64]uint32{h: 10_000, h + 9: 10_000, h + 10: 5_000, h + 100: 5_000} {
		_, scores, err := f.k.ScoresAt(f.ctx, "card", height)
		require.NoError(t, err)
		require.Equal(t, want, scores[0].Score, "at %d", height)
	}
	_, _, err = f.k.ScoresAt(f.ctx, "card", h-1)
	require.ErrorIs(t, err, pledgeway.ErrNotFound)
	require.NoError(t, f.k.CheckScorecard(f.ctx, "card", validators))
	require.ErrorIs(t, f.k.CheckScorecard(f.ctx, "card", liquid), pledgeway.ErrState)
	require.ErrorIs(t, f.k.CheckScorecard(f.ctx, "none", liquid), pledgeway.ErrNotFound)
}

func two() types.Scorecard {
	c := one(validators, types.Metric_METRIC_SIGNING, "0", "1")
	c.Criteria[0].WeightBps, c.Criteria[0].MinWeightBps, c.Criteria[0].MaxWeightBps = 6_000, 5_000, 8_000
	c.Criteria = append(c.Criteria, types.Criterion{Metric: types.Metric_METRIC_RATING, Floor: dec("0"), Target: dec("5"), WeightBps: 4_000, MinWeightBps: 1_000, MaxWeightBps: 5_000})
	c.Steward, c.StewardUntilHeight, c.NoticeBlocks = steward, 200, 15
	return c
}

func weights(a, b uint32) []types.MetricWeight {
	return []types.MetricWeight{{Metric: types.Metric_METRIC_SIGNING, Bps: a}, {Metric: types.Metric_METRIC_RATING, Bps: b}}
}

func TestStewardWeights(t *testing.T) {
	f := newFixture(t)
	f.card(two())
	f.join("0", 1)
	set := func(who string, a, b uint32) error {
		_, err := f.msg.SetWeights(f.ctx, &types.MsgSetWeights{Signer: who, Scorecard: "card", Weights: weights(a, b)})
		return err
	}
	f.refused(pledgeway.ErrUnauthorized, func() error { return set(stranger, 5_000, 5_000) })
	f.refused(pledgeway.ErrUnauthorized, func() error { return set("", 5_000, 5_000) })
	f.refused(nil, func() error { return set(steward, 8_001, 1_999) })
	f.refused(nil, func() error { return set(steward, 5_000, 4_999) })
	f.close()
	score := func() uint32 { return f.scores("card")[val(1).String()].Score }
	require.Equal(t, uint32(6_000), score())
	// A steward's weights wait for the notice.
	require.NoError(t, set(steward, 8_000, 2_000))
	f.close()
	require.Equal(t, uint32(6_000), score())
	f.close()
	require.Equal(t, uint32(8_000), score())
	card, err := f.k.GetScorecard(f.ctx, "card")
	require.NoError(t, err)
	require.Nil(t, card.NextWeights)
	require.Equal(t, uint64(2), card.Revision)
	// Governance does not wait, and drops what the steward has waiting.
	require.NoError(t, set(steward, 7_000, 3_000))
	require.NoError(t, set(gov, 5_000, 5_000))
	f.close()
	f.close()
	require.Equal(t, uint32(5_000), score())
	// Governance is held to the ranges too, which it can change.
	f.refused(nil, func() error { return set(gov, 9_000, 1_000) })
	// The authority ends by itself.
	for f.ctx.BlockHeight() < 199 {
		f.blocks(1)
	}
	require.NoError(t, set(steward, 6_000, 4_000))
	f.blocks(1)
	f.refused(pledgeway.ErrUnauthorized, func() error { return set(steward, 7_000, 3_000) })
	// Governance can end it at any time, with whatever is waiting.
	c := two()
	c.Steward, c.StewardUntilHeight = "", 0
	f.card(c)
	card, err = f.k.GetScorecard(f.ctx, "card")
	require.NoError(t, err)
	require.Nil(t, card.NextWeights)
	require.Equal(t, uint64(4), card.Revision)
}

func TestStewardCanDoNothingElse(t *testing.T) {
	f := newFixture(t)
	f.card(two())
	for name, do := range map[string]func() error{
		"scorecard": func() error {
			_, err := f.msg.SetScorecard(f.ctx, &types.MsgSetScorecard{Authority: steward, Scorecard: two()})
			return err
		},
		"remove": func() error {
			_, err := f.msg.RemoveScorecard(f.ctx, &types.MsgRemoveScorecard{Authority: steward, Scorecard: "card"})
			return err
		},
		"pools": func() error {
			_, err := f.msg.SetPools(f.ctx, &types.MsgSetPools{Authority: steward})
			return err
		},
		"alliance": func() error {
			_, err := f.msg.SetAllianceGauge(f.ctx, &types.MsgSetAllianceGauge{Authority: steward})
			return err
		},
		"params": func() error {
			_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: steward, Params: types.DefaultParams()})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) { f.refused(pledgeway.ErrUnauthorized, do) })
	}
}

func TestRatings(t *testing.T) {
	f := newFixture(t)
	f.card(two())
	f.join("0", 1)
	f.blocks(1)
	rate := func(who string, subject sdk.ValAddress, rating uint32, blocks uint64) error {
		_, err := f.msg.Rate(f.ctx, &types.MsgRate{Signer: who, Scorecard: "card", Subject: subject.String(), Rating: rating, Evidence: "https://example.com/report", Blocks: blocks})
		return err
	}
	f.refused(pledgeway.ErrUnauthorized, func() error { return rate(stranger, val(1), 5, 10) })
	f.refused(pledgeway.ErrNotFound, func() error { return rate(steward, val(2), 5, 10) })
	f.refused(nil, func() error { return rate(steward, val(1), 6, 10) })
	f.refused(nil, func() error { return rate(steward, val(1), 5, 0) })
	f.refused(pledgeway.ErrNotFound, func() error { return rate(steward, val(1), 0, 0) })
	require.NoError(t, rate(steward, val(1), 3, 10))
	f.close()
	score := func() uint32 { return f.scores("card")[val(1).String()].Score }
	require.Equal(t, uint32(6_000+2_400), score())
	// It expires, and is gone.
	f.close()
	require.Equal(t, uint32(6_000), score())
	res, err := f.query.Ratings(f.ctx, &types.QueryRatingsRequest{Scorecard: "card"})
	require.NoError(t, err)
	require.Empty(t, res.Ratings)
	// What governance said stands until it expires.
	require.NoError(t, rate(steward, val(1), 5, 30))
	require.NoError(t, rate(gov, val(1), 1, 5))
	f.refused(pledgeway.ErrUnauthorized, func() error { return rate(steward, val(1), 5, 30) })
	f.refused(pledgeway.ErrUnauthorized, func() error { return rate(steward, val(1), 0, 0) })
	f.blocks(5)
	require.NoError(t, rate(steward, val(1), 5, 30))
	require.NoError(t, rate(steward, val(1), 0, 0))
	f.reimport()
	// A card without the criterion takes none.
	c := one(validators, types.Metric_METRIC_SIGNING, "0", "1")
	c.Id = "plain"
	f.card(c)
	_, err = f.msg.Rate(f.ctx, &types.MsgRate{Signer: gov, Scorecard: "plain", Subject: val(1).String(), Rating: 1, Evidence: "x", Blocks: 1})
	require.ErrorIs(t, err, pledgeway.ErrState)
}

func TestScorecardLifecycle(t *testing.T) {
	f := newFixture(t, func(p *types.Params) { p.MaxScorecards = 2 })
	f.card(two())
	f.join("0", 1)
	f.close()
	set := func(c types.Scorecard) error {
		_, err := f.msg.SetScorecard(f.ctx, &types.MsgSetScorecard{Authority: gov, Scorecard: c})
		return err
	}
	c := two()
	c.Kind = liquid
	c.Criteria[0].Metric = types.Metric_METRIC_DEPTH
	f.refused(pledgeway.ErrConflict, func() error { return set(c) })
	c.Id = "pools"
	require.NoError(t, set(c))
	c.Id = "more"
	f.refused(pledgeway.ErrLimit, func() error { return set(c) })
	c = two()
	c.Revision = 1
	f.refused(nil, func() error { return set(c) })
	c = two()
	c.StewardUntilHeight = f.ctx.BlockHeight()
	f.refused(nil, func() error { return set(c) })
	// Parameters have to fit the cards.
	p := types.DefaultParams()
	p.MaxScorecards = 1
	f.refused(pledgeway.ErrLimit, func() error {
		_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: p})
		return err
	})
	p.MaxScorecards, p.MaxLookbackPeriods = 2, 2
	f.refused(nil, func() error {
		_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: p})
		return err
	})
	for _, id := range []string{"card", "pools"} {
		_, err := f.msg.RemoveScorecard(f.ctx, &types.MsgRemoveScorecard{Authority: gov, Scorecard: id})
		require.NoError(t, err)
	}
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Len(t, g.Publications, 3, "one with scores, and the end of each")
	require.Empty(t, g.Scorecards)
	f.reimport()
}

// What a preview says is what the publication says with those weights, and it
// leaves no trace.
func TestPreview(t *testing.T) {
	f := newFixture(t)
	f.card(two())
	f.join("0", 1, 2, 3)
	f.absent[2] = true
	f.close()
	preview := func(w []types.MetricWeight) []types.Score {
		res, err := f.query.Preview(f.ctx, &types.QueryPreviewRequest{Scorecard: "card", Weights: w})
		require.NoError(t, err)
		require.Equal(t, uint64(1), res.Period)
		return res.Scores
	}
	published, err := f.query.Scores(f.ctx, &types.QueryScoresRequest{Scorecard: "card", Period: 1})
	require.NoError(t, err)
	require.Equal(t, published.Scores, preview(nil))
	require.Equal(t, val(2).String(), published.Scores[2].Subject, "the best come first")
	require.Equal(t, uint32(8_000), preview(weights(8_000, 2_000))[0].Score)
	_, err = f.query.Preview(f.ctx, &types.QueryPreviewRequest{Scorecard: "card", Weights: weights(9_000, 1_000)})
	require.Error(t, err)
	again, err := f.query.Scores(f.ctx, &types.QueryScoresRequest{Scorecard: "card"})
	require.NoError(t, err)
	require.Equal(t, published, again)
}

// A commit without votes, a signer that nobody knows and a failure inside the
// module all leave the chain running.
func TestNothingStopsTheChain(t *testing.T) {
	f := newFixture(t)
	f.card(one(validators, types.Metric_METRIC_SIGNING, "0", "1"))
	f.blocks(3)
	f.set = []sdk.ValAddress{val(8)}
	f.blocks(3)
	f.join("0", 1)
	f.close()
	require.Len(t, f.scores("card"), 1)
	f.ctx.KVStore(f.keys[types.StoreKey]).Set([]byte{2}, []byte{0xff})
	require.NotPanics(t, func() {
		f.k.BeginBlocker(f.ctx.WithVoteInfos([]abci.VoteInfo{{Validator: abci.Validator{Address: val(1)}, BlockIdFlag: cmtproto.BlockIDFlagCommit}}))
	})
	require.NoError(t, f.k.Hooks().BeforeValidatorModified(f.ctx, val(1)))
}

func TestGenesisRefusals(t *testing.T) {
	f := newFixture(t)
	f.card(two())
	f.join("0", 1)
	f.pools["acme/a"] = reading(1, 2, 1, 0)
	f.watch(types.Pool{Id: "acme/a"})
	f.blocks(1)
	f.open(1)
	f.vote(1, 1)
	f.close()
	f.reimport()
	for name, spoil := range map[string]func(*types.GenesisState){
		"no state":    func(g *types.GenesisState) { g.State = nil },
		"no period":   func(g *types.GenesisState) { g.State.Period = 0 },
		"card twice":  func(g *types.GenesisState) { g.Scorecards = append(g.Scorecards, g.Scorecards[0]) },
		"no revision": func(g *types.GenesisState) { g.Scorecards[0].Revision = 0 },
		"unknown rating": func(g *types.GenesisState) {
			g.Ratings = []types.Rating{{Scorecard: "x", Subject: "y", Rating: 1, Evidence: "z", Rater: gov, ExpiresHeight: 1}}
		},
		"validator twice": func(g *types.GenesisState) { g.Validators = append(g.Validators, g.Validators[0]) },
		"from the future": func(g *types.GenesisState) { g.Validators[0].FirstPeriod = 9 },
		"votes":           func(g *types.GenesisState) { g.Validators[0].Votes = 9 },
		"pool unwatched":  func(g *types.GenesisState) { g.PoolRecords[0].Pool = "acme/b" },
		"pool missing":    func(g *types.GenesisState) { g.PoolRecords = nil },
		"open period":     func(g *types.GenesisState) { g.Periods[0].Period = 2 },
		"snapshot":        func(g *types.GenesisState) { g.ValidatorSnapshots[0].Period = 2 },
		"publication":     func(g *types.GenesisState) { g.Publications[0].Publication.Kind = liquid },
		"of no kind":      func(g *types.GenesisState) { g.Publications[0].Publication.Kind = 0 },
		"scores to come":  func(g *types.GenesisState) { g.Publications[0].Publication.Period = 2 },
		"score":           func(g *types.GenesisState) { g.Publications[0].Scores[0].Score = 10_001 },
		"ballot":          func(g *types.GenesisState) { g.Ballots[0].Validator = "x" },
		"gauge":           func(g *types.GenesisState) { g.AllianceGauge.Scorecard = "card" },
	} {
		g, err := f.k.ExportGenesis(f.ctx)
		require.NoError(t, err)
		require.NoError(t, g.Validate())
		spoil(g)
		require.Error(t, g.Validate(), name)
	}
}
