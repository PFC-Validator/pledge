package keeper

import (
	"bytes"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/fees/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

func (h handle) Reserve(ctx sdk.Context, c types.Charge) (r types.Reservation, replayed bool, err error) {
	if c.Fill != "" {
		return r, false, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a reservation has no fill")
	}
	c.Module, c.Fill = h.module, reservedFill
	c = c.Normalize()
	if err := c.Validate(); err != nil {
		return r, false, err
	}
	digest, err := c.Digest()
	if err != nil {
		return r, false, err
	}
	key := collections.Join(c.Module, c.Operation)
	old, found, err := find(ctx, h.k.Reservations, key)
	if err != nil {
		return r, false, err
	}
	if found {
		before, err := old.Charge.Digest()
		if err != nil {
			return r, false, err
		}
		if !bytes.Equal(before, digest) {
			return r, false, used(c)
		}
		return old, true, nil
	}
	err = atomically(ctx, func(ctx sdk.Context) error {
		r, err = h.k.reserve(ctx, c)
		return err
	})
	if err != nil {
		return types.Reservation{}, false, err
	}
	return r, false, nil
}

func (k *Keeper) reserve(ctx sdk.Context, c types.Charge) (types.Reservation, error) {
	key := collections.Join(c.Module, c.Operation)
	if charged, err := k.Series.Has(ctx, key); err != nil {
		return types.Reservation{}, err
	} else if charged {
		return types.Reservation{}, used(c)
	}
	if ended, err := k.Receipts.Has(ctx, collections.Join3(c.Module, c.Operation, c.Fill)); err != nil {
		return types.Reservation{}, err
	} else if ended {
		return types.Reservation{}, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrState, "operation %s of %s has ended", c.Operation, c.Module))
	}
	rule, revision, err := k.price(ctx, c)
	if err != nil {
		return types.Reservation{}, err
	}
	r := types.Reservation{Charge: c, Rule: rule, Revision: revision, Height: ctx.BlockHeight(),
		Held: sdk.Coin{Denom: c.Basis.Denom, Amount: sdkmath.ZeroInt()}}
	if rule.Formula != types.Formula_FORMULA_ZERO {
		if r.Held, err = rule.Due(c.Basis, c.Terms.MaxFee.Denom); err != nil {
			return types.Reservation{}, err
		}
		if err := c.Terms.Allow(c.Basis, r.Held); err != nil {
			return types.Reservation{}, pledgeway.Terminal(err)
		}
	}
	if err := k.Reservations.Set(ctx, key, r); err != nil {
		return types.Reservation{}, err
	}
	emit(ctx, "FeeReserved", c.Module+"."+c.Action, text("operation_id", c.Operation), text("payer", c.Payer),
		number("revision", revision), text("held", r.Held.Amount.String()), text("denom", r.Held.Denom))
	if r.Held.Amount.IsZero() {
		return r, nil
	}
	if err := add(ctx, k.Held, r.Held.Denom, r.Held.Amount); err != nil {
		return types.Reservation{}, err
	}
	payer, err := pledgeway.Address("payer", c.Payer)
	if err != nil {
		return types.Reservation{}, err
	}
	if err := k.checkPayer(ctx, payer, r.Held, c.Protected); err != nil {
		return types.Reservation{}, err
	}
	err = k.move(ctx, payer, self, r.Held, func(coins sdk.Coins) error {
		return k.bank.SendCoinsFromAccountToModule(ctx, payer, types.ModuleName, coins)
	})
	if err != nil {
		return types.Reservation{}, err
	}
	return r, k.checkBacked(ctx, r.Held.Denom)
}

// checkBacked compares what is reserved with what the module account has.
func (k *Keeper) checkBacked(ctx sdk.Context, denom string) error {
	held, err := amount(ctx, k.Held, denom)
	if err != nil {
		return err
	}
	if balance := k.bank.GetBalance(ctx, self, denom).Amount; balance.LT(held) {
		return errorsmod.Wrapf(sdkerrors.ErrLogic, "reserved fees of %s%s are backed by %s", held, denom, balance)
	}
	return nil
}

func (h handle) Settle(ctx sdk.Context, operation string, basis sdk.Coin) (types.Receipt, bool, error) {
	if basis.Amount.IsNil() {
		basis.Amount = sdkmath.ZeroInt()
	}
	return h.end(ctx, operation, types.Outcome_OUTCOME_COLLECTED, &basis)
}

