package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	lptypes "github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/liquidity/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	scoringtypes "github.com/terra-money/core/v2/x/scoring/types"
)

func (f *fixture) publish(ab, ac, bc uint32) {
	f.scores.Publish("pools", f.ctx.BlockHeight(),
		scoringtypes.Score{Subject: poolAB, Score: ab}, scoringtypes.Score{Subject: poolAC, Score: ac}, scoringtypes.Score{Subject: poolBC, Score: bc})
}

// scored has a mandate that follows a scorecard and leaves a tenth idle.
func scored(t *testing.T, change ...func(*types.Config, limits)) *fixture {
	f := newFixture(t, lptypes.FeeMode_FEE_MODE_CLAIMABLE, append([]func(*types.Config, limits){func(_ *types.Config, l limits) {
		l[expected.LimitTurnover] = [2]int64{10_000, 0}
		l[expected.LimitTrade] = [2]int64{1 << 40, 0}
		l[expected.LimitCost] = [2]int64{1 << 40, 0}
	}}, change...)...)
	f.scores.Card("pools", scoringtypes.Kind_KIND_POOLS)
	f.scores.Card("validators", scoringtypes.Kind_KIND_VALIDATORS)
	c := f.mandate().Config
	c.Scorecard, c.ScoreIdleBps = "pools", 1_000
	f.ok(f.msg.ScheduleConfig(f.ctx, &types.MsgScheduleConfig{Owner: owner, Mandate: mandate, Config: c}))
	f.skip(20)
	return f
}

func TestPositionsFollowScores(t *testing.T) {
	f := scored(t)
	f.fund("1000000uaa,1000000ubb")
	f.fund("1000000ucc")
	// Without scores nothing moves.
	e := f.epoch()
	require.Equal(t, types.HeldNoPlan, e.HeldReason)
	require.Zero(t, e.Effects)
	require.Nil(t, f.mandate().Plan)

	f.publish(6_000, 2_000, 1_000)
	e = f.epoch()
	require.Empty(t, e.HeldReason)
	plan := f.mandate().Plan
	require.Equal(t, targets(6_000, 2_000, 1_000), plan.Targets)
	require.Equal(t, uint64(1), plan.ScorePeriod)
	require.Equal(t, plan.Id, e.Plan)
	for range 4 {
		f.epoch()
	}
	f.near(6_000, 2_000, 1_000)
	// Other scores, other places. A pool without one loses its position,
	// because its band goes down to zero.
	f.publish(0, 3_000, 6_000)
	for range 6 {
		f.epoch()
	}
	f.near(0, 3_000, 6_000)
	// Without scores the positions stay, whatever they are.
	f.publish(0, 0, 0)
	require.Equal(t, types.HeldNoPlan, f.epoch().HeldReason)
	f.near(0, 3_000, 6_000)
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.NoError(t, g.Validate())
}

// The bands bind the scores.
func TestScoresStayInTheBands(t *testing.T) {
	f := scored(t, func(c *types.Config, _ limits) {
		c.Positions[0].MinBps, c.Positions[0].MaxBps = 1_500, 3_000
		c.Positions[1].MaxBps = 5_000
	})
	f.publish(0, 9_000, 1_000)
	f.tick()
	require.Equal(t, targets(1_500, 5_000, 2_500), f.mandate().Plan.Targets)
	f.finish()
	f.publish(10_000, 0, 1)
	f.skip(100)
	f.tick()
	require.Equal(t, targets(3_000, 0, 6_000), f.mandate().Plan.Targets)
}

