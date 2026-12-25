package keeper

import (
	"bytes"
	"fmt"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	"github.com/terra-money/core/v2/x/fees/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// reservedFill is the fill of the receipt that ends a reservation.
const reservedFill = "result"

var self = authtypes.NewModuleAddress(types.ModuleName)

// handle is what one module gets. Holding it is the proof of being that
// module.
type handle struct {
	k      *Keeper
	module string
}

var _ expected.Fees = handle{}

// For returns a module's handle. The application calls it while it is wired,
// for a module whose code collects its fees. It panics for a module that the
// catalogue does not know.
func (k *Keeper) For(module string) expected.Fees {
	if !types.KnownModule(module) {
		panic(fmt.Sprintf("x/fees has no actions for module %q", module))
	}
	k.collectors[module] = true
	return handle{k, module}
}

func (h handle) Quote(ctx sdk.Context, action, instance string, basis sdk.Coin, feeDenom string) (types.Quote, error) {
	active, _, err := h.k.schedules(ctx)
	if err != nil {
		return types.Quote{}, err
	}
	return quote(active, h.module, action, instance, basis, feeDenom)
}

func quote(s types.Schedule, module, action, instance string, basis sdk.Coin, feeDenom string) (types.Quote, error) {
	if _, ok := types.FindAction(module, action); !ok {
		return types.Quote{}, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "module %.40q has no action %.40q", module, action)
	}
	if basis.Amount.IsNil() {
		basis.Amount = sdkmath.ZeroInt()
	}
	if err := types.CheckAmount("basis", basis.Amount); err != nil {
		return types.Quote{}, err
	}
	if feeDenom == "" {
		feeDenom = basis.Denom
	}
	rule := s.Resolve(module, action, instance)
	fee, err := rule.Due(basis, feeDenom)
	return types.Quote{Revision: s.Revision, Rule: rule, Fee: fee}, err
}

// price returns the rule for a charge and checks that the payer signed for
// it. Only a superseded revision and an expiry are final: a payer who signed
// for the pending revision has to wait.
func (k *Keeper) price(ctx sdk.Context, c types.Charge) (types.Rule, uint64, error) {
	active, _, err := k.schedules(ctx)
	if err != nil {
		return types.Rule{}, 0, err
	}
	rule := active.Resolve(c.Module, c.Action, c.Instance)
	t := c.Terms
	if t == nil {
		if rule.Formula != types.Formula_FORMULA_ZERO {
			return rule, 0, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s.%s has a price and the payer signed no fee", c.Module, c.Action)
		}
		return rule, active.Revision, nil
	}
	switch {
	case t.Revision < active.Revision:
		return rule, 0, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrState, "the payer signed for fee schedule %d, and %d is in force", t.Revision, active.Revision))
	case t.Revision > active.Revision:
		return rule, 0, errorsmod.Wrapf(pledgeway.ErrState, "fee schedule %d is not in force yet", t.Revision)
	case t.Action != c.Action || t.Instance != c.Instance:
		return rule, 0, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrUnauthorized, "the payer signed for %.40q on %.80q", t.Action, t.Instance))
	case t.Expires.Reached(ctx):
		return rule, 0, pledgeway.Terminal(errorsmod.Wrap(pledgeway.ErrExpired, "signed fee terms"))
	}
	return rule, active.Revision, nil
}

func (h handle) Collect(ctx sdk.Context, c types.Charge) (receipt types.Receipt, replayed bool, err error) {
	c.Module = h.module
	c = c.Normalize()
	if err := c.Validate(); err != nil {
		return receipt, false, err
	}
	digest, err := c.Digest()
	if err != nil {
		return receipt, false, err
	}
	old, found, err := find(ctx, h.k.Receipts, collections.Join3(c.Module, c.Operation, c.Fill))
	if err != nil {
		return receipt, false, err
	}
	if found {
		if !bytes.Equal(old.Digest, digest) {
			return receipt, false, used(c)
		}
		return old, true, nil
	}
	err = atomically(ctx, func(ctx sdk.Context) error {
		receipt, err = h.k.collect(ctx, c, digest)
		return err
	})
	if err != nil {
		return types.Receipt{}, false, err
	}
	return receipt, false, nil
}

func used(c types.Charge) error {
	return pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrConflict, "operation %s of %s was charged on other terms", c.Operation, c.Module))
}

