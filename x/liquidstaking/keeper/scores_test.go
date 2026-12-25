package keeper_test

import (
	"testing"
	"time"

	"cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/liquidstaking/types"
	"github.com/terra-money/core/v2/x/scoring/scoringtest"
	scoringtypes "github.com/terra-money/core/v2/x/scoring/types"
)

// scored is a fixture whose scores the test writes.
func scored(t *testing.T, n int, params func(*types.Params)) (*fixture, *scoringtest.Scores) {
	f := newFixture(t, n, 1_000_000_000, params)
	s := scoringtest.New()
	s.Card("validators", scoringtypes.Kind_KIND_VALIDATORS)
	s.Card("pools", scoringtypes.Kind_KIND_POOLS)
	f.k.SetScores(s)
	return f, s
}

func (f *fixture) follow(most, least uint32, weights ...types.ValidatorWeight) error {
	e := f.epoch()
	newest := e.ActiveRevision
	require.NoError(f.t, f.k.Revisions.Walk(f.ctx, nil, func(v uint64, _ types.PolicyRevision) (bool, error) {
		newest = max(newest, v)
		return false, nil
	}))
	return f.k.SchedulePolicyRevision(f.ctx, types.PolicyRevision{
		Version: newest + 1, FirstEpoch: e.Number + 1, Scorecard: "validators",
		MaxScoredValidators: most, MinScoredValidators: least, Weights: weights,
	})
}

func (f *fixture) publish(s *scoringtest.Scores, scores ...uint32) {
	var out []scoringtypes.Score
	for i, x := range scores {
		out = append(out, scoringtypes.Score{Subject: f.vals[i].addr.String(), Score: x})
	}
	s.Publish("validators", f.ctx.BlockHeight(), out...)
}

// table is the weight of every validator's target in the running epoch.
func (f *fixture) table() []uint64 {
	out := make([]uint64, len(f.vals))
	for _, w := range f.epoch().Eligible {
		for i, v := range f.vals {
			if v.addr.String() == w.Validator {
				out[i] = w.Weight
			}
		}
	}
	return out
}

func TestTargetsFollowScores(t *testing.T) {
	f, s := scored(t, 5, func(p *types.Params) { p.EntryMargin = 0 })
	require.NoError(t, f.follow(3, 2))
	f.publish(s, 9_000, 0, 3_000, 6_000, 1_000)
	f.boundary()
	require.Equal(t, []uint64{9_000, 0, 3_000, 6_000, 0}, f.table())
	require.Equal(t, uint64(1), f.epoch().ScorePeriod)
	// Deposits go where the targets are, in proportion to the scores.
	for range 18 {
		f.mustDeposit(f.users[0], 100_000)
	}
	for i, want := range []int64{900_000, 0, 300_000, 600_000, 0} {
		require.InDelta(t, want, f.k.Delegated(f.ctx, f.vals[i].addr).Int64(), 100_000, "validator %d", i)
	}
	// The next scores count from the next epoch.
	f.publish(s, 1_000, 8_000, 3_000, 6_000, 0)
	require.Equal(t, []uint64{9_000, 0, 3_000, 6_000, 0}, f.table())
	f.boundary()
	require.Equal(t, []uint64{0, 8_000, 3_000, 6_000, 0}, f.table())
}

// A newcomer needs a clearly better score to take a place.
func TestIncumbentsKeepTheirPlaces(t *testing.T) {
	f, s := scored(t, 3, func(p *types.Params) { p.EntryMargin = 0 })
	require.NoError(t, f.follow(2, 1))
	f.publish(s, 7_000, 6_000, 5_000)
	f.boundary()
	require.Equal(t, []uint64{7_000, 6_000, 0}, f.table())
	f.publish(s, 7_000, 6_000, 6_500)
	f.boundary()
	require.Equal(t, []uint64{7_000, 6_000, 0}, f.table())
	f.publish(s, 7_000, 6_000, 6_501)
	f.boundary()
	require.Equal(t, []uint64{7_000, 0, 6_501}, f.table())
}

// Whatever a score says, a validator that may not take stake gets none.
func TestScoresDoNotOverrideTheGates(t *testing.T) {
	f, s := scored(t, 3, func(p *types.Params) { p.EntryMargin = 0 })
	require.NoError(t, f.follow(3, 1))
	f.publish(s, 9_000, 8_000, 7_000)
	require.NoError(t, f.app.StakingKeeper.Jail(f.ctx, f.vals[0].cons))
	f.boundary()
	require.Equal(t, []uint64{0, 8_000, 7_000}, f.table())
}

