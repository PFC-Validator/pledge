package keeper

import (
	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/marketdata/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// InitGenesis checks the whole state and then loads it.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	if err := k.Params.Set(ctx, g.Params); err != nil {
		return err
	}
	for _, a := range g.Assets {
		if err := k.Assets.Set(ctx, collections.Join(a.Id, a.Version), a); err != nil {
			return err
		}
	}
	for _, c := range g.Calendars {
		if err := k.Calendars.Set(ctx, collections.Join(c.Id, c.Version), c); err != nil {
			return err
		}
	}
	for _, s := range g.Sources {
		if err := k.Sources.Set(ctx, collections.Join(s.Id, s.Version), s); err != nil {
			return err
		}
	}
	// A source can come before what it rests on, so these follow when
	// everything is there. The depth in the parameters may have been lowered
	// since, and then the source has no value.
	for _, s := range g.Sources {
		if err := k.checkSource(ctx, s, types.DepthLimit); err != nil {
			return errorsmod.Wrapf(err, "source %s version %d", s.Id, s.Version)
		}
	}
	for _, h := range g.Halts {
		if _, err := get(ctx, k.Calendars, "calendar", types.Ref{Id: h.Calendar}); err != nil {
			return err
		}
		if h.Height > ctx.BlockHeight() {
			return errorsmod.Wrapf(pledgeway.ErrState, "%s was halted at height %d, so the chain cannot start at %d", h.Calendar, h.Height, ctx.BlockHeight())
		}
		if err := k.Halts.Set(ctx, h.Calendar, h); err != nil {
			return err
		}
	}
	for _, p := range g.SimulatedPools {
		if err := k.SimulatedPools.Set(ctx, p.Id, p); err != nil {
			return err
		}
	}
	for _, p := range g.Pins {
		if err := k.checkPin(ctx, p); err != nil {
			return err
		}
		if err := k.Pins.Set(ctx, collections.Join(p.BaseDenom, p.QuoteDenom), p); err != nil {
			return err
		}
	}
	return nil
}

func values[K, V any](ctx sdk.Context, m collections.Map[K, V]) ([]V, error) {
	it, err := m.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}

// ExportGenesis returns the whole state.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	g := &types.GenesisState{}
	var err error
	if g.Params, err = k.Params.Get(ctx); err != nil {
		return nil, err
	}
	if g.Assets, err = values(ctx, k.Assets); err != nil {
		return nil, err
	}
	if g.Sources, err = values(ctx, k.Sources); err != nil {
		return nil, err
	}
	if g.Calendars, err = values(ctx, k.Calendars); err != nil {
		return nil, err
	}
	if g.Halts, err = values(ctx, k.Halts); err != nil {
		return nil, err
	}
	if g.Pins, err = values(ctx, k.Pins); err != nil {
		return nil, err
	}
	g.SimulatedPools, err = values(ctx, k.SimulatedPools)
	return g, err
}
