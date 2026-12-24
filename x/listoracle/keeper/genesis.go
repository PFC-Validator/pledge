package keeper

import (
	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/listoracle/types"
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
	for _, s := range g.Sources {
		if err := k.Sources.Set(ctx, s.Id, s); err != nil {
			return err
		}
	}
	for _, m := range g.Memberships {
		if err := past(ctx, m.Source, m.AppliedHeight); err != nil {
			return err
		}
		key := collections.Join4(m.Source, types.WalletKey(m.Network, m.Address), m.Record, m.AppliedHeight)
		if err := k.Memberships.Set(ctx, key, m); err != nil {
			return err
		}
	}
	for _, n := range g.Indexes {
		if err := k.Indexes.Set(ctx, n.Source, n); err != nil {
			return err
		}
	}
	for _, c := range g.Checkpoints {
		if err := past(ctx, c.Source, c.AppliedHeight); err != nil {
			return err
		}
		if err := k.Checkpoints.Set(ctx, collections.Join(c.Source, c.AppliedHeight), c); err != nil {
			return err
		}
	}
	for _, l := range g.Loads {
		if err := past(ctx, l.Source, l.SignedHeight+1); err != nil {
			return err
		}
		if err := k.Loads.Set(ctx, l.Source, l); err != nil {
			return err
		}
	}
	return nil
}

// past refuses state from a height the chain has not reached. It would answer
// for heights before it was accepted, and look fresh for too long.
func past(ctx sdk.Context, source string, height int64) error {
	if height > ctx.BlockHeight() {
		return errorsmod.Wrapf(pledgeway.ErrState, "source %s has state from height %d, so the chain cannot start at %d", source, height, ctx.BlockHeight())
	}
	return nil
}

// ExportGenesis returns the whole state.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	g := &types.GenesisState{Params: params}
	if g.Sources, err = k.sources(ctx); err != nil {
		return nil, err
	}
	if g.Memberships, err = values(ctx, k.Memberships); err != nil {
		return nil, err
	}
	if g.Indexes, err = values(ctx, k.Indexes); err != nil {
		return nil, err
	}
	if g.Checkpoints, err = values(ctx, k.Checkpoints); err != nil {
		return nil, err
	}
	g.Loads, err = values(ctx, k.Loads)
	return g, err
}

func values[K, V any](ctx sdk.Context, m collections.Map[K, V]) ([]V, error) {
	it, err := m.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}
