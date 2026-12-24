package keeper

import (
	"errors"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/exact"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

// deposit needs neither a price nor a permission, so that a trader can always
// make a position safer.
func (k *Keeper) deposit(ctx sdk.Context, msg *types.MsgDeposit) (sdkmath.Int, error) {
	fail := func(err error) (sdkmath.Int, error) { return sdkmath.Int{}, err }
	if err := positive("amount", msg.Amount); err != nil {
		return fail(err)
	}
	if _, err := pledgeway.Address("trader", msg.Trader); err != nil {
		return fail(err)
	}
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	p, err := k.position(ctx, m, msg.Trader)
	if err != nil {
		return fail(err)
	}
	// While a market waits for its final price a margin can still matter.
	if m.Lifecycle != types.Lifecycle_LIFECYCLE_SETTLEMENT_ONLY || p.Lots == 0 {
		if err := active(m); err != nil {
			return fail(err)
		}
	}
	p.Margin, m.Margin = p.Margin.Add(msg.Amount), m.Margin.Add(msg.Amount)
	if err := room("the market's margin", m.Margin); err != nil {
		return fail(err)
	}
	if err := k.save(ctx, m, p); err != nil {
		return fail(err)
	}
	emit(ctx, "MarginDeposited", m.Id, attr("operation_id", msg.OperationId), attr("trader", p.Trader), attr("amount", msg.Amount.String()))
	return p.Margin, k.receive(ctx, m, msg.Payer, msg.Amount)
}

// withdraw pays a trader margin. What backs no position needs no price.
func (k *Keeper) withdraw(ctx sdk.Context, msg *types.MsgWithdraw) (*types.MsgWithdrawResponse, error) {
	if !exact.NotNegative(msg.Amount) {
		return nil, errorsmod.Wrap(pledgeway.ErrLimit, "amount must be zero or more and at most 2^128")
	}
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return nil, err
	}
	p, err := k.position(ctx, m, msg.Trader)
	if err != nil {
		return nil, err
	}
	free, err := k.free(ctx, &m, &p)
	if err != nil {
		return nil, err
	}
	amount := msg.Amount
	if amount.IsZero() {
		amount = free
	}
	if !amount.IsPositive() || amount.GT(free) {
		return nil, errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s can be withdrawn", free)
	}
	action := types.ActionExit
	if p.Lots != 0 {
		action = types.ActionWithdrawMargin
	}
	p.Margin, m.Margin = p.Margin.Sub(amount), m.Margin.Sub(amount)
	if err := k.payOut(ctx, m, action, p.Lots != 0, p.Trader, msg.OperationId, amount, p); err != nil {
		return nil, err
	}
	return &types.MsgWithdrawResponse{Amount: amount, Margin: p.Margin, Claim: p.Claim}, nil
}

// free settles what can be settled of an account and returns the margin that
// its owner may take.
func (k *Keeper) free(ctx sdk.Context, m *types.Market, p *types.Position) (sdkmath.Int, error) {
	if m.Lifecycle == types.Lifecycle_LIFECYCLE_FINALIZING && p.Lots != 0 {
		if err := k.closeFinal(ctx, m, p); err != nil {
			return sdkmath.Int{}, err
		}
	}
	p.SettleFunding(*m)
	m.PayClaim(p)
	if m.Lifecycle == types.Lifecycle_LIFECYCLE_SETTLED {
		m.PaySettled(p)
	}
	if p.Lots == 0 {
		return p.Margin, nil
	}
	if err := active(*m); err != nil {
		return sdkmath.Int{}, err
	}
	q, err := k.price(ctx, *m)
	if err != nil {
		return sdkmath.Int{}, err
	}
	if !q.reliable {
		return sdkmath.Int{}, unreliable(*m)
	}
	return p.Withdrawable(p.Risk(m.Terms, q.mark), m.Config.InitialMarginBps), nil
}

func unreliable(m types.Market) error {
	return pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrHeld, "trades in market %s are too far from its index", m.Id), types.ReasonMarkUnreliable)
}

// payOut saves the records, asks the scope and the chain's policy, and pays.
func (k *Keeper) payOut(ctx sdk.Context, m types.Market, action string, addsRisk bool, to, op string, amount sdkmath.Int, positions ...types.Position) error {
	if err := k.save(ctx, m, positions...); err != nil {
		return err
	}
	if err := k.gate(ctx, m, action, operation(to, op), addsRisk, amount); err != nil {
		return err
	}
	if err := market.Payout(ctx, k.policy, action, to, to, quote(m, amount)); err != nil {
		return err
	}
	emit(ctx, "FundsWithdrawn", m.Id, attr("operation_id", op), attr("recipient", to), attr("action", action), attr("amount", amount.String()))
	return k.pay(ctx, m, to, amount)
}

// settleLoss moves an unrealized loss into the pool while claims wait for it.
// It takes no more than they need, and leaves the equity as it is.
func (k *Keeper) settleLoss(ctx sdk.Context, msg *types.MsgSettleLoss) (sdkmath.Int, error) {
	fail := func(err error) (sdkmath.Int, error) { return sdkmath.Int{}, err }
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	if err := active(m); err != nil {
		return fail(err)
	}
	p, err := k.position(ctx, m, msg.Trader)
	if err != nil {
		return fail(err)
	}
	q, err := k.price(ctx, m)
	if err != nil {
		return fail(err)
	}
	p.SettleFunding(m)
	loss := sdkmath.MinInt(p.Risk(m.Terms, q.mark).Unrealized.Neg(), sdkmath.MinInt(m.Claims.Sub(m.Pool), p.Funds()))
	if p.Lots == 0 || !loss.IsPositive() {
		return fail(errorsmod.Wrap(pledgeway.ErrState, "the position has no loss that a claim is waiting for"))
	}
	if shortfall := m.Realize(&p, loss.Neg()); !shortfall.IsZero() {
		return fail(errors.New("a loss within the position's funds left a shortfall"))
	}
	p.Cost = p.Cost.Sub(loss)
	emit(ctx, "LossSettled", m.Id, attr("trader", p.Trader), attr("mark", number(q.mark)), attr("amount", loss.String()))
	return loss, k.save(ctx, m, p)
}
