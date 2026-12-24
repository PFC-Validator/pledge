package keeper

import (
	"context"
	"errors"
	"time"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"

	"github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// backends sends each vault to the custody it was created with.
type backends struct {
	escrow escrow
	hold   hold
}

func (b backends) of(vault types.Vault) custody {
	if vault.Backend == types.Backend_BACKEND_HOLD {
		return b.hold
	}
	return b.escrow
}

func (b backends) credit(ctx sdk.Context, vault types.Vault, from sdk.AccAddress, amount sdk.Coin) error {
	return b.of(vault).credit(ctx, vault, from, amount)
}

func (b backends) pay(ctx sdk.Context, vault types.Vault, to sdk.AccAddress, amount sdk.Coin) error {
	return b.of(vault).pay(ctx, vault, to, amount)
}

func (b backends) available(ctx sdk.Context, vault types.Vault, ledger types.Ledger) (sdkmath.Int, error) {
	return b.of(vault).available(ctx, vault, ledger)
}

// holds is how much of each denom is held in an account: the credits of all
// the hold vaults it owns.
type holds = collections.Map[collections.Pair[sdk.AccAddress, string], sdkmath.Int]

func newHolds(sb *collections.SchemaBuilder) holds {
	return collections.NewMap(sb, types.HoldsKey, "holds", collections.PairKeyCodec(sdk.AccAddressKey, collections.StringKey), sdk.IntValue)
}

// hold leaves a vault's funds in its owner's account. The bank keeps the owner
// from spending them, once it was built on HoldAccounts.
type hold struct {
	bank   expected.Bank
	params collections.Item[types.Params]
	held   holds
}

func newHold(sb *collections.SchemaBuilder, bank expected.Bank, params collections.Item[types.Params]) hold {
	return hold{bank, params, newHolds(sb)}
}

func (h hold) total(ctx context.Context, owner sdk.AccAddress, denom string) (sdkmath.Int, error) {
	t, err := h.held.Get(ctx, collections.Join(owner, denom))
	if errors.Is(err, collections.ErrNotFound) {
		return sdkmath.ZeroInt(), nil
	}
	return t, err
}

func (h hold) change(ctx context.Context, owner sdk.AccAddress, denom string, change sdkmath.Int) error {
	total, err := h.total(ctx, owner, denom)
	if err != nil {
		return err
	}
	key := collections.Join(owner, denom)
	switch total = total.Add(change); {
	case total.IsNegative():
		return errorsmod.Wrapf(sdkerrors.ErrLogic, "less %s is held for %s than its vaults have", denom, owner)
	case total.IsZero():
		return h.held.Remove(ctx, key)
	}
	return h.held.Set(ctx, key, total)
}

// backed refuses to go on when an account has less than is held in it.
func (h hold) backed(ctx context.Context, owner sdk.AccAddress, denom string) error {
	total, err := h.total(ctx, owner, denom)
	if err != nil {
		return err
	}
	if has := h.bank.GetBalance(ctx, owner, denom).Amount; has.LT(total) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s has %s%s and %s is held", owner, has, denom, total)
	}
	return nil
}

func (h hold) available(ctx sdk.Context, vault types.Vault, ledger types.Ledger) (sdkmath.Int, error) {
	owner, err := pledgeway.Address("owner", vault.Owner)
	if err != nil {
		return sdkmath.Int{}, err
	}
	return ledger.Available(), h.backed(ctx, owner, ledger.Denom)
}

// credit holds funds that the owner could spend until now.
func (h hold) credit(ctx sdk.Context, vault types.Vault, from sdk.AccAddress, amount sdk.Coin) error {
	if from.String() != vault.Owner {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s can deposit into vault %s", vault.Owner, vault.Id)
	}
	params, err := h.params.Get(ctx)
	if err != nil {
		return err
	}
	limits := types.Params{HoldDenoms: params.HoldDenoms, MaxListLength: types.Ceilings().MaxListLength, MaxIdLength: types.Ceilings().MaxIdLength}
	if err := vault.Validate(limits); err != nil {
		return err
	}
	if ctx.Value(moving{}) != nil {
		return errorsmod.Wrap(pledgeway.ErrState, "a send hook cannot move held funds")
	}
	if err := h.bank.IsSendEnabledCoins(ctx, amount); err != nil {
		return err
	}
	before := h.bank.SpendableCoin(ctx, from, amount.Denom).Amount
	if before.LT(amount.Amount) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s can spend %s%s, not %s", from, before, amount.Denom, amount)
	}
	if err := h.change(ctx, from, amount.Denom, amount.Amount); err != nil {
		return err
	}
	// Without a bank that knows of the hold, it would be a promise only.
	if after := h.bank.SpendableCoin(ctx, from, amount.Denom).Amount; !after.Equal(before.Sub(amount.Amount)) {
		return errorsmod.Wrap(pledgeway.ErrNotAllowed, "the bank does not enforce holds")
	}
	return nil
}

