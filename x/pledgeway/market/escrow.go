// Package market holds what the modules that keep other people's coins at a
// price have in common: one custody address for each object, usable reference
// prices.
package market

import (
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/address"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// Escrow keeps each object's coins at an address of its own, so that no
// mistake in one object's records can reach another one's coins. Nobody has a
// key for such an address. Coins that are sent there unasked stay there, and
// no record counts them.
type Escrow struct {
	bank   expected.Bank
	module string
}

// NewEscrow returns the custody of a module's objects.
func NewEscrow(bank expected.Bank, module string) Escrow { return Escrow{bank, module} }

// Address is where an object's coins are.
func (e Escrow) Address(object string) sdk.AccAddress {
	return address.Module(e.module, []byte(object))
}

// Held is what an object's address has.
func (e Escrow) Held(ctx sdk.Context, object, denom string) sdkmath.Int {
	return e.bank.GetBalance(ctx, e.Address(object), denom).Amount
}

// Backed refuses to go on when custody has less than the records say. No
// message can cause that. If it happens, paying on would let the first owners
// take what belongs to the last.
func (e Escrow) Backed(ctx sdk.Context, object, denom string, owed sdkmath.Int) error {
	if held := e.Held(ctx, object, denom); held.LT(owed) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "custody of %s is short of %s%s", object, owed.Sub(held), denom)
	}
	return nil
}

// moving marks the context of a transfer.
type moving struct{}

// Receive takes an amount into an object's custody, or fails unless all of it
// arrived.
func (e Escrow) Receive(ctx sdk.Context, object string, from sdk.AccAddress, amount sdk.Coin) error {
	return e.move(ctx, from, e.Address(object), amount)
}

// Pay sends an amount out of an object's custody, or fails unless all of it
// arrived and nothing else left. The caller has lowered its records before.
func (e Escrow) Pay(ctx sdk.Context, object string, to sdk.AccAddress, amount sdk.Coin) error {
	if e.bank.BlockedAddr(to) {
		return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "%s is not allowed to receive funds", to)
	}
	return e.move(ctx, e.Address(object), to, amount)
}

// Expect runs a transfer that someone else makes into an object's custody, and
// fails unless the amount arrived.
func (e Escrow) Expect(ctx sdk.Context, object string, amount sdk.Coin, transfer func(sdk.Context) error) error {
	before := e.Held(ctx, object, amount.Denom)
	if err := transfer(ctx); err != nil {
		return err
	}
	if arrived := e.Held(ctx, object, amount.Denom).Sub(before); arrived.LT(amount.Amount) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s of %s reached the custody of %s", arrived, amount, object)
	}
	return nil
}

// move sends a positive amount and checks both balances. The bank's keeper
// does not check SendEnabled, only its Msg server does.
func (e Escrow) move(ctx sdk.Context, from, to sdk.AccAddress, amount sdk.Coin) error {
	if amount.Amount.IsZero() {
		return nil
	}
	// A denom's send hook can be a contract. A movement that it starts in the
	// middle of this one would hide what this one moved.
	if ctx.Value(moving{}) != nil {
		return errorsmod.Wrap(pledgeway.ErrState, "a send hook cannot move funds in custody")
	}
	if from.Equals(to) {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "custody cannot pay itself")
	}
	if err := e.bank.IsSendEnabledCoins(ctx, amount); err != nil {
		return err
	}
	had, has := e.bank.GetBalance(ctx, from, amount.Denom).Amount, e.bank.GetBalance(ctx, to, amount.Denom).Amount
	if had.LT(amount.Amount) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s has %s%s and needs %s", from, had, amount.Denom, amount)
	}
	if err := e.bank.SendCoins(ctx.WithValue(moving{}, true), from, to, sdk.NewCoins(amount)); err != nil {
		return err
	}
	// A send restriction can redirect a transfer without an error, and a hook
	// can move more than was asked for.
	left := had.Sub(e.bank.GetBalance(ctx, from, amount.Denom).Amount)
	arrived := e.bank.GetBalance(ctx, to, amount.Denom).Amount.Sub(has)
	if left.GT(amount.Amount) || arrived.LT(amount.Amount) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "a transfer of %s took %s and delivered %s", amount, left, arrived)
	}
	return nil
}
