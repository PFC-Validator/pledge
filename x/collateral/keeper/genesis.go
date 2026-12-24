package keeper

import (
	"context"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// InitGenesis restores the module's state. It refuses state that disagrees
// with itself, with the balances that back the vaults or with the handlers
// this binary has. x/bank must have started first.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		if err := k.Params.Set(ctx, g.Params); err != nil {
			return err
		}
		for _, v := range g.Vaults {
			if err := k.Vaults.Set(ctx, v.Id, v); err != nil {
				return err
			}
		}
		for _, l := range g.Ledgers {
			vault, err := k.GetVault(ctx, l.Vault)
			if err != nil {
				return err
			}
			if vault.Backend == types.Backend_BACKEND_HOLD {
				err = k.importHeld(ctx, vault, l)
			} else {
				err = k.importLedger(ctx, l)
			}
			if err != nil {
				return err
			}
		}
		for _, r := range g.Reservations {
			if _, ok := k.guards[r.Handler]; !ok && r.IsActive() {
				return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "reservation %s needs handler %s, which is not enabled", r.Id, r.Handler)
			}
			if err := k.Reservations.Set(ctx, r.Id, r); err != nil {
				return err
			}
			if err := k.VaultReservations.Set(ctx, collections.Join(r.Vault, r.Id)); err != nil {
				return err
			}
		}
		for _, c := range g.Claims {
			if err := k.setClaim(ctx, c); err != nil {
				return err
			}
		}
		for _, r := range g.Receipts {
			if err := k.Receipts.Set(ctx, collections.Join(r.Reservation, r.Operation), r); err != nil {
				return err
			}
		}
		return k.Operations.Import(ctx, g.Operations)
	})
}

// importLedger adds a ledger to the escrow total, which the account's balance
// must cover.
func (k *Keeper) importLedger(ctx sdk.Context, l types.Ledger) error {
	total, err := k.escrow.total(ctx, l.Denom)
	if err != nil {
		return err
	}
	held := k.escrow.bank.GetBalance(ctx, k.escrow.address, l.Denom).Amount
	// Written as a subtraction, so that no credit can overflow the sum.
	if l.Credited.GT(held.Sub(total)) {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "the vaults are credited with more %s than the %s in escrow", l.Denom, held)
	}
	if err := k.escrow.totals.Set(ctx, l.Denom, total.Add(l.Credited)); err != nil {
		return err
	}
	return k.Ledgers.Set(ctx, collections.Join(l.Vault, l.Denom), l)
}

// ExportGenesis returns the module's whole state.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	g := &types.GenesisState{Params: params}
	if g.Vaults, err = values(ctx, k.Vaults); err != nil {
		return nil, err
	}
	if g.Ledgers, err = values(ctx, k.Ledgers); err != nil {
		return nil, err
	}
	if g.Reservations, err = values(ctx, k.Reservations); err != nil {
		return nil, err
	}
	if g.Claims, err = values(ctx, k.Claims); err != nil {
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

// Invariant checks every record against the others and the ledgers against
// the money. It returns a description of what is wrong.
func (k *Keeper) Invariant(ctx sdk.Context) (string, bool) {
	if err := k.checkInvariant(ctx); err != nil {
		return sdk.FormatInvariant(types.ModuleName, "ledgers", err.Error()), true //nolint:staticcheck // the crisis keeper still uses it
	}
	return "", false
}

func (k *Keeper) checkInvariant(ctx sdk.Context) error {
	g, err := k.ExportGenesis(ctx)
	if err != nil {
		return err
	}
	if err := g.Validate(); err != nil {
		return err
	}
	if err := k.checkHolds(ctx, g); err != nil {
		return err
	}
	inAccount := make(map[string]bool)
	for _, v := range g.Vaults {
		inAccount[v.Id] = v.Backend == types.Backend_BACKEND_HOLD
	}
	credited := make(map[string]sdkmath.Int)
	for _, l := range g.Ledgers {
		if inAccount[l.Vault] {
			continue
		}
		if sum, ok := credited[l.Denom]; ok {
			credited[l.Denom] = sum.Add(l.Credited)
		} else {
			credited[l.Denom] = l.Credited
		}
		if _, err := k.escrow.backed(ctx, l.Denom); err != nil {
			return err
		}
	}
	broken := func(what string) error { return errorsmod.Wrapf(sdkerrors.ErrLogic, "%s", what) }
	totals := 0
	if err := k.escrow.totals.Walk(ctx, nil, func(denom string, total sdkmath.Int) (bool, error) {
		totals++
		if want, ok := credited[denom]; !ok || !total.Equal(want) {
			return true, broken("the escrow total of " + denom + " is not the sum of the credits")
		}
		return false, nil
	}); err != nil {
		return err
	}
	if totals != len(credited) {
		return broken("a credited denom has no escrow total")
	}
	open := 0
	for _, c := range g.Claims {
		if c.State != types.ClaimState_CLAIM_STATE_OPEN {
			continue
		}
		open++
		amount, err := k.OpenClaims.Get(ctx, collections.Join(c.Reservation, c.ClaimId))
		if err != nil || !amount.Equal(c.Amount) {
			return broken("open claim " + types.PaymentID(c.Reservation, c.ClaimId) + " is not indexed")
		}
	}
	it, err := k.OpenClaims.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	indexed, err := it.Keys()
	if err != nil {
		return err
	}
	if len(indexed) != open {
		return broken("a closed claim is indexed as open")
	}
	return nil
}
