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
	for _, id := range g.Held {
		p, _, err := k.lastPrice(ctx, id, ctx.BlockHeight())
		if err != nil {
			return err
		}
		if err := k.Held.Set(ctx, id, p.AppliedHeight); err != nil {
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
	if err != nil {
		return nil, err
	}
	g := &types.GenesisState{Params: params, Feeds: feeds, Prices: prices}
	for _, f := range feeds {
		held, err := k.held(ctx, f.Id)
		if err != nil {
			return nil, err
		}
		last, found, err := k.lastPrice(ctx, f.Id, ctx.BlockHeight())
		if err != nil {
			return nil, err
		}
		if found && held == last.AppliedHeight {
			g.Held = append(g.Held, f.Id)
		}
	}
	return g, nil
}