func TestWithoutScoresTheLastTableStays(t *testing.T) {
	f, s := scored(t, 4, func(p *types.Params) { p.EntryMargin = 0 })
	// Before the first scores the revision's own table is used.
	a, b := types.ValidatorWeight{Validator: f.vals[0].addr.String(), Weight: 1}, types.ValidatorWeight{Validator: f.vals[1].addr.String(), Weight: 3}
	require.NoError(t, f.follow(3, 2, a, b))
	f.boundary()
	require.Equal(t, []uint64{1, 3, 0, 0}, f.table())
	require.Zero(t, f.epoch().ScorePeriod)
	f.publish(s, 0, 0, 5_000, 4_000)
	f.boundary()
	require.Equal(t, []uint64{0, 0, 4_000, 4_000}, f.table())
	// Too few are fit now, so the stake does not gather on one of them.
	f.publish(s, 0, 9_000, 0, 0)
	f.boundary()
	require.Equal(t, []uint64{0, 0, 4_000, 4_000}, f.table())
	require.Equal(t, uint64(1), f.epoch().ScorePeriod)
	// Nobody has a score at all.
	f.publish(s, 0, 0, 0, 0)
	f.boundary()
	require.Equal(t, []uint64{0, 0, 4_000, 4_000}, f.table())
	// The gates still hold for the old table. With too few left in it, the
	// revision's own weights are next.
	require.NoError(t, f.app.StakingKeeper.Jail(f.ctx, f.vals[2].cons))
	f.boundary()
	require.Equal(t, []uint64{1, 3, 0, 0}, f.table())
	require.Zero(t, f.epoch().ScorePeriod)
	// When that is not enough either, the largest table is used, and the old
	// one comes back when its validators do.
	require.NoError(t, f.app.StakingKeeper.Jail(f.ctx, f.vals[0].cons))
	f.boundary()
	require.Equal(t, []uint64{0, 0, 0, 4_000}, f.table())
	require.NoError(t, f.app.StakingKeeper.Unjail(f.ctx, f.vals[2].cons))
	f.endBlock(time.Second)
	f.boundary()
	require.Equal(t, []uint64{0, 0, 4_000, 4_000}, f.table())
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.NoError(t, g.Validate())
	require.Len(t, g.Epoch.LastScored.Weights, 2)
}

// However long scores stay away and whoever is jailed meanwhile, the module
// never ends up without a target while a validator of any table is fit.
func TestTheFallbackDoesNotWearOut(t *testing.T) {
	f, s := scored(t, 5, func(p *types.Params) { p.EntryMargin = 0 })
	require.NoError(t, f.follow(3, 3))
	f.publish(s, 5_000, 5_000, 5_000, 0, 0)
	f.boundary()
	// Two good ones are fewer than three.
	f.publish(s, 0, 0, 0, 9_000, 8_000)
	for i := range 3 {
		require.NoError(t, f.app.StakingKeeper.Jail(f.ctx, f.vals[i].cons))
		f.boundary()
		require.Len(t, f.epoch().Eligible, 2, "%d", i)
	}
	// All of the last table are jailed, so the few that have a score do.
	require.Equal(t, []uint64{0, 0, 0, 8_000, 8_000}, f.table())
	f.mustDeposit(f.users[0], 1_000_000)
	for i := range 3 {
		require.NoError(t, f.app.StakingKeeper.Unjail(f.ctx, f.vals[i].cons))
	}
	f.endBlock(time.Second)
	f.boundary()
	require.Equal(t, []uint64{5_000, 5_000, 5_000, 0, 0}, f.table())
}

// One very good score does not get all the stake.
func TestScoresAreSpread(t *testing.T) {
	for _, x := range []struct {
		least  uint32
		scores []uint32
		want   []uint64
	}{
		{1, []uint32{10_000, 1, 1}, []uint64{10_000, 1, 1}},
		{2, []uint32{10_000, 1, 1}, []uint64{2, 1, 1}},
		{3, []uint32{10_000, 1, 1}, []uint64{1, 1, 1}},
		{2, []uint32{9_000, 3_000, 6_000}, []uint64{9_000, 3_000, 6_000}},
		{3, []uint32{9_000, 8_000, 1_000, 2_000}, []uint64{3_000, 3_000, 1_000, 2_000}},
	} {
		f, s := scored(t, len(x.scores), func(p *types.Params) { p.EntryMargin = 0 })
		require.NoError(t, f.follow(uint32(len(x.scores)), x.least))
		f.publish(s, x.scores...)
		f.boundary()
		require.Equal(t, x.want, f.table(), "%v", x)
	}
}

