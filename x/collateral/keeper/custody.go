package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	"github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// custody holds a vault's funds. The keeper owns the ledgers and asks custody
// to make the money match them.
type custody interface {
	// credit takes an amount from the depositor into the vault, or fails
	// unless all of it arrived.
	credit(ctx sdk.Context, vault types.Vault, from sdk.AccAddress, amount sdk.Coin) error
	// pay sends an amount of the vault's funds, or fails unless all of it
	// arrived. The ledger was already lowered.
	pay(ctx sdk.Context, vault types.Vault, to sdk.AccAddress, amount sdk.Coin) error
	// available is how much of the ledger's unreserved credit can be used.
	available(ctx sdk.Context, vault types.Vault, ledger types.Ledger) (sdkmath.Int, error)
}

// escrow keeps every vault's funds in the module account.
type escrow struct {
	bank    expected.Bank
	address sdk.AccAddress
	// totals is the sum of the ledgers' credits for each denom.
	totals collections.Map[string, sdkmath.Int]
}

func newEscrow(sb *collections.SchemaBuilder, bank expected.Bank) escrow {
	return escrow{
		bank: bank, address: authtypes.NewModuleAddress(types.ModuleName),
		totals: collections.NewMap(sb, types.EscrowTotalsKey, "escrow_totals", collections.StringKey, sdk.IntValue),
	}
}

func (e escrow) total(ctx sdk.Context, denom string) (sdkmath.Int, error) {
	t, err := e.totals.Get(ctx, denom)
	if errors.Is(err, collections.ErrNotFound) {
		return sdkmath.ZeroInt(), nil
	}
	return t, err
}

// unmatched is what the account holds beyond the vaults' credits.
func (e escrow) unmatched(ctx sdk.Context, denom string) (sdkmath.Int, error) {
	total, err := e.total(ctx, denom)
	if err != nil {
		return sdkmath.Int{}, err
	}
	return e.bank.GetBalance(ctx, e.address, denom).Amount.Sub(total), nil
}

// backed refuses to go on when the account holds less than the credits. No
// message can cause that, but if it happens, paying on would let the first
// vaults take what belongs to the last.
func (e escrow) backed(ctx sdk.Context, denom string) (sdkmath.Int, error) {
	unmatched, err := e.unmatched(ctx, denom)
	if err == nil && unmatched.IsNegative() {
		err = errorsmod.Wrapf(pledgeway.ErrInsufficient, "escrow is short of %s%s", unmatched.Neg(), denom)
	}
	return unmatched, err
}

func (e escrow) available(ctx sdk.Context, _ types.Vault, ledger types.Ledger) (sdkmath.Int, error) {
	if _, err := e.backed(ctx, ledger.Denom); err != nil {
		return sdkmath.Int{}, err
	}
	return ledger.Available(), nil
}

func (e escrow) credit(ctx sdk.Context, _ types.Vault, from sdk.AccAddress, amount sdk.Coin) error {
	return e.move(ctx, amount, amount.Amount, func(ctx sdk.Context) error {
		return e.bank.SendCoinsFromAccountToModule(ctx, from, types.ModuleName, sdk.NewCoins(amount))
	})
}

func (e escrow) pay(ctx sdk.Context, _ types.Vault, to sdk.AccAddress, amount sdk.Coin) error {
	if e.bank.BlockedAddr(to) {
		return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "%s is not allowed to receive funds", to)
	}
	before := e.bank.GetBalance(ctx, to, amount.Denom)
	if err := e.move(ctx, amount, amount.Amount.Neg(), func(ctx sdk.Context) error {
		return e.bank.SendCoinsFromModuleToAccount(ctx, types.ModuleName, to, sdk.NewCoins(amount))
	}); err != nil {
		return err
	}
	// A send restriction can redirect a transfer without an error.
	arrived := e.bank.GetBalance(ctx, to, amount.Denom).Amount.Sub(before.Amount)
	if arrived.LT(amount.Amount) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s of %s reached %s", arrived, amount, to)
	}
	return nil
}

// moving marks the context of a transfer.
type moving struct{}

// move changes the total and sends. The account must hold no less beyond the
// credits afterwards. The bank's own keeper does not check SendEnabled, only
// its Msg server does.
func (e escrow) move(ctx sdk.Context, amount sdk.Coin, change sdkmath.Int, send func(sdk.Context) error) error {
	// A denom's send hook can be a contract. A deposit or payment that it
	// starts in the middle of this one would hide what this one moved.
	if ctx.Value(moving{}) != nil {
		return errorsmod.Wrap(pledgeway.ErrState, "a send hook cannot move escrowed funds")
	}
	if err := e.bank.IsSendEnabledCoins(ctx, amount); err != nil {
		return err
	}
	before, err := e.backed(ctx, amount.Denom)
	if err != nil {
		return err
	}
	total, err := e.total(ctx, amount.Denom)
	if err != nil {
		return err
	}
	if err := e.totals.Set(ctx, amount.Denom, total.Add(change)); err != nil {
		return err
	}
	if err := send(ctx.WithValue(moving{}, true)); err != nil {
		return err
	}
	after, err := e.unmatched(ctx, amount.Denom)
	if err != nil {
		return err
	}
	if after.LT(before) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "the transfer of %s left escrow short of %s", amount, before.Sub(after))
	}
	return nil
}
