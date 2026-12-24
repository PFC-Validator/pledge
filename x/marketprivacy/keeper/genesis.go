package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/marketprivacy/types"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

// InitGenesis restores exported state. x/intents and x/marketexecution must
// have been restored first.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	if err := g.CheckDigests(ctx.ChainID()); err != nil {
		return err
	}
	return market.Atomic(ctx, func(ctx sdk.Context) error {
		if err := k.Params.Set(ctx, g.Params); err != nil {
			return err
		}
		for _, v := range g.Venues {
			if err := errors.Join(k.checkVenue(ctx, v), k.Venues.Set(ctx, v.Market, v)); err != nil {
				return err
			}
		}
		for _, r := range g.Rounds {
			if m, err := k.execution.Market(ctx, r.Market); err != nil {
				return err
			} else if r.LastSequence > m.LastSequence {
				return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "round %s has orders that market %s never had", roundName(r), r.Market)
			}
			if err := k.Rounds.Set(ctx, collections.Join(r.Market, r.Number), r); err != nil {
				return err
			}
		}
		for _, c := range g.Commitments {
			if err := k.setCommitment(ctx, c); err != nil {
				return err
			}
		}
		for _, v := range g.Reveals {
			if v.State == types.RevealState_REVEAL_STATE_LOADED {
				if _, err := k.intents.GetIntent(ctx, v.IntentId); err != nil {
					return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "reveal %s went to the book, but: %v", v.IntentId, err)
				}
			}
			if err := k.setReveal(ctx, v); err != nil {
				return err
			}
		}
		return nil
	})
}

// ExportGenesis returns the whole state in key order.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	g := &types.GenesisState{}
	var err error
	if g.Params, err = k.Params.Get(ctx); err != nil {
		return nil, err
	}
	if g.Venues, err = market.Values(ctx, k.Venues); err != nil {
		return nil, err
	}
	if g.Rounds, err = market.Values(ctx, k.Rounds); err != nil {
		return nil, err
	}
	if g.Commitments, err = market.Values(ctx, k.Commitments); err != nil {
		return nil, err
	}
	g.Reveals, err = market.Values(ctx, k.Reveals)
	return g, err
}
