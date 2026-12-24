package keeper

import (
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/marketrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

// receive saves the market and then takes coins from an account.
func (k *Keeper) receive(ctx sdk.Context, m types.Market, from string, amount sdk.Coin) error {
	if err := k.Markets.Set(ctx, m.Id, m); err != nil {
		return err
	}
	payer, err := pledgeway.Address("payer", from)
	if err != nil {
		return err
	}
	return k.escrow.Receive(ctx, m.Id, payer, amount)
}

func (k *Keeper) supply(ctx sdk.Context, msg *types.MsgSupply) (sdkmath.Int, error) {
	fail := func(err error) (sdkmath.Int, error) { return sdkmath.Int{}, err }
	if err := positive("amount", msg.Amount); err != nil {
		return fail(err)
	}
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	if msg.Lender != m.Terms.Lender {
		return fail(errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q is not the lender of market %s", msg.Lender, m.Id))
	}
	if err := active(m); err != nil {
		return fail(err)
	}
	m.Supplied, m.Cash = m.Supplied.Add(msg.Amount), m.Cash.Add(msg.Amount)
	if err := room("the lender's funds", m.Supplied); err != nil {
		return fail(err)
	}
	emit(ctx, "MarketSupplied", m.Id, attr("operation_id", msg.OperationId), attr("amount", msg.Amount.String()))
	return m.Supplied, k.receive(ctx, m, msg.Lender, debt(m, msg.Amount))
}

func (k *Keeper) redeem(ctx sdk.Context, msg *types.MsgRedeem) (types.MsgRedeemResponse, error) {
	fail := func(err error) (types.MsgRedeemResponse, error) { return types.MsgRedeemResponse{}, err }
	if msg.Amount.IsNil() || msg.Amount.IsNegative() || msg.Amount.IsZero() && !msg.Inventory {
		return fail(errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "there is nothing to redeem"))
	}
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	if msg.Lender != m.Terms.Lender {
		return fail(errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q is not the lender of market %s", msg.Lender, m.Id))
	}
	if msg.Amount.GT(m.Cash) {
		return fail(errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s of market %s are not lent", m.Cash, m.Id))
	}
	inventory := sdkmath.ZeroInt()
	if msg.Inventory {
		inventory = m.Inventory
		m.Supplied, m.Inventory, m.InventoryValue = m.Supplied.Sub(m.InventoryValue), sdkmath.ZeroInt(), sdkmath.ZeroInt()
	}
	m.Supplied, m.Cash = m.Supplied.Sub(msg.Amount), m.Cash.Sub(msg.Amount)
	paid := []sdk.Coin{debt(m, msg.Amount), collateral(m, inventory)}
	for _, c := range paid {
		if err := market.Payout(ctx, k.policy, types.ActionRedeem, msg.Lender, msg.Lender, c); err != nil {
			return fail(err)
		}
	}
	if err := k.gate(ctx, m, types.ActionRedeem, operation(msg.Lender, msg.OperationId), false, paid...); err != nil {
		return fail(err)
	}
	if err := k.Markets.Set(ctx, m.Id, m); err != nil {
		return fail(err)
	}
	if err := k.pay(ctx, m, msg.Lender, paid...); err != nil {
		return fail(err)
	}
	emit(ctx, "MarketRedeemed", m.Id, attr("operation_id", msg.OperationId), attr("amount", msg.Amount.String()), attr("inventory", inventory.String()))
	return types.MsgRedeemResponse{Supplied: m.Supplied, Collateral: inventory}, nil
}

func (k *Keeper) fundReserve(ctx sdk.Context, msg *types.MsgFundReserve) (sdkmath.Int, error) {
	fail := func(err error) (sdkmath.Int, error) { return sdkmath.Int{}, err }
	if err := positive("amount", msg.Amount); err != nil {
		return fail(err)
	}
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	m.Reserve = m.Reserve.Add(msg.Amount)
	if err := room("the reserve", m.Reserve); err != nil {
		return fail(err)
	}
	emit(ctx, "ReserveFunded", m.Id, attr("operation_id", msg.OperationId), attr("amount", msg.Amount.String()))
	return m.Reserve, k.receive(ctx, m, msg.Payer, debt(m, msg.Amount))
}

func (k *Keeper) coverDeficit(ctx sdk.Context, msg *types.MsgCoverDeficit) (sdkmath.Int, error) {
	fail := func(err error) (sdkmath.Int, error) { return sdkmath.Int{}, err }
	if err := positive("amount", msg.Amount); err != nil {
		return fail(err)
	}
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	if msg.Amount.GT(m.Deficit) {
		return fail(errorsmod.Wrapf(pledgeway.ErrInsufficient, "the deficit of market %s is only %s", m.Id, m.Deficit))
	}
	m.Deficit, m.Cash = m.Deficit.Sub(msg.Amount), m.Cash.Add(msg.Amount)
	emit(ctx, "DeficitCovered", m.Id, attr("operation_id", msg.OperationId), attr("amount", msg.Amount.String()))
	return m.Deficit, k.receive(ctx, m, msg.Payer, debt(m, msg.Amount))
}

func (k *Keeper) withdrawReserve(ctx sdk.Context, msg *types.MsgWithdrawReserve) (sdkmath.Int, error) {
	fail := func(err error) (sdkmath.Int, error) { return sdkmath.Int{}, err }
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	if msg.Owner != m.Owner {
		return fail(errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own market %s", msg.Owner, m.Id))
	}
	if m.Lifecycle != types.Lifecycle_LIFECYCLE_SETTLED || m.Debt.IsPositive() || !m.Reserve.IsPositive() {
		return fail(errorsmod.Wrapf(pledgeway.ErrState, "the reserve of market %s is free once the market is settled and nobody owes anything", m.Id))
	}
	amount := debt(m, m.Reserve)
	m.Reserve = sdkmath.ZeroInt()
	if err := market.Payout(ctx, k.policy, types.ActionPayout, msg.Owner, msg.Owner, amount); err != nil {
		return fail(err)
	}
	if err := k.gate(ctx, m, types.ActionExit, operation(msg.Owner, msg.OperationId), false, amount); err != nil {
		return fail(err)
	}
	if err := k.Markets.Set(ctx, m.Id, m); err != nil {
		return fail(err)
	}
	emit(ctx, "ReserveWithdrawn", m.Id, attr("operation_id", msg.OperationId), attr("amount", amount.String()))
	return amount.Amount, k.pay(ctx, m, msg.Owner, amount)
}

// depositCollateral needs neither a price nor a permission, so that a borrower
// can always make a position safer.
func (k *Keeper) depositCollateral(ctx sdk.Context, msg *types.MsgDepositCollateral) (sdkmath.Int, error) {
	fail := func(err error) (sdkmath.Int, error) { return sdkmath.Int{}, err }
	if err := positive("amount", msg.Amount); err != nil {
		return fail(err)
	}
	if _, err := pledgeway.Address("borrower", msg.Borrower); err != nil {
		return fail(err)
	}
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	p, err := k.position(ctx, m.Id, msg.Borrower)
	if err != nil {
		return fail(err)
	}
	if err := active(m); err != nil && p.Debt.IsZero() {
		return fail(err)
	}
	p.Collateral, m.Collateral = p.Collateral.Add(msg.Amount), m.Collateral.Add(msg.Amount)
	if err := room("the market's collateral", m.CollateralOwed()); err != nil {
		return fail(err)
	}
	if err := k.save(ctx, m, p); err != nil {
		return fail(err)
	}
	emit(ctx, "CollateralDeposited", m.Id, attr("operation_id", msg.OperationId), attr("borrower", p.Borrower), attr("amount", msg.Amount.String()))
	return p.Collateral, k.receive(ctx, m, msg.Payer, collateral(m, msg.Amount))
}

func (k *Keeper) withdrawCollateral(ctx sdk.Context, msg *types.MsgWithdrawCollateral) (sdkmath.Int, error) {
	fail := func(err error) (sdkmath.Int, error) { return sdkmath.Int{}, err }
	if err := positive("amount", msg.Amount); err != nil {
		return fail(err)
	}
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	p, err := k.position(ctx, m.Id, msg.Borrower)
	if err != nil {
		return fail(err)
	}
	if msg.Amount.GT(p.Collateral) {
		return fail(errorsmod.Wrapf(pledgeway.ErrInsufficient, "the position has %s", p.Collateral))
	}
	p.Collateral, m.Collateral = p.Collateral.Sub(msg.Amount), m.Collateral.Sub(msg.Amount)
	paid, op := collateral(m, msg.Amount), operation(msg.Borrower, msg.OperationId)
	if p.Debt.IsZero() {
		if err := market.Payout(ctx, k.policy, types.ActionExit, msg.Borrower, msg.Borrower, paid); err != nil {
			return fail(err)
		}
		if err := k.gate(ctx, m, types.ActionExit, op, false, paid); err != nil {
			return fail(err)
		}
	} else if err := k.addRisk(ctx, &m, &p, types.ActionWithdrawMargin, op, paid); err != nil {
		return fail(err)
	}
	if err := k.save(ctx, m, p); err != nil {
		return fail(err)
	}
	emit(ctx, "CollateralWithdrawn", m.Id, attr("operation_id", msg.OperationId), attr("borrower", p.Borrower), attr("amount", msg.Amount.String()))
	return p.Collateral, k.pay(ctx, m, msg.Borrower, paid)
}

// addRisk checks a position as it will be against a usable price, the market's
// scope and every policy. paid is what the borrower gets for it.
func (k *Keeper) addRisk(ctx sdk.Context, m *types.Market, p *types.Position, action, op string, paid sdk.Coin) error {
	if err := active(*m); err != nil {
		return err
	}
	price, err := k.price(ctx, *m)
	if err != nil {
		return err
	}
	if value := m.Rate(price).Value(p.Collateral); !types.Within(p.Debt, value, m.Config.BorrowLtvBps) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "a debt of %s needs more collateral than one worth %s", p.Debt, value)
	}
	impair(m, p, sdkmath.ZeroInt())
	if _, err := k.policy.Authorize(ctx, policytypes.Action{
		Scope: m.Id, Action: action, Principal: p.Borrower, Signer: p.Borrower, Denom: paid.Denom, Amount: paid.Amount, Recipient: p.Borrower, Operation: op,
	}); err != nil {
		return err
	}
	return k.gate(ctx, *m, action, op, true, paid)
}

func (k *Keeper) borrow(ctx sdk.Context, msg *types.MsgBorrow) (sdkmath.Int, error) {
	fail := func(err error) (sdkmath.Int, error) { return sdkmath.Int{}, err }
	if err := positive("amount", msg.Amount); err != nil {
		return fail(err)
	}
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	p, err := k.position(ctx, m.Id, msg.Borrower)
	if err != nil {
		return fail(err)
	}
	// While a loss is open, a new loan would only move it to someone else.
	if m.Deficit.IsPositive() {
		return fail(pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrHeld, "market %s has an open deficit of %s", m.Id, m.Deficit), types.ReasonDeficit))
	}
	if m.Impaired.IsPositive() {
		return fail(pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrHeld, "market %s expects a loss of %s", m.Id, m.Impaired), types.ReasonImpaired))
	}
	if msg.Amount.GT(m.Cash) {
		return fail(errorsmod.Wrapf(pledgeway.ErrInsufficient, "market %s has %s to lend", m.Id, m.Cash))
	}
	m.Cash, m.Debt, p.Debt = m.Cash.Sub(msg.Amount), m.Debt.Add(msg.Amount), p.Debt.Add(msg.Amount)
	if m.Debt.GT(m.Config.DebtCeiling) || p.Debt.LT(m.Config.MinDebt) {
		return fail(errorsmod.Wrapf(pledgeway.ErrLimit, "a debt must be at least %s, and all debts at most %s", m.Config.MinDebt, m.Config.DebtCeiling))
	}
	paid := debt(m, msg.Amount)
	if err := k.addRisk(ctx, &m, &p, types.ActionBorrow, operation(msg.Borrower, msg.OperationId), paid); err != nil {
		return fail(err)
	}
	if err := k.save(ctx, m, p); err != nil {
		return fail(err)
	}
	emit(ctx, "Borrowed", m.Id, attr("operation_id", msg.OperationId), attr("borrower", p.Borrower), attr("amount", msg.Amount.String()))
	return p.Debt, k.pay(ctx, m, msg.Borrower, paid)
}

