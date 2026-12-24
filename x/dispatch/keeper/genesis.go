package keeper

import (
	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/dispatch/types"
)

// InitGenesis loads the bindings, the calls and the used operation IDs. A
// call's ID covers its chain, so the state only fits the chain it came from.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	if err := k.Params.Set(ctx, g.Params); err != nil {
		return err
	}
	for _, b := range g.Bindings {
		if b.ChainId != ctx.ChainID() {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "binding %s belongs to chain %s", b.Id, b.ChainId)
		}
		if err := k.Bindings.Set(ctx, b.Id, b); err != nil {
			return err
		}
	}
	for _, c := range g.Calls {
		if err := k.setCall(ctx, c); err != nil {
			return err
		}
		if err := k.ByOrigin.Set(ctx, collections.Join(c.Terms.Origin, c.Id)); err != nil {
			return err
		}
	}
	return k.Operations.Import(ctx, g.Operations)
}

// ExportGenesis returns the whole state in key order.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	g := &types.GenesisState{Params: params}
	if g.Bindings, err = values(ctx, k.Bindings); err != nil {
		return nil, err
	}
	if g.Calls, err = values(ctx, k.Calls); err != nil {
		return nil, err
	}
	g.Operations, err = k.Operations.Export(ctx)
	return g, err
}

func values[V any](ctx sdk.Context, m collections.Map[string, V]) ([]V, error) {
	it, err := m.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}
