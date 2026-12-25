package keeper

import (
	"context"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// InitGenesis restores the book. It refuses one that disagrees with itself,
// with the custody accounts or with the venue kinds this binary has. x/bank
// must have started first.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	return nested(ctx, func(ctx sdk.Context) error {
		if err := k.Params.Set(ctx, g.Params); err != nil {
			return err
		}
		if len(g.SimulatedPools) > 0 && k.simulated == nil {
			return errorsmod.Wrap(pledgeway.ErrNotAllowed, "this chain has no simulated pools")
		}
		for _, v := range g.Venues {
			if err := k.Venues.Set(ctx, v.Id, v); err != nil {
				return err
			}
		}
		for _, a := range g.Accounts {
			if err := k.Accounts.Set(ctx, a.Id, a); err != nil {
				return err
			}
			if err := k.Custodies.Set(ctx, a.Custody, a.Id); err != nil {
				return err
			}
		}
		for _, t := range g.Terms {
			if err := k.Terms.Set(ctx, collections.Join(t.Account, t.Terms.Version), t.Terms); err != nil {
				return err
			}
		}
		for _, b := range g.Balances {
			if err := k.Balances.Set(ctx, collections.Join(b.Account, b.Denom), b); err != nil {
				return err
			}
		}
		for _, f := range g.Fundings {
			if err := k.Fundings.Set(ctx, collections.Join(f.Account, f.OperationId), f); err != nil {
				return err
			}
		}
		for _, p := range g.Positions {
			if err := k.setPosition(ctx, p); err != nil {
				return err
			}
		}
		for _, l := range g.Lots {
			if err := k.Lots.Set(ctx, lotID(l), l); err != nil {
				return err
			}
			if l.Shares.IsPositive() {
				if err := k.OpenLots.Set(ctx, lotID(l)); err != nil {
					return err
				}
			}
		}
		for _, h := range g.Harvests {
			if err := k.Harvests.Set(ctx, collections.Join(h.Account, h.Sequence), h); err != nil {
				return err
			}
		}
		for _, p := range g.SimulatedPools {
			if err := k.SimulatedPools.Set(ctx, p.Id, p); err != nil {
				return err
			}
		}
		for _, h := range g.SimulatedHolders {
			if err := k.SimulatedHolders.Set(ctx, collections.Join(h.Pool, h.Holder), h); err != nil {
				return err
			}
		}
		if err := k.Operations.Import(ctx, g.Operations); err != nil {
			return err
		}
		return k.checkCustody(ctx, g)
	})
}

// ExportGenesis returns the module's whole state.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	g := &types.GenesisState{Params: params}
	if g.Venues, err = values(ctx, k.Venues); err != nil {
		return nil, err
	}
	if g.Accounts, err = values(ctx, k.Accounts); err != nil {
		return nil, err
	}
	if err := k.Terms.Walk(ctx, nil, func(key numberKey, t types.Terms) (bool, error) {
		g.Terms = append(g.Terms, types.AccountTerms{Account: key.K1(), Terms: t})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if g.Balances, err = values(ctx, k.Balances); err != nil {
		return nil, err
	}
	if g.Fundings, err = values(ctx, k.Fundings); err != nil {
		return nil, err
	}
	if g.Positions, err = values(ctx, k.Positions); err != nil {
		return nil, err
	}
	if g.Lots, err = values(ctx, k.Lots); err != nil {
		return nil, err
	}
	if g.Harvests, err = values(ctx, k.Harvests); err != nil {
		return nil, err
	}
	if g.SimulatedPools, err = values(ctx, k.SimulatedPools); err != nil {
		return nil, err
	}
	if g.SimulatedHolders, err = values(ctx, k.SimulatedHolders); err != nil {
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

// Invariant checks every record against the others and the book against the
// money and the shares. It returns a description of what is wrong.
func (k *Keeper) Invariant(ctx sdk.Context) (string, bool) {
	g, err := k.ExportGenesis(ctx)
	if err == nil {
		err = g.Validate()
	}
	if err == nil {
		err = k.checkCustody(ctx, *g)
	}
	if err != nil {
		return sdk.FormatInvariant(types.ModuleName, "ledgers", err.Error()), true //nolint:staticcheck // the crisis keeper still uses it
	}
	return "", false
}

// checkCustody compares the book with what the custody accounts and the
// venues hold.
func (k *Keeper) checkCustody(ctx sdk.Context, g types.GenesisState) error {
	short := func(what, owner string, extra sdkmath.Int) error {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s lacks %s of %s", owner, extra.Neg(), what)
	}
	for _, b := range g.Balances {
		extra, err := k.unrecognized(ctx, b.Account, b.Denom)
		if err != nil {
			return err
		}
		if extra.IsNegative() {
			return short(b.Denom, b.Account, extra)
		}
	}
	managed := map[string]sdkmath.Int{}
	for _, v := range g.Venues {
		managed[v.Id] = sdkmath.ZeroInt()
	}
	for _, p := range g.Positions {
		managed[p.Venue] = managed[p.Venue].Add(p.Shares)
		v, err := k.GetVenue(ctx, p.Venue)
		if err != nil {
			return err
		}
		adapter, ok := k.venues[v.Kind]
		if !ok {
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "venue kind %s is not enabled", v.Kind)
		}
		held, err := adapter.Shares(ctx, types.CustodyAddress(p.Account), v.Pool)
		if err != nil {
			return err
		}
		if held.LT(p.Shares) {
			return short("the shares of "+v.Id, p.Account, held.Sub(p.Shares))
		}
	}
	for _, v := range g.Venues {
		total, err := k.ManagedShares(ctx, v.Id)
		if err != nil {
			return err
		}
		if !total.Equal(managed[v.Id]) {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s counts %s managed shares, and its positions have %s", v.Id, total, managed[v.Id])
		}
	}
	for _, p := range g.SimulatedPools {
		held := custody{k, types.SimulatedPoolAddress(p.Id)}.coins(ctx, p.DenomA, p.DenomB)
		for i, want := range []sdkmath.Int{p.ReserveA.Add(p.UnclaimedA), p.ReserveB.Add(p.UnclaimedB)} {
			if held[i].LT(want) {
				return short("its reserves", "simulated pool "+p.Id, held[i].Sub(want))
			}
		}
	}
	return nil
}
