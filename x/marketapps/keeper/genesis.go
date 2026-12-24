package keeper

import (
	"errors"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/marketapps/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

// InitGenesis restores exported state. x/policy and x/intents must have been
// restored first. Whether contracts still run the declared code is not asked:
// a version whose code has changed is a state that can be exported.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	return market.Atomic(ctx, func(ctx sdk.Context) error {
		if err := k.Params.Set(ctx, g.Params); err != nil {
			return err
		}
		for _, a := range g.Apps {
			if _, err := k.policy.NamespaceOwner(ctx, pledgeway.Namespace(a.Id)); err != nil {
				return errorsmod.Wrapf(err, "app %s", a.Id)
			}
			if err := k.Apps.Set(ctx, a.Id, a); err != nil {
				return err
			}
		}
		for _, v := range g.Versions {
			for _, i := range v.Release.Intents {
				if _, err := k.intents.GetType(ctx, i.Type, i.Version); err != nil {
					return errorsmod.Wrapf(err, "version %d of app %s", v.Number, v.App)
				}
			}
			if err := k.setVersion(ctx, v); err != nil {
				return err
			}
		}
		return market.Import(ctx, k.OpenIntents, g.OpenIntents, func(o types.OpenIntent) string { return o.IntentId })
	})
}

// ExportGenesis returns the whole state in key order.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	g := &types.GenesisState{}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	g.Params = params
	var failures [3]error
	g.Apps, failures[0] = market.Values(ctx, k.Apps)
	g.Versions, failures[1] = market.Values(ctx, k.Versions)
	g.OpenIntents, failures[2] = market.Values(ctx, k.OpenIntents)
	return g, errors.Join(failures[:]...)
}