// series returns what earlier fills of an operation paid. It refuses an
// operation that has a reservation, open or ended: that is all its payer
// signed for.
func (k *Keeper) series(ctx sdk.Context, c types.Charge) (types.Series, bool, error) {
	key := collections.Join(c.Module, c.Operation)
	s, continued, err := find(ctx, k.Series, key)
	if err != nil || continued {
		return s, continued, err
	}
	reserved, err := k.Reservations.Has(ctx, key)
	if err == nil && !reserved {
		// Without a series, this receipt can only be a reservation's.
		reserved, err = k.Receipts.Has(ctx, collections.Join3(c.Module, c.Operation, reservedFill))
	}
	if err == nil && reserved {
		err = used(c)
	}
	return s, false, err
}

func (k *Keeper) collect(ctx sdk.Context, c types.Charge, digest []byte) (types.Receipt, error) {
	key := collections.Join(c.Module, c.Operation)
	series, continued, err := k.series(ctx, c)
	if err != nil {
		return types.Receipt{}, err
	}
	if continued && !continues(series, c) {
		return types.Receipt{}, used(c)
	}
	rule, revision, err := k.price(ctx, c)
	if err != nil {
		return types.Receipt{}, err
	}
	receipt := types.Receipt{
		Module: c.Module, Action: c.Action, Instance: c.Instance, Operation: c.Operation, Fill: c.Fill, Payer: c.Payer,
		Revision: revision, Basis: c.Basis, Fee: sdk.Coin{Denom: c.Basis.Denom, Amount: sdkmath.ZeroInt()},
		Refunded: sdkmath.ZeroInt(), Outcome: types.Outcome_OUTCOME_COLLECTED, Height: ctx.BlockHeight(), Digest: digest,
	}
	if rule.Formula == types.Formula_FORMULA_ZERO {
		return receipt, nil
	}
	if !continued {
		series = types.Series{
			Module: c.Module, Operation: c.Operation, Payer: c.Payer, Action: c.Action, Instance: c.Instance, Terms: c.Terms, Revision: revision,
			Basis: sdk.Coin{Denom: c.Basis.Denom, Amount: sdkmath.ZeroInt()}, Fee: sdk.Coin{Denom: c.Terms.MaxFee.Denom, Amount: sdkmath.ZeroInt()},
		}
	}
	paid := series.Fee.Amount
	series.Basis.Amount = series.Basis.Amount.Add(c.Basis.Amount)
	if err := types.CheckAmount("the settled total", series.Basis.Amount); err != nil {
		return types.Receipt{}, err
	}
	if series.Fee, err = rule.Due(series.Basis, c.Terms.MaxFee.Denom); err != nil {
		return types.Receipt{}, err
	}
	if err := c.Terms.Allow(series.Basis, series.Fee); err != nil {
		return types.Receipt{}, pledgeway.Terminal(err)
	}
	receipt.Fee = sdk.Coin{Denom: series.Fee.Denom, Amount: series.Fee.Amount.Sub(paid)}
	receipt.Credits = rule.Split(receipt.Fee.Amount)

	// The records come before the funds move, because a denom's send hook can
	// call back and must find the operation charged.
	if err := k.Series.Set(ctx, key, series); err != nil {
		return types.Receipt{}, err
	}
	if err := k.finish(ctx, receipt); err != nil {
		return types.Receipt{}, err
	}
	payer, err := pledgeway.Address("payer", c.Payer)
	if err != nil {
		return types.Receipt{}, err
	}
	if err := k.checkPayer(ctx, payer, receipt.Fee, c.Protected); err != nil {
		return types.Receipt{}, err
	}
	return receipt, k.credit(ctx, payer, receipt)
}

// continues reports whether a fill belongs to the operation that others
// started: the same payer under the same signature.
func continues(s types.Series, c types.Charge) bool {
	if s.Terms == nil || c.Terms == nil || s.Payer != c.Payer || s.Action != c.Action || s.Instance != c.Instance || s.Basis.Denom != c.Basis.Denom {
		return false
	}
	a, errA := s.Terms.Marshal()
	b, errB := c.Terms.Marshal()
	return errA == nil && errB == nil && bytes.Equal(a, b)
}