// pay lets go of an amount and sends it in one step. The bank still refuses to
// touch what is held for the owner's other reservations.
func (h hold) pay(ctx sdk.Context, vault types.Vault, to sdk.AccAddress, amount sdk.Coin) error {
	owner, err := pledgeway.Address("owner", vault.Owner)
	if err != nil {
		return err
	}
	if ctx.Value(moving{}) != nil {
		return errorsmod.Wrap(pledgeway.ErrState, "a send hook cannot move held funds")
	}
	if err := h.backed(ctx, owner, amount.Denom); err != nil {
		return err
	}
	if err := h.change(ctx, owner, amount.Denom, amount.Amount.Neg()); err != nil {
		return err
	}
	if to.Equals(owner) {
		return nil
	}
	if h.bank.BlockedAddr(to) {
		return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "%s is not allowed to receive funds", to)
	}
	if err := h.bank.IsSendEnabledCoins(ctx, amount); err != nil {
		return err
	}
	before := h.bank.GetBalance(ctx, to, amount.Denom)
	if err := h.bank.SendCoins(ctx.WithValue(moving{}, true), owner, to, sdk.NewCoins(amount)); err != nil {
		return err
	}
	// A send restriction can redirect a transfer without an error.
	if arrived := h.bank.GetBalance(ctx, to, amount.Denom).Amount.Sub(before.Amount); arrived.LT(amount.Amount) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s of %s reached %s", arrived, amount, to)
	}
	return h.backed(ctx, owner, amount.Denom)
}

// importHeld adds a ledger to what is held in its owner's account, which the
// balance must cover.
func (k *Keeper) importHeld(ctx sdk.Context, vault types.Vault, l types.Ledger) error {
	owner, err := pledgeway.Address("owner", vault.Owner)
	if err != nil {
		return err
	}
	total, err := k.hold.total(ctx, owner, l.Denom)
	if err != nil {
		return err
	}
	// Written as a subtraction, so that no credit can overflow the sum.
	if has := k.hold.bank.GetBalance(ctx, owner, l.Denom).Amount; l.Credited.GT(has.Sub(total)) {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "the vaults of %s are credited with more %s than the %s it has", owner, l.Denom, has)
	}
	if err := k.hold.change(ctx, owner, l.Denom, l.Credited); err != nil {
		return err
	}
	return k.Ledgers.Set(ctx, collections.Join(l.Vault, l.Denom), l)
}

// checkHolds compares what is held with the ledgers and with the balances.
func (k *Keeper) checkHolds(ctx sdk.Context, g *types.GenesisState) error {
	owners := make(map[string]string)
	for _, v := range g.Vaults {
		if v.Backend == types.Backend_BACKEND_HOLD {
			owners[v.Id] = v.Owner
		}
	}
	want := make(map[string]sdkmath.Int)
	for _, l := range g.Ledgers {
		if owner, ok := owners[l.Vault]; ok && l.Credited.IsPositive() {
			key := owner + " " + l.Denom
			if _, ok := want[key]; !ok {
				want[key] = sdkmath.ZeroInt()
			}
			want[key] = want[key].Add(l.Credited)
		}
	}
	found := 0
	if err := k.hold.held.Walk(ctx, nil, func(key collections.Pair[sdk.AccAddress, string], total sdkmath.Int) (bool, error) {
		found++
		if sum, ok := want[key.K1().String()+" "+key.K2()]; !ok || !sum.Equal(total) {
			return true, errorsmod.Wrapf(sdkerrors.ErrLogic, "%s%s is held in %s, which is not the sum of its vaults", total, key.K2(), key.K1())
		}
		return false, k.hold.backed(ctx, key.K1(), key.K2())
	}); err != nil {
		return err
	}
	if found != len(want) {
		return errorsmod.Wrap(sdkerrors.ErrLogic, "a hold vault has funds that are not held")
	}
	return nil
}

