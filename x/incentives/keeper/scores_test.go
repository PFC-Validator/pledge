package keeper_test

import (
	"testing"

	"cosmossdk.io/collections"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/incentives/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	scoringtypes "github.com/terra-money/core/v2/x/scoring/types"
)

func (f *fixture) publish(height int64, scores map[string]uint32) {
	var out []scoringtypes.Score
	for lp, s := range scores {
		out = append(out, scoringtypes.Score{Subject: "acme/" + lp, LpDenom: lp, Score: s})
	}
	f.scores.Publish("pools", height, out...)
}

func scoredPlan(emissions string, idle uint32, weights ...types.Weight) types.Plan {
	p := plan(emissions, idle, weights...)
	p.Scorecard = "pools"
	return p
}

func (f *fixture) receipt(epoch uint64) types.EpochReceipt {
	f.Helper()
	r, err := f.k.Receipts.Get(f.ctx, collections.Join3(program, epoch, "uaa"))
	require.NoError(f, err)
	return r
}

func (f *fixture) advance() {
	f.Helper()
	f.ok(f.msg.Advance(f.ctx, &types.MsgAdvance{Signer: stranger, Program: program}))
}

func TestRewardsFollowScores(t *testing.T) {
	f := newFixture(t)
	f.scores.Card("pools", scoringtypes.Kind_KIND_POOLS)
	f.scores.Card("validators", scoringtypes.Kind_KIND_VALIDATORS)
	one, two := f.gauge("lp1"), f.gauge("lp2")
	res, err := f.msg.AddGauge(f.ctx, &types.MsgAddGauge{Owner: owner, Program: program, LpDenom: "lp3", MinBps: 1_000, MaxBps: 5_000})
	f.ok(res, err)
	three := res.Gauge
	f.fund("1000000uaa")
	p := scoredPlan("100000uaa", 1_000, weight(one, 4_000, 1_000), weight(two, 4_000, 1_000), weight(three, 1_000, 1_000))
	for card, want := range map[string]error{"none": pledgeway.ErrNotFound, "validators": pledgeway.ErrState} {
		bad := p
		bad.Scorecard = card
		f.refused(want, func() (any, error) {
			return f.msg.SchedulePlan(f.ctx, &types.MsgSchedulePlan{Owner: owner, Program: program, Plan: bad})
		})
	}
	f.schedule(p)
	for _, g := range []uint64{one, two, three} {
		f.stake(alice, g, 1_000)
	}
	// Epoch 1 has no scores, so the plan's own weights divide it. Epoch 2 has
	// 6000 to 2000, and the third gauge without a score gets its least. In
	// epoch 3 the third would get more than its most.
	f.publish(150, map[string]uint32{"lp1": 6_000, "lp2": 2_000, "lp3": 0})
	f.publish(210, map[string]uint32{"lp1": 1_000, "lp2": 1_000, "lp3": 9_000})
	want := map[uint64][3]int64{1: {40_000, 40_000, 10_000}, 2: {60_000, 20_000, 10_000}, 3: {20_000, 20_000, 50_000}}
	paid := [3]int64{}
	for epoch := uint64(1); epoch <= 3; epoch++ {
		f.at(int64(epoch+1)*100 - 1)
		f.at(int64(epoch+1) * 100)
		f.advance()
		for i, g := range []uint64{one, two, three} {
			got := f.claim(alice, g)
			require.InDelta(t, want[epoch][i], got, 1, "epoch %d, gauge %d", epoch, g)
			paid[i] += got
		}
		require.Equal(t, epoch-1, f.receipt(epoch).ScorePeriod)
	}
	f.reimport()
}

