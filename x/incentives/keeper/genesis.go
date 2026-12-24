package keeper

import (
	"context"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/incentives/types"
)

// InitGenesis restores the programs. It refuses state that disagrees with
// itself or with the module account's balance. x/bank must have started first.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		if err := k.Params.Set(ctx, g.Params); err != nil {
			return err
		}
		for _, p := range g.Programs {
			if err := k.Programs.Set(ctx, p.Id, p); err != nil {
				return err
			}
		}
		for _, x := range g.Gauges {
			if err := k.setGauge(ctx, x); err != nil {
				return err
			}
		}
		for _, p := range g.Positions {
			if err := k.Positions.Set(ctx, collections.Join3(p.Program, p.Gauge, p.Owner), p); err != nil {
				return err
			}
		}
		for _, b := range g.Budgets {
			if err := k.Budgets.Set(ctx, collections.Join(b.Program, b.Denom), b); err != nil {
				return err
			}
		}
		for _, f := range g.Fundings {
			if err := k.Fundings.Set(ctx, collections.Join(f.Program, f.Id), f); err != nil {
				return err
			}
		}
		for _, r := range g.Receipts {
			if err := k.Receipts.Set(ctx, collections.Join3(r.Program, r.Epoch, r.Denom), r); err != nil {
				return err
			}
		}
		if err := k.Operations.Import(ctx, g.Operations); err != nil {
			return err
		}
		return k.checkMoney(ctx, g)
	})
}

// ExportGenesis returns the module's whole state.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	g := &types.GenesisState{Params: params}
	if g.Programs, err = values(ctx, k.Programs); err != nil {
		return nil, err
	}
	if g.Gauges, err = values(ctx, k.Gauges); err != nil {
		return nil, err
	}
	if g.Positions, err = values(ctx, k.Positions); err != nil {
		return nil, err
	}
	if g.Budgets, err = values(ctx, k.Budgets); err != nil {
		return nil, err
	}
	if g.Fundings, err = values(ctx, k.Fundings); err != nil {
		return nil, err
	}
	if g.Receipts, err = values(ctx, k.Receipts); err != nil {
		return nil, err
	}
	g.Operations, err = k.Operations.Export(ctx)
	return g, err
}

// values lists a table in key order.
func values[K, V any](ctx context.Context, table collections.Map[K, V]) ([]V, error) {
	it, err := table.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}

// Invariant checks every record against the others and the budgets and stakes
// against the money. It returns a description of what is wrong.
func (k *Keeper) Invariant(ctx sdk.Context) (string, bool) {
	g, err := k.ExportGenesis(ctx)
	if err == nil {
		err = g.Validate()
	}
	if err == nil {
		err = k.checkMoney(ctx, *g)
	}
	if err != nil {
		return sdk.FormatInvariant(types.ModuleName, "budgets", err.Error()), true //nolint:staticcheck // the crisis keeper still uses it
	}
	return "", false
}

// checkMoney requires the module account to hold every stake and everything
// that the budgets still have.
func (k *Keeper) checkMoney(ctx sdk.Context, g types.GenesisState) error {
	need := map[string]sdkmath.Int{}
	add := func(denom string, v sdkmath.Int) {
		if old, ok := need[denom]; ok {
			v = old.Add(v)
		}
		need[denom] = v
	}
	for _, x := range g.Gauges {
		add(x.LpDenom, x.Staked)
	}
	for _, b := range g.Budgets {
		add(b.Denom, b.Held())
	}
	for denom, v := range need {
		if held := k.bank.GetBalance(ctx, types.Address(), denom).Amount; held.LT(v) {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "the module holds %s%s, not the %s it owes", held, denom, v)
		}
	}
	return nil
}
