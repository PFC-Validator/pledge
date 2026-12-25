package keeper

import (
	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/liquidationqueue/types"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

// InitGenesis restores the module's state. It refuses state that disagrees
// with itself or with the coins in custody, so x/bank must have started first.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	return market.Atomic(ctx, func(ctx sdk.Context) error {
		if err := k.Params.Set(ctx, g.Params); err != nil {
			return err
		}
		for _, q := range g.Queues {
			q.Custody = k.escrow.Address(q.Id).String()
			if err := k.backed(ctx, q); err != nil {
				return err
			}
			if err := k.Queues.Set(ctx, q.Id, q); err != nil {
				return err
			}
		}
		for _, r := range g.Rounds {
			if err := k.Rounds.Set(ctx, collections.Join3(r.Queue, r.Slot, r.Round), r); err != nil {
				return err
			}
			if !r.Over {
				if err := k.Current.Set(ctx, collections.Join(r.Queue, r.Slot), r.Round); err != nil {
					return err
				}
			}
		}
		for _, b := range g.Bids {
			if err := k.setBid(ctx, b); err != nil {
				return err
			}
			if b.Waiting.IsPositive() {
				if err := k.Due.Set(ctx, collections.Join3(b.ActiveUnixTime, b.Queue, b.Id)); err != nil {
					return err
				}
			}
		}
		if err := market.Import(ctx, k.Fills, g.Fills, func(f types.Fill) collections.Pair[string, string] { return collections.Join(f.Queue, f.Liquidation) }); err != nil {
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
	if g.Queues, err = market.Values(ctx, k.Queues); err != nil {
		return nil, err
	}
	if g.Rounds, err = market.Values(ctx, k.Rounds); err != nil {
		return nil, err
	}
	if g.Bids, err = market.Values(ctx, k.Bids); err != nil {
		return nil, err
	}
	if g.Fills, err = market.Values(ctx, k.Fills); err != nil {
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
	for _, q := range g.Queues {
		if err := k.backed(ctx, q); err != nil {
			return err
		}
	}
	return nil
}