// Scores that swing move a tenth of the stake in an epoch, and a validator
// that was jailed or removed is left at once.
func TestScoresMoveStakeSlowly(t *testing.T) {
	f, s := scored(t, 5, func(p *types.Params) {
		p.EntryMargin, p.MovementPageSize, p.ModuleRedelegationCooldown, p.LiabilityReserveBps, p.MovementDeadbandBps = 0, 8, 0, 0, 0
	})
	require.NoError(t, f.follow(2, 2))
	f.publish(s, 5_000, 5_000, 0, 0, 0)
	f.boundary()
	for range 10 {
		f.mustDeposit(f.users[0], 1_000_000)
	}
	stake := func() (out []int64) {
		for _, v := range f.vals {
			out = append(out, f.k.Delegated(f.ctx, v.addr).Int64())
		}
		return out
	}
	epoch := func() {
		f.boundary()
		for range 5 {
			f.endBlock(time.Second)
		}
	}
	total := stake()[0] + stake()[1]
	f.publish(s, 0, 0, 5_000, 5_000, 0)
	epoch()
	moved := stake()[2] + stake()[3]
	require.InDelta(t, total/10, moved, 10)
	epoch()
	require.InDelta(t, total/5, stake()[2]+stake()[3], 20)
	// Removed by name, whatever its score is.
	_, err := f.k.RemoveValidators(f.ctx, []string{f.vals[0].addr.String()})
	require.NoError(t, err)
	f.publish(s, 9_000, 0, 5_000, 5_000, 0)
	epoch()
	require.Equal(t, []uint64{0, 0, 5_000, 5_000, 0}, f.table())
	require.Zero(t, stake()[0])
}

func TestRemovalFromAScoredRoster(t *testing.T) {
	f, s := scored(t, 4, func(p *types.Params) { p.EntryMargin = 0 })
	name := func(i int) string { return f.vals[i].addr.String() }
	require.NoError(t, f.follow(3, 1))
	f.publish(s, 9_000, 8_000, 7_000, 6_000)
	f.boundary()
	require.Equal(t, []uint64{9_000, 8_000, 7_000, 0}, f.table())
	r, err := f.k.RemoveValidators(f.ctx, []string{name(0)})
	require.NoError(t, err)
	require.Equal(t, []string{name(0)}, r.Excluded)
	f.boundary()
	require.Equal(t, []uint64{0, 8_000, 7_000, 6_000}, f.table())
	_, err = f.k.RemoveValidators(f.ctx, []string{name(0)})
	require.ErrorIs(t, err, types.ErrInvalidRevision)
	_, err = f.k.RemoveValidators(f.ctx, []string{"x"})
	require.ErrorIs(t, err, types.ErrInvalidRevision)
	// It stays out when the scores are gone, and an edit still works then.
	s.Remove("validators")
	_, err = f.k.RemoveValidators(f.ctx, []string{name(1)})
	require.NoError(t, err)
	f.boundary()
	require.Equal(t, []uint64{0, 0, 7_000, 6_000}, f.table())
	r, err = f.k.AddValidators(f.ctx, []types.ValidatorWeight{{Validator: name(0), Weight: 1}})
	require.NoError(t, err)
	require.Equal(t, []string{name(1)}, r.Excluded)
	require.Len(t, r.Weights, 1)
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.NoError(t, g.Validate())
	bad := r
	bad.Version++
	bad.Excluded = []string{name(0)}
	require.ErrorIs(t, f.k.SchedulePolicyRevision(f.ctx, bad), types.ErrInvalidRevision)
}

// The old scorecard's table does not stand in for the scores of a new one.
func TestAnotherScorecard(t *testing.T) {
	f, s := scored(t, 4, func(p *types.Params) { p.EntryMargin = 0 })
	require.NoError(t, f.follow(2, 1))
	f.publish(s, 9_000, 8_000, 0, 0)
	f.boundary()
	s.Card("second", scoringtypes.Kind_KIND_VALIDATORS)
	next := func(weights ...types.ValidatorWeight) {
		e := f.epoch()
		require.NoError(t, f.k.SchedulePolicyRevision(f.ctx, types.PolicyRevision{
			Version: e.ActiveRevision + 1, FirstEpoch: e.Number + 1, Scorecard: "second",
			MaxScoredValidators: 2, MinScoredValidators: 1, Weights: weights,
		}))
		f.boundary()
	}
	next(types.ValidatorWeight{Validator: f.vals[2].addr.String(), Weight: 1}, types.ValidatorWeight{Validator: f.vals[3].addr.String(), Weight: 1})
	require.Equal(t, []uint64{0, 0, 1, 1}, f.table())
	require.Zero(t, f.epoch().ScorePeriod)
}

