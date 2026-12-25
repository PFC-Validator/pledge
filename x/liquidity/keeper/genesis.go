package keeper

import (
	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/liquidity/types"
)

// InitGenesis loads a state that fits the LP book, which has to be loaded
// first.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		if err := k.Params.Set(ctx, g.Params); err != nil {
			return err
		}
		for _, m := range g.Mandates {
			if err := k.fitsBook(ctx, m); err != nil {
				return errorsmod.Wrapf(err, "mandate %s", m.Id)
			}
			if err := k.Mandates.Set(ctx, m.Id, m); err != nil {
				return err
			}
		}
		for _, r := range g.Receipts {
			if err := k.Receipts.Set(ctx, collections.Join(r.Mandate, r.Epoch.Number), r); err != nil {
				return err
			}
		}
		return nil
	})
}

func (k *Keeper) fitsBook(ctx sdk.Context, m types.Mandate) error {
	a, err := k.book.GetAccount(ctx, m.Id)
	if err != nil {
		return err
	}
	if a.Owner != m.Owner || a.Admin != m.Config.Admin {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "the account has another owner or admin")
	}
	if err := k.checkConfig(ctx, types.Ceilings(), m.Config); err != nil {
		return err
	}
	for _, p := range m.Config.Positions {
		if _, err := k.book.GetPosition(ctx, m.Id, p.Venue); err != nil {
			return err
		}
	}
	return nil
}

// ExportGenesis returns the whole state.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	g := &types.GenesisState{}
	var err error
	if g.Params, err = k.Params.Get(ctx); err != nil {
		return nil, err
	}
	if g.Mandates, err = all(ctx, k.Mandates); err != nil {
		return nil, err
	}
	if g.Receipts, err = all(ctx, k.Receipts); err != nil {
		return nil, err
	}
	return g, nil
}

func all[K, V any](ctx sdk.Context, table collections.Map[K, V]) ([]V, error) {
	it, err := table.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}