func TestScoredMandateRefusals(t *testing.T) {
	f := scored(t)
	c := f.mandate().Config
	c.Scorecard, c.ScoreIdleBps = "pools", 1_000
	for name, spoil := range map[string]func(*types.Config){
		"unknown":       func(c *types.Config) { c.Scorecard = "x" },
		"of validators": func(c *types.Config) { c.Scorecard = "validators" },
		"related":       func(c *types.Config) { c.Related = []string{poolAB} },
		"idle":          func(c *types.Config) { c.Positions[0].MinBps, c.ScoreIdleBps = 1_000, 9_001 },
		"idle alone":    func(c *types.Config) { c.Scorecard = "" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := c
			bad.Positions = append([]types.Band(nil), c.Positions...)
			spoil(&bad)
			f.refused(nil, func() (any, error) {
				return f.msg.ScheduleConfig(f.ctx, &types.MsgScheduleConfig{Owner: owner, Mandate: mandate, Config: bad})
			})
		})
	}
	// The strategist's plans give way to the scores.
	f.propose(1_000, 1_000, 1_000)
	f.publish(5_000, 5_000, 5_000)
	f.tick()
	require.Nil(t, f.mandate().NextPlan)
	require.Equal(t, targets(3_000, 3_000, 3_000), f.mandate().Plan.Targets)
	f.refused(pledgeway.ErrState, func() (any, error) {
		return f.msg.ProposePlan(f.ctx, &types.MsgProposePlan{Strategist: strategist, Mandate: mandate, Targets: targets(1, 1, 1), Blocks: 10})
	})
	// Without the scorecard the last plan ends with its epoch.
	f.finish()
	c.Scorecard, c.ScoreIdleBps = "", 0
	f.ok(f.msg.ScheduleConfig(f.ctx, &types.MsgScheduleConfig{Owner: owner, Mandate: mandate, Config: c}))
	f.skip(20)
	require.Equal(t, types.HeldNoPlan, f.epoch().HeldReason)
	require.Nil(t, f.mandate().Plan)
	f.propose(1_000, 1_000, 1_000)
}

// Scores that say nothing about the mandate's own pools leave it alone.
func TestScoresThatSayNothingHere(t *testing.T) {
	f := scored(t)
	f.fund("1000000uaa,1000000ubb")
	f.fund("1000000ucc")
	f.publish(6_000, 2_000, 1_000)
	for range 5 {
		f.epoch()
	}
	f.near(6_000, 2_000, 1_000)
	score := func(venue string, x uint32) scoringtypes.Score { return scoringtypes.Score{Subject: venue, Score: x} }
	for name, scores := range map[string][]scoringtypes.Score{
		"only of another": {score(poolAB, 0), score(poolAC, 0), score(poolBC, 0), score("other/pool", 1)},
		"one is missing":  {score(poolAC, 2_000), score(poolBC, 1_000)},
	} {
		f.scores.Publish("pools", f.ctx.BlockHeight(), scores...)
		for range 3 {
			require.Equal(t, types.HeldNoPlan, f.epoch().HeldReason, name)
		}
		f.near(6_000, 2_000, 1_000)
	}
}

// A mandate outlives its scorecard: it holds its positions, takes a new
// configuration and can be exported and imported.
func TestAMandateWithoutItsScorecard(t *testing.T) {
	f := scored(t)
	f.fund("1000000uaa,1000000ubb")
	f.publish(6_000, 2_000, 1_000)
	f.epoch()
	c := f.mandate().Config
	c.ToleranceBps++
	f.ok(f.msg.ScheduleConfig(f.ctx, &types.MsgScheduleConfig{Owner: owner, Mandate: mandate, Config: c}))
	f.scores.Remove("pools")
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.NoError(t, g.Validate())
	require.NoError(t, f.load(*g, false))
	f.skip(20)
	f.epoch()
	require.Nil(t, f.mandate().Pending)
	require.Equal(t, c.ToleranceBps, f.mandate().Config.ToleranceBps)
	// Nobody can choose it again.
	_, err = f.msg.ScheduleConfig(f.ctx, &types.MsgScheduleConfig{Owner: owner, Mandate: mandate, Config: c})
	require.ErrorIs(t, err, pledgeway.ErrNotFound)
	c.Scorecard, c.ScoreIdleBps = "", 0
	f.ok(f.msg.ScheduleConfig(f.ctx, &types.MsgScheduleConfig{Owner: owner, Mandate: mandate, Config: c}))
}