// repay needs neither a price nor a permission.
func (k *Keeper) repay(ctx sdk.Context, msg *types.MsgRepay) (sdkmath.Int, error) {
	fail := func(err error) (sdkmath.Int, error) { return sdkmath.Int{}, err }
	if err := positive("amount", msg.Amount); err != nil {
		return fail(err)
	}
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	p, err := k.position(ctx, m.Id, msg.Borrower)
	if err != nil {
		return fail(err)
	}
	if msg.Amount.GT(p.Debt) {
		return fail(errorsmod.Wrapf(pledgeway.ErrInsufficient, "the position owes only %s", p.Debt))
	}
	p.Debt, m.Debt, m.Cash = p.Debt.Sub(msg.Amount), m.Debt.Sub(msg.Amount), m.Cash.Add(msg.Amount)
	impair(&m, &p, sdkmath.MaxInt(sdkmath.ZeroInt(), p.Impaired.Sub(msg.Amount)))
	if err := k.save(ctx, m, p); err != nil {
		return fail(err)
	}
	emit(ctx, "Repaid", m.Id, attr("operation_id", msg.OperationId), attr("borrower", p.Borrower), attr("amount", msg.Amount.String()))
	return p.Debt, k.receive(ctx, m, msg.Payer, debt(m, msg.Amount))
}

// withdrawCredit needs no operation ID: what was paid is no longer a credit.
func (k *Keeper) withdrawCredit(ctx sdk.Context, msg *types.MsgWithdrawCredit) (sdkmath.Int, error) {
	fail := func(err error) (sdkmath.Int, error) { return sdkmath.Int{}, err }
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	p, err := k.position(ctx, m.Id, msg.Borrower)
	if err != nil {
		return fail(err)
	}
	if !p.Credit.IsPositive() {
		return fail(errorsmod.Wrap(pledgeway.ErrState, "the position has no credit"))
	}
	paid := debt(m, p.Credit)
	m.Credits, p.Credit = m.Credits.Sub(p.Credit), sdkmath.ZeroInt()
	if err := market.Payout(ctx, k.policy, types.ActionPayout, msg.Borrower, msg.Signer, paid); err != nil {
		return fail(err)
	}
	if err := k.save(ctx, m, p); err != nil {
		return fail(err)
	}
	emit(ctx, "CreditWithdrawn", m.Id, attr("borrower", p.Borrower), attr("amount", paid.String()))
	return paid.Amount, k.pay(ctx, m, msg.Borrower, paid)
}
