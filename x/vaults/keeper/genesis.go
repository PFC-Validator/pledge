package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/vaults/types"
)

// InitGenesis restores exported state. x/policy, x/bank and x/collateral must
// have been restored first: the pools are compared with what x/collateral holds
// for them, and the issuers with the supply.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		if err := k.claimNamespace(ctx); err != nil {
			return err
		}
		if err := k.Params.Set(ctx, g.Params); err != nil {
			return err
		}
		for _, p := range g.Pools {
			if err := errors.Join(k.checkCustody(ctx, p), k.setPool(ctx, p)); err != nil {
				return err
			}
		}
		for _, s := range g.Shares {
			if err := k.Shares.Set(ctx, collections.Join(s.Pool, s.Owner), s); err != nil {
				return err
			}
		}
		for _, r := range g.Requests {
			if has, err := k.Requests.Has(ctx, collections.Join(r.Pool, r.Id)); err != nil {
				return err
			} else if has {
				return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "request %d of pool %s appears twice", r.Id, r.Pool)
			}
			if err := k.setRequest(ctx, r); err != nil {
				return err
			}
		}
		for _, l := range g.Lines {
			if err := k.Lines.Set(ctx, collections.Join(l.Pool, l.Borrower), l); err != nil {
				return err
			}
		}
		for _, i := range g.Issuers {
			if _, err := k.supply(ctx, i); err != nil {
				return err
			}
			if err := k.Issuers.Set(ctx, i.Id, i); err != nil {
				return err
			}
		}
		for _, m := range g.Minters {
			if err := k.Minters.Set(ctx, collections.Join(m.Issuer, m.Minter), m); err != nil {
				return err
			}
		}
		if g.NextPool != "" {
			if err := k.NextPool.Set(ctx, g.NextPool); err != nil {
				return err
			}
		}
		return k.Operations.Import(ctx, g.Operations)
	})
}

// checkCustody compares a pool with the ledger that x/collateral keeps for it.
func (k *Keeper) checkCustody(ctx sdk.Context, p types.Pool) error {
	for _, denom := range p.Terms.Denoms() {
		credited, err := k.custody.Credited(ctx, p.Custody, denom)
		if err != nil {
			return err
		}
		if held := p.Held(denom); !held.Equal(credited) {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "pool %s counts %s%s and its custody has %s", p.Id, held, denom, credited)
		}
	}
	return nil
}

func values[K, V any](ctx context.Context, m collections.Map[K, V]) ([]V, error) {
	it, err := m.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}

// ExportGenesis returns the whole state in key order.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	g := &types.GenesisState{}
	var err error
	if g.Params, err = k.Params.Get(ctx); err != nil {
		return nil, err
	}
	if g.Pools, err = values(ctx, k.Pools); err != nil {
		return nil, err
	}
	if g.Shares, err = values(ctx, k.Shares); err != nil {
		return nil, err
	}
	if g.Requests, err = values(ctx, k.Requests); err != nil {
		return nil, err
	}
	if g.Lines, err = values(ctx, k.Lines); err != nil {
		return nil, err
	}
	if g.Issuers, err = values(ctx, k.Issuers); err != nil {
		return nil, err
	}
	if g.Minters, err = values(ctx, k.Minters); err != nil {
		return nil, err
	}
	if g.NextPool, err = k.NextPool.Get(ctx); err != nil && !errors.Is(err, collections.ErrNotFound) {
		return nil, err
	}
	g.Operations, err = k.Operations.Export(ctx)
	return g, err
}

// Invariant checks every record against the others and the pools against
// their custody. It returns a description of what is wrong.
func (k *Keeper) Invariant(ctx sdk.Context) (string, bool) {
	err := k.checkInvariant(ctx)
	if err == nil {
		return "", false
	}
	return sdk.FormatInvariant(types.ModuleName, "pools", err.Error()), true //nolint:staticcheck // x/crisis still uses it
}

func (k *Keeper) count(ctx sdk.Context) (pools, issuers int, err error) {
	p, err := values(ctx, k.Pools)
	if err != nil {
		return 0, 0, err
	}
	i, err := values(ctx, k.Issuers)
	return len(p), len(i), err
}

func (k *Keeper) checkInvariant(ctx sdk.Context) error {
	g, err := k.ExportGenesis(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		// x/crisis asks in its own genesis, which comes before this module's.
		pools, issuers, readErr := k.count(ctx)
		if readErr == nil && pools+issuers == 0 {
			return nil
		}
		return errors.Join(err, readErr)
	}
	if err != nil {
		return err
	}
	if err := g.Validate(); err != nil {
		return err
	}
	for _, p := range g.Pools {
		if err := k.checkCustody(ctx, p); err != nil {
			return err
		}
	}
	for _, i := range g.Issuers {
		if _, err := k.supply(ctx, i); err != nil {
			return err
		}
	}
	return nil
}