func (k *Keeper) finish(ctx sdk.Context, r types.Receipt) error {
	if err := k.Receipts.Set(ctx, collections.Join3(r.Module, r.Operation, r.Fill), r); err != nil {
		return err
	}
	name := "FeeCollected"
	if r.Outcome == types.Outcome_OUTCOME_RELEASED {
		name = "FeeReleased"
	}
	emit(ctx, name, r.Module+"."+r.Action, text("operation_id", r.Operation), text("fill", r.Fill), text("instance", r.Instance),
		text("payer", r.Payer), number("revision", r.Revision), text("fee", r.Fee.Amount.String()), text("denom", r.Fee.Denom),
		text("refunded", r.Refunded.String()))
	return nil
}

// checkPayer makes sure that the fee comes out of money that is the payer's
// alone. An account that holds other people's funds can never pay one.
func (k *Keeper) checkPayer(ctx sdk.Context, payer sdk.AccAddress, fee sdk.Coin, protected sdkmath.Int) error {
	if fee.Amount.IsZero() {
		return nil
	}
	if k.bank.BlockedAddr(payer) || payer.Equals(self) {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "%s holds funds for others and pays no fees", payer)
	}
	spendable := k.bank.SpendableCoin(ctx, payer, fee.Denom).Amount
	if spendable.Sub(fee.Amount).LT(protected) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s has %s%s, of which %s is protected, so it cannot pay a fee of %s",
			payer, spendable, fee.Denom, protected, fee.Amount)
	}
	return nil
}

// credit pays every part of a fee and adds the community's part to the
// period's revenue.
func (k *Keeper) credit(ctx sdk.Context, from sdk.AccAddress, r types.Receipt) error {
	for _, c := range r.Credits {
		part := sdk.Coin{Denom: r.Fee.Denom, Amount: c.Amount}
		if c.Destination == "" {
			if err := k.fundPool(ctx, from, part); err != nil {
				return err
			}
			continue
		}
		to, err := pledgeway.Address("destination", c.Destination)
		if err != nil {
			return err
		}
		if k.bank.BlockedAddr(to) {
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "%s cannot receive fees", c.Destination)
		}
		if err := k.move(ctx, from, to, part, func(coins sdk.Coins) error { return k.bank.SendCoins(ctx, from, to, coins) }); err != nil {
			return err
		}
	}
	return nil
}

func (k *Keeper) fundPool(ctx sdk.Context, from sdk.AccAddress, part sdk.Coin) error {
	before, err := k.pool.Balance(ctx, part.Denom)
	if err != nil {
		return err
	}
	if err := k.move(ctx, from, nil, part, func(coins sdk.Coins) error { return k.pool.FundCommunityPool(ctx, coins, from) }); err != nil {
		return err
	}
	after, err := k.pool.Balance(ctx, part.Denom)
	if err != nil {
		return err
	}
	if !after.Sub(before).Equal(sdkmath.LegacyNewDecFromInt(part.Amount)) {
		return errorsmod.Wrapf(sdkerrors.ErrLogic, "the community pool was not credited with exactly %s", part)
	}
	period, open, err := k.currentPeriod(ctx)
	if err != nil || !open {
		return err
	}
	return add(ctx, k.Credits, collections.Join(part.Denom, period), part.Amount)
}

// move sends coins and checks that both balances changed by exactly that. A
// send hook could have moved something else.
func (k *Keeper) move(ctx sdk.Context, from, to sdk.AccAddress, coin sdk.Coin, send func(sdk.Coins) error) error {
	if !coin.Amount.IsPositive() {
		return nil
	}
	if err := k.bank.IsSendEnabledCoins(ctx, coin); err != nil {
		return err
	}
	balance := func(a sdk.AccAddress) sdkmath.Int { return k.bank.GetBalance(ctx, a, coin.Denom).Amount }
	fromBefore, toBefore := balance(from), sdkmath.ZeroInt()
	if to != nil {
		toBefore = balance(to)
	}
	if err := send(sdk.NewCoins(coin)); err != nil {
		return err
	}
	if from.Equals(to) {
		return nil
	}
	if !fromBefore.Sub(balance(from)).Equal(coin.Amount) || to != nil && !balance(to).Sub(toBefore).Equal(coin.Amount) {
		return errorsmod.Wrapf(sdkerrors.ErrLogic, "a fee payment of %s changed the balances by something else", coin)
	}
	return nil
}
