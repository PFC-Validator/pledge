package keeper

import (
	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/priceoracle/types"
)

// InitGenesis checks the whole state and then loads it.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	if err := k.Params.Set(ctx, g.Params); err != nil {
		return err
	}
	for _, f := range g.Feeds {
		if err := k.Feeds.Set(ctx, f.Id, f); err != nil {
			return err
		}
	}
	for _, p := range g.Prices {
		// A price from the future would look fresh for too long.
		if p.AppliedHeight > ctx.BlockHeight() {
			return errorsmod.Wrapf(pledgeway.ErrState, "the price of %s is from height %d, so the chain cannot start at %d", p.Feed, p.AppliedHeight, ctx.BlockHeight())
		}
		if err := k.Prices.Set(ctx, collections.Join(p.Feed, p.AppliedHeight), p); err != nil {
			return err
		}
	}
	return nil
}

// ExportGenesis returns the whole state.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	feeds, err := k.feeds(ctx)
	if err != nil {
		return nil, err
	}
	it, err := k.Prices.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	prices, err := it.Values()
	return &types.GenesisState{Params: params, Feeds: feeds, Prices: prices}, err
}
