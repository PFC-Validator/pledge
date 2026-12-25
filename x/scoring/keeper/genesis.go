package keeper

import (
	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/scoring/types"
)

// InitGenesis restores the state, or opens the first period.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	if g.State == nil {
		g.State = &types.State{Period: 1, NextHeight: ctx.BlockHeight() + int64(g.Params.PeriodBlocks)}
		for _, p := range g.Pools.Pools {
			g.PoolRecords = append(g.PoolRecords, types.NewPoolRecord(p.Id, 1))
		}
	}
	if g.AllianceGauge.TotalWeight.IsNil() {
		g.AllianceGauge.TotalWeight = sdkmath.LegacyZeroDec()
	}
	var err error
	save := func(e error) {
		if err == nil {
			err = e
		}
	}
	save(k.Params.Set(ctx, g.Params))
	save(k.State.Set(ctx, *g.State))
	save(k.PoolSet.Set(ctx, g.Pools))
	save(k.AllianceGauge.Set(ctx, g.AllianceGauge))
	for _, c := range g.Scorecards {
		save(k.Scorecards.Set(ctx, c.Id, c))
	}
	for _, r := range g.Ratings {
		save(k.Ratings.Set(ctx, collections.Join(r.Scorecard, r.Subject), r))
	}
	for _, r := range g.Validators {
		save(k.Validators.Set(ctx, r.Validator, r))
	}
	for _, r := range g.PoolRecords {
		save(k.PoolRecords.Set(ctx, r.Pool, r))
	}
	for _, p := range g.Periods {
		save(k.Periods.Set(ctx, p.Period, p))
	}
	for _, s := range g.ValidatorSnapshots {
		save(k.ValidatorSnapshots.Set(ctx, collections.Join(s.Period, s.Record.Validator), s.Record))
	}
	for _, s := range g.PoolSnapshots {
		save(k.PoolSnapshots.Set(ctx, collections.Join(s.Period, s.Record.Pool), s.Record))
	}
	for _, p := range g.Publications {
		save(k.Publications.Set(ctx, collections.Join(p.Publication.Scorecard, p.Publication.Period), p.Publication))
		for _, s := range p.Scores {
			save(k.Scores.Set(ctx, collections.Join3(p.Publication.Scorecard, p.Publication.Period, s.Subject), s))
		}
	}
	for _, b := range g.Ballots {
		save(k.Ballots.Set(ctx, collections.Join(b.Proposal, b.Validator)))
	}
	return err
}

func all[K, V any](ctx sdk.Context, m collections.Map[K, V], add func(K, V)) error {
	return m.Walk(ctx, nil, func(key K, v V) (bool, error) {
		add(key, v)
		return false, nil
	})
}

// ExportGenesis returns the module's whole state.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	g := &types.GenesisState{}
	var err error
	if g.Params, err = k.Params.Get(ctx); err != nil {
		return nil, err
	}
	state, err := k.State.Get(ctx)
	if err != nil {
		return nil, err
	}
	g.State = &state
	if g.Pools, err = k.PoolSet.Get(ctx); err != nil {
		return nil, err
	}
	if g.AllianceGauge, err = k.AllianceGauge.Get(ctx); err != nil {
		return nil, err
	}
	if err := all(ctx, k.Scorecards, func(_ string, c types.Scorecard) { g.Scorecards = append(g.Scorecards, c) }); err != nil {
		return nil, err
	}
	if err := all(ctx, k.Ratings, func(_ pairKey, r types.Rating) { g.Ratings = append(g.Ratings, r) }); err != nil {
		return nil, err
	}
	if g.Validators, err = k.validators(ctx); err != nil {
		return nil, err
	}
	if err := all(ctx, k.PoolRecords, func(_ string, r types.PoolRecord) { g.PoolRecords = append(g.PoolRecords, r) }); err != nil {
		return nil, err
	}
	if err := all(ctx, k.Periods, func(_ uint64, p types.Period) { g.Periods = append(g.Periods, p) }); err != nil {
		return nil, err
	}
	if err := all(ctx, k.ValidatorSnapshots, func(key snapshotKey, r types.ValidatorRecord) {
		g.ValidatorSnapshots = append(g.ValidatorSnapshots, types.ValidatorSnapshot{Period: key.K1(), Record: r})
	}); err != nil {
		return nil, err
	}
	if err := all(ctx, k.PoolSnapshots, func(key snapshotKey, r types.PoolRecord) {
		g.PoolSnapshots = append(g.PoolSnapshots, types.PoolSnapshot{Period: key.K1(), Record: r})
	}); err != nil {
		return nil, err
	}
	if err := all(ctx, k.Publications, func(_ periodKey, p types.Publication) {
		g.Publications = append(g.Publications, types.PublishedScores{Publication: p})
	}); err != nil {
		return nil, err
	}
	for i, p := range g.Publications {
		if g.Publications[i].Scores, err = k.scores(ctx, p.Publication.Scorecard, p.Publication.Period); err != nil {
			return nil, err
		}
	}
	return g, k.Ballots.Walk(ctx, nil, func(key snapshotKey) (bool, error) {
		g.Ballots = append(g.Ballots, types.Ballot{Proposal: key.K1(), Validator: key.K2()})
		return false, nil
	})
}