// HoldAccounts makes a bank keeper respect holds. The SDK's bank asks an
// account that has a vesting schedule how much of its balance is locked, before
// every debit and for every query of what can be spent. This account keeper
// answers for held funds in the same way, so all copies of the bank keeper and
// all that is built on them follow it. Pass it to the bank's constructor, with
// the store service of x/collateral.
//
// A delegation is the one debit that ignores locked coins. The bank reports it
// to the account, which has no way to return an error, so a delegation of held
// funds panics. That fails the transaction, as a panic for lack of funds in a
// vesting account does.
func HoldAccounts(accounts banktypes.AccountKeeper, store corestore.KVStoreService) banktypes.AccountKeeper {
	sb := collections.NewSchemaBuilder(store)
	held := newHolds(sb)
	if _, err := sb.Build(); err != nil {
		panic(err)
	}
	return holdAccounts{accounts, held}
}

type holdAccounts struct {
	banktypes.AccountKeeper
	held holds
}

func (a holdAccounts) GetAccount(ctx context.Context, address sdk.AccAddress) sdk.AccountI {
	account := a.AccountKeeper.GetAccount(ctx, address)
	if account == nil {
		return nil
	}
	// The bank asks before every debit. An account without holds pays no gas
	// for the look, so its payments cost what they did without this module.
	used := storetypes.NewInfiniteGasMeter()
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	var held sdk.Coins
	if err := a.held.Walk(sdkCtx.WithGasMeter(used), collections.NewPrefixedPairRange[sdk.AccAddress, string](address), func(key collections.Pair[sdk.AccAddress, string], amount sdkmath.Int) (bool, error) {
		held = append(held, sdk.NewCoin(key.K2(), amount))
		return false, nil
	}); err != nil {
		// Going on would let held funds be spent.
		panic(err)
	}
	if len(held) == 0 {
		return account
	}
	sdkCtx.GasMeter().ConsumeGas(used.GasConsumed(), "held funds")
	vesting, _ := account.(banktypes.VestingAccount)
	return heldAccount{account, vesting, held.Sort()}
}

// SetAccount stores the account itself. What is held is not part of it.
func (a holdAccounts) SetAccount(ctx context.Context, account sdk.AccountI) {
	if h, ok := account.(heldAccount); ok {
		account = h.AccountI
	}
	a.AccountKeeper.SetAccount(ctx, account)
}

// heldAccount is an account with holds. vesting is nil without a schedule.
type heldAccount struct {
	sdk.AccountI
	vesting banktypes.VestingAccount
	held    sdk.Coins
}

var _ banktypes.VestingAccount = heldAccount{}

// LockedCoins adds what is held to what has not vested, so that neither can
// stand in for the other.
func (a heldAccount) LockedCoins(now time.Time) sdk.Coins {
	if a.vesting == nil {
		return a.held
	}
	return a.held.Add(a.vesting.LockedCoins(now)...)
}

// TrackDelegation is called with the balance before the delegation.
func (a heldAccount) TrackDelegation(now time.Time, balance, amount sdk.Coins) {
	for _, c := range amount {
		if left := balance.AmountOf(c.Denom).Sub(c.Amount); left.LT(a.held.AmountOf(c.Denom)) {
			panic(errorsmod.Wrapf(sdkerrors.ErrInsufficientFunds, "%s%s of %s is held and cannot be delegated", a.held.AmountOf(c.Denom), c.Denom, a.GetAddress()))
		}
	}
	if a.vesting != nil {
		a.vesting.TrackDelegation(now, balance, amount)
	}
}

func (a heldAccount) TrackUndelegation(amount sdk.Coins) {
	if a.vesting != nil {
		a.vesting.TrackUndelegation(amount)
	}
}

func (a heldAccount) GetOriginalVesting() sdk.Coins {
	if a.vesting == nil {
		return nil
	}
	return a.vesting.GetOriginalVesting()
}

func (a heldAccount) GetDelegatedFree() sdk.Coins {
	if a.vesting == nil {
		return nil
	}
	return a.vesting.GetDelegatedFree()
}

func (a heldAccount) GetDelegatedVesting() sdk.Coins {
	if a.vesting == nil {
		return nil
	}
	return a.vesting.GetDelegatedVesting()
}