// It does not matter when a cutoff is processed: later scores do not reach
// back.
func TestLateCutoffsUseTheScoresOfTheirTime(t *testing.T) {
	run := func(late bool) [2]int64 {
		f := newFixture(t)
		f.scores.Card("pools", scoringtypes.Kind_KIND_POOLS)
		one, two := f.gauge("lp1"), f.gauge("lp2")
		f.fund("1000000uaa")
		f.schedule(scoredPlan("100000uaa", 0, weight(one, 5_000, 1_000), weight(two, 5_000, 1_000)))
		f.stake(alice, one, 1_000)
		f.stake(bob, two, 1_000)
		f.publish(100, map[string]uint32{"lp1": 3_000, "lp2": 1_000})
		if !late {
			f.at(150)
			f.advance()
		}
		f.publish(200, map[string]uint32{"lp1": 1_000, "lp2": 4_000})
		if !late {
			f.at(230)
			f.advance()
		}
		f.publish(260, map[string]uint32{"lp1": 9_000, "lp2": 0})
		f.at(299)
		f.advance()
		return [2]int64{f.claim(alice, one), f.claim(bob, two)}
	}
	now := run(false)
	require.InDelta(t, 75_000+19_800, now[0], 1)
	require.Equal(t, now, run(true))
}

// The caps of the plan hold for a gauge that the scores favor, and what it
// cannot earn stays in the budget.
func TestScoresDoNotLiftTheCaps(t *testing.T) {
	f := newFixture(t)
	f.scores.Card("pools", scoringtypes.Kind_KIND_POOLS)
	one, two := f.gauge("lp1"), f.gauge("lp2")
	f.fund("100000uaa")
	f.schedule(scoredPlan("100000uaa", 0, weight(one, 0, 2), weight(two, 10_000, 2)))
	f.stake(alice, one, 1_000)
	f.publish(90, map[string]uint32{"lp1": 10_000, "lp2": 0})
	f.at(200)
	f.advance()
	require.InDelta(t, 2_000, f.claim(alice, one), 1)
	// A retired gauge gets nothing, and the other one what it had.
	f.ok(f.msg.RetireGauge(f.ctx, &types.MsgRetireGauge{Owner: owner, Program: program, Gauge: one}))
	f.publish(250, map[string]uint32{"lp1": 10_000, "lp2": 1})
	f.stake(bob, two, 1_000)
	f.at(400)
	f.advance()
	require.InDelta(t, 2_000, f.claim(bob, two), 1)
	require.Zero(t, f.claim(alice, one))
}

// A gauge that was not scored did not earn a zero, and scores of others do not
// say where the rewards belong. Then the plan's own weights are used.
func TestScoresThatSayNothingHere(t *testing.T) {
	for name, scores := range map[string]map[string]uint32{
		"one is missing":  {"lp1": 9_000},
		"only of another": {"lp1": 0, "lp2": 0, "other": 1},
		"nobody":          {"lp1": 0, "lp2": 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.scores.Card("pools", scoringtypes.Kind_KIND_POOLS)
			one, two := f.gauge("lp1"), f.gauge("lp2")
			f.fund("1000000uaa")
			f.schedule(scoredPlan("100000uaa", 0, weight(one, 6_000, 1_000), weight(two, 4_000, 1_000)))
			f.stake(alice, one, 1_000)
			f.stake(bob, two, 1_000)
			f.publish(100, scores)
			f.at(200)
			f.advance()
			require.InDelta(t, 60_000, f.claim(alice, one), 1)
			require.InDelta(t, 40_000, f.claim(bob, two), 1)
			require.Zero(t, f.receipt(1).ScorePeriod)
		})
	}
}

// Nobody gains by waiting until a scorecard is removed.
func TestRemovalDoesNotChangeLateWork(t *testing.T) {
	run := func(late bool) [2]int64 {
		f := newFixture(t)
		f.scores.Card("pools", scoringtypes.Kind_KIND_POOLS)
		one, two := f.gauge("lp1"), f.gauge("lp2")
		f.fund("1000000uaa")
		f.schedule(scoredPlan("100000uaa", 0, weight(one, 5_000, 1_000), weight(two, 5_000, 1_000)))
		f.stake(alice, one, 1_000)
		f.stake(bob, two, 1_000)
		f.publish(100, map[string]uint32{"lp1": 9_000, "lp2": 1_000})
		if !late {
			f.at(101)
			f.advance()
		}
		f.at(199)
		f.scores.Remove("pools")
		f.advance()
		return [2]int64{f.claim(alice, one), f.claim(bob, two)}
	}
	require.Equal(t, run(false), run(true))
}