func (h handle) Release(ctx sdk.Context, operation string) (types.Receipt, bool, error) {
	return h.end(ctx, operation, types.Outcome_OUTCOME_RELEASED, nil)
}

func (h handle) end(ctx sdk.Context, operation string, outcome types.Outcome, basis *sdk.Coin) (receipt types.Receipt, replayed bool, err error) {
	if err := pledgeway.ValidateID(operation, types.MaxIDLength); err != nil {
		return receipt, false, err
	}
	key := collections.Join(h.module, operation)
	r, found, err := find(ctx, h.k.Reservations, key)
	if err != nil {
		return receipt, false, err
	}
	if !found {
		old, ended, err := find(ctx, h.k.Receipts, collections.Join3(h.module, operation, reservedFill))
		if err != nil {
			return receipt, false, err
		}
		if !ended {
			return receipt, false, errorsmod.Wrapf(pledgeway.ErrNotFound, "no fee is reserved for operation %s of %s", operation, h.module)
		}
		if old.Outcome != outcome || basis != nil && (old.Basis.Denom != basis.Denom || !old.Basis.Amount.Equal(basis.Amount)) {
			return receipt, false, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrConflict, "operation %s of %s ended differently", operation, h.module))
		}
		return old, true, nil
	}
	err = atomically(ctx, func(ctx sdk.Context) error {
		receipt, err = h.k.end(ctx, r, outcome, basis)
		return err
	})
	if err != nil {
		return types.Receipt{}, false, err
	}
	return receipt, false, nil
}

// end pays the fee for what really settled and gives the rest back. The rule
// is the one that was in force when the payer committed.
func (k *Keeper) end(ctx sdk.Context, r types.Reservation, outcome types.Outcome, basis *sdk.Coin) (types.Receipt, error) {
	c := r.Charge
	fee := sdk.Coin{Denom: r.Held.Denom, Amount: sdkmath.ZeroInt()}
	c.Basis.Amount = sdkmath.ZeroInt()
	if basis != nil {
		if basis.Denom != c.Basis.Denom || basis.Amount.IsNegative() || basis.Amount.GT(r.Charge.Basis.Amount) {
			return types.Receipt{}, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "operation %s settled more than it reserved a fee for", c.Operation)
		}
		c.Basis = *basis
		var err error
		if fee, err = r.Rule.Due(c.Basis, r.Held.Denom); err != nil {
			return types.Receipt{}, err
		}
	}
	digest, err := c.Digest()
	if err != nil {
		return types.Receipt{}, err
	}
	refund := r.Held.Amount.Sub(fee.Amount)
	if refund.IsNegative() {
		return types.Receipt{}, errorsmod.Wrapf(sdkerrors.ErrLogic, "the fee of operation %s is over what is reserved", c.Operation)
	}
	receipt := types.Receipt{
		Module: c.Module, Action: c.Action, Instance: c.Instance, Operation: c.Operation, Fill: c.Fill, Payer: c.Payer,
		Revision: r.Revision, Basis: c.Basis, Fee: fee, Refunded: refund, Outcome: outcome, Height: ctx.BlockHeight(), Digest: digest,
	}
	if fee.Amount.IsPositive() {
		receipt.Credits = r.Rule.Split(fee.Amount)
	}
	if err := k.Reservations.Remove(ctx, collections.Join(c.Module, c.Operation)); err != nil {
		return types.Receipt{}, err
	}
	if err := k.finish(ctx, receipt); err != nil {
		return types.Receipt{}, err
	}
	if r.Held.Amount.IsZero() {
		return receipt, nil
	}
	if err := add(ctx, k.Held, r.Held.Denom, r.Held.Amount.Neg()); err != nil {
		return types.Receipt{}, err
	}
	if err := k.credit(ctx, self, receipt); err != nil {
		return types.Receipt{}, err
	}
	payer, err := pledgeway.Address("payer", c.Payer)
	if err != nil {
		return types.Receipt{}, err
	}
	err = k.move(ctx, self, payer, sdk.Coin{Denom: r.Held.Denom, Amount: refund}, func(coins sdk.Coins) error {
		return k.bank.SendCoinsFromModuleToAccount(ctx, types.ModuleName, payer, coins)
	})
	if err != nil {
		return types.Receipt{}, err
	}
	return receipt, k.checkBacked(ctx, r.Held.Denom)
}
