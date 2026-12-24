package keeper

import (
	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway/market"
	"github.com/terra-money/core/v2/x/poolguard/types"
)

// InitGenesis restores the module's state. A pool whose custody is short still
// imports, because that can be what the exported chain was dealing with: the
// pool does not trade before it is reconciled.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	return market.Atomic(ctx, func(ctx sdk.Context) error {
		if err := k.Params.Set(ctx, g.Params); err != nil {
			return err
		}
		for _, p := range g.Pools {
			p.Custody = k.escrow.Address(p.Id).String()
			if err := k.Pools.Set(ctx, p.Id, p); err != nil {
				return err
			}
		}
		if err := market.Import(ctx, k.Guards, g.Guards, func(r types.GuardRecord) numberKey { return collections.Join(r.Pool, r.Guard.Version) }); err != nil {
			return err
		}
		if err := market.Import(ctx, k.Pending, g.PendingGuards, func(n types.PendingGuard) string { return n.Pool }); err != nil {
			return err
		}
		for _, n := range g.PendingGuards {
			if n.Approved {
				if err := k.Due.Set(ctx, collections.Join(n.EffectiveHeight, n.Pool)); err != nil {
					return err
				}
			}
		}
		if err := market.Import(ctx, k.Shares, g.Shares, func(s types.Share) shareKey { return collections.Join(s.Pool, s.Owner) }); err != nil {
			return err
		}
		if err := market.Import(ctx, k.Receipts, g.Receipts, func(r types.Receipt) numberKey { return collections.Join(r.Pool, r.Id) }); err != nil {
			return err
		}
		return k.Operations.Import(ctx, g.Operations)
	})
}

// ExportGenesis returns the module's whole state.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	g := &types.GenesisState{Params: params}
	if g.Pools, err = market.Values(ctx, k.Pools); err != nil {
		return nil, err
	}
	if g.Guards, err = market.Values(ctx, k.Guards); err != nil {
		return nil, err
	}
	if g.PendingGuards, err = market.Values(ctx, k.Pending); err != nil {
		return nil, err
	}
	if g.Shares, err = market.Values(ctx, k.Shares); err != nil {
		return nil, err
	}
	if g.Receipts, err = market.Values(ctx, k.Receipts); err != nil {
		return nil, err
	}
	g.Operations, err = k.Operations.Export(ctx)
	return g, err
}

// CheckInvariant compares every record with the others and with custody.
func (k *Keeper) CheckInvariant(ctx sdk.Context) error {
	g, err := k.ExportGenesis(ctx)
	if err != nil {
		return err
	}
	if err := g.Validate(); err != nil {
		return err
	}
	for _, p := range g.Pools {
		for i, d := range p.Denoms {
			if err := k.escrow.Backed(ctx, p.Id, d, p.Owed(i)); err != nil {
				return err
			}
		}
	}
	return nil
}