// A revision with scores and no table of its own keeps the table that is in
// force until the first scores come.
func TestSwitchingToScores(t *testing.T) {
	f, s := scored(t, 3, func(p *types.Params) { p.EntryMargin = 0 })
	f.activate(1, 2, 3)
	require.NoError(t, f.follow(2, 1))
	f.boundary()
	require.Equal(t, []uint64{1, 2, 3}, f.table())
	f.publish(s, 5_000, 0, 7_000)
	f.boundary()
	require.Equal(t, []uint64{5_000, 0, 7_000}, f.table())
	// Editing the roster keeps the scorecard, and a revision without one ends it.
	_, err := f.k.AddValidators(f.ctx, []types.ValidatorWeight{{Validator: f.vals[1].addr.String(), Weight: 1}})
	require.NoError(t, err)
	f.boundary()
	require.Equal(t, []uint64{5_000, 0, 7_000}, f.table())
	f.activate(1, 1, 1)
	require.Equal(t, []uint64{1, 1, 1}, f.table())
	require.Zero(t, f.epoch().ScorePeriod)
}

// The module never follows more validators than its limit, however the scores
// move the places around.
func TestScoresRespectTheTrackedLimit(t *testing.T) {
	f, s := scored(t, 6, func(p *types.Params) { p.EntryMargin, p.MaxTrackedValidators = 0, 3 })
	require.ErrorIs(t, f.follow(4, 1), types.ErrInvalidRevision)
	require.NoError(t, f.follow(2, 1))
	f.publish(s, 9_000, 8_000, 0, 0, 0, 0)
	f.boundary()
	f.mustDeposit(f.users[0], 100_000)
	f.mustDeposit(f.users[0], 100_000)
	// Two have stake, so there is room for one more and not for two.
	f.publish(s, 0, 0, 5_000, 7_000, 6_000, 0)
	f.boundary()
	require.Equal(t, []uint64{0, 0, 0, 7_000, 0, 0}, f.table())
}

func TestScoredRevisionRefusals(t *testing.T) {
	f, _ := scored(t, 2, nil)
	base := types.PolicyRevision{Version: 1, FirstEpoch: f.epoch().Number + 1, Scorecard: "validators", MaxScoredValidators: 2, MinScoredValidators: 1}
	for name, spoil := range map[string]func(*types.PolicyRevision){
		"unknown":       func(r *types.PolicyRevision) { r.Scorecard = "x" },
		"of pools":      func(r *types.PolicyRevision) { r.Scorecard = "pools" },
		"no number":     func(r *types.PolicyRevision) { r.MaxScoredValidators, r.MinScoredValidators = 0, 0 },
		"no minimum":    func(r *types.PolicyRevision) { r.MinScoredValidators = 0 },
		"upside down":   func(r *types.PolicyRevision) { r.MinScoredValidators = 3 },
		"over the most": func(r *types.PolicyRevision) { r.MaxScoredValidators = 33 },
		"no scorecard": func(r *types.PolicyRevision) {
			r.Scorecard, r.Weights = "", []types.ValidatorWeight{{Validator: f.vals[0].addr.String(), Weight: 1}}
		},
	} {
		r := base
		spoil(&r)
		require.Error(t, f.k.SchedulePolicyRevision(f.ctx, r), name)
	}
	base.MaxCommissionRate = math.LegacyNewDecWithPrec(1, 1)
	require.NoError(t, f.k.SchedulePolicyRevision(f.ctx, base))
	stored, err := f.k.Revisions.Get(f.ctx, 1)
	require.NoError(t, err)
	require.Equal(t, base, stored)
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.NoError(t, g.Validate())
	f.k.SetScores(nil)
	base.Version, base.Scorecard = 2, "other"
	require.Error(t, f.k.SchedulePolicyRevision(f.ctx, base))
	f.boundary()
	require.Empty(t, f.epoch().Eligible)
}
