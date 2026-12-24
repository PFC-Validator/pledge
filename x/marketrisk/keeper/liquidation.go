package keeper

import (
	"encoding/hex"
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/marketrisk/types"
	operationalrisk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/exact"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

// work counts a liquidation that repays an amount, or that closes its
// position. Each market has a number of positions for every block, so that no
// market can use up another one's. A position counts once, however often it is
// sold. To be sold again in the same block it has to repay more than all that
// block repaid before. That lets a full sale follow one that somebody kept
// small, and the doubling bounds how many there can be.
func (k *Keeper) work(ctx sdk.Context, m *types.Market, p *types.Position, repaid sdkmath.Int, closes bool) error {
	height := ctx.BlockHeight()
	if p.LiquidatedHeight == height {
		if !closes && repaid.LTE(p.BlockRepaid) {
			return pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrLimit, "this block already repaid %s of the position, and another sale has to repay more", p.BlockRepaid), types.ReasonThroughput)
		}
		p.BlockRepaid = p.BlockRepaid.Add(repaid)
		return nil
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if m.LiquidationHeight != height {
		m.LiquidationHeight, m.BlockPositions = height, 0
	}
	if m.BlockPositions >= params.MaxBlockLiquidations {
		return pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrLimit, "this block already liquidated %d positions of market %s", m.BlockPositions, m.Id), types.ReasonThroughput)
	}
	m.BlockPositions++
	p.LiquidatedHeight, p.BlockRepaid = height, repaid
	return nil
}

// liquidate sells collateral of a position that owes too much. Every part of
// the decision is made here from current state: whether the position can be
// liquidated, how much to sell, and what the queue would pay.
func (k *Keeper) liquidate(ctx sdk.Context, msg *types.MsgLiquidate) (types.Liquidation, error) {
	fail := func(err error) (types.Liquidation, error) { return types.Liquidation{}, err }
	if !exact.NotNegative(msg.MinRepay) || !exact.NotNegative(msg.MaxCollateral) {
		return fail(errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "min_repay and max_collateral must be zero or more"))
	}
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	if err := active(m); err != nil {
		return fail(err)
	}
	p, err := k.position(ctx, m.Id, msg.Borrower)
	if err != nil {
		return fail(err)
	}
	price, err := k.price(ctx, m)
	if err != nil {
		return fail(err)
	}
	c, rate := m.Config, m.Rate(price)
	value := rate.Value(p.Collateral)
	if types.Within(p.Debt, value, c.LiquidationLtvBps) {
		return fail(errorsmod.Wrapf(pledgeway.ErrState, "the position owes %s against %s and cannot be liquidated", p.Debt, value))
	}
	target := exact.MulDivUp(p.Debt, sdkmath.NewInt(int64(c.CloseFactorBps)), sdkmath.NewInt(types.BasisPoints))
	full := p.Debt.MulRaw(types.BasisPoints).GTE(value.MulRaw(int64(c.FullLtvBps)))
	if full || p.Debt.Sub(target).LT(c.MinDebt) {
		target = p.Debt
	}
	m.LastLiquidation++
	zero := sdkmath.ZeroInt()
	l := types.Liquidation{
		Market: m.Id, Id: m.LastLiquidation, Borrower: p.Borrower, Liquidator: msg.Liquidator, Price: price, ConfigVersion: c.Version,
		DebtBefore: p.Debt, CollateralBefore: p.Collateral, Shortfall: zero, ReserveDraw: zero, Deficit: zero, Height: ctx.BlockHeight(),
	}
	sale := expected.LiquidationSale{
		Queue: c.Queue, Market: m.Id, Liquidation: number(l.Id), PriceNum: rate.Num, PriceDen: rate.Den, MaxCollateral: p.Collateral,
		Target: target, MaxDiscountBps: c.MaxDiscountBps, Liquidator: msg.Liquidator, ProceedsTo: k.escrow.Address(m.Id),
	}
	if msg.MaxCollateral.IsPositive() {
		sale.MaxCollateral = sdkmath.MinInt(sale.MaxCollateral, msg.MaxCollateral)
	}
	quote, err := k.queue.Quote(ctx, sale)
	if err != nil {
		return fail(err)
	}
	toDebt := quote.Net().Sub(quote.ReserveFee)
	l.Seized, l.Proceeds, l.LiquidatorFee, l.ReserveFee = quote.Collateral, quote.Proceeds, quote.LiquidatorFee, quote.ReserveFee
	l.Repaid = sdkmath.MinInt(toDebt, p.Debt)
	l.Surplus = toDebt.Sub(l.Repaid)
	left, owed := p.Collateral.Sub(l.Seized), p.Debt.Sub(l.Repaid)
	switch {
	case !l.Seized.IsPositive():
		return fail(errorsmod.Wrapf(pledgeway.ErrInsufficient, "queue %s has no active bid that can buy", c.Queue))
	case l.Repaid.LT(msg.MinRepay):
		return fail(errorsmod.Wrapf(pledgeway.ErrInsufficient, "the sale would repay %s and not %s", l.Repaid, msg.MinRepay))
	case left.IsZero():
		// The whole position is gone, whatever it brought in.
	case l.Repaid.LT(sdkmath.MinInt(target, c.MinPartialRepay)):
		return fail(errorsmod.Wrapf(pledgeway.ErrInsufficient, "the sale would repay %s, and a partial one needs %s", l.Repaid, c.MinPartialRepay))
	case !full && !types.Improved(owed, left, p.Debt, p.Collateral):
		return fail(errorsmod.Wrap(pledgeway.ErrInsufficient, "the sale would leave the position worse than it is"))
	}
	if err := k.work(ctx, &m, &p, l.Repaid, left.IsZero() || owed.IsZero()); err != nil {
		return fail(err)
	}
	if err := k.gate(ctx, m, types.ActionLiquidate, operation(msg.Liquidator, msg.OperationId), false, collateral(m, l.Seized)); err != nil {
		return fail(err)
	}

	p.Collateral, m.Collateral = left, m.Collateral.Sub(l.Seized)
	p.Debt, m.Debt, m.Cash = owed, m.Debt.Sub(l.Repaid), m.Cash.Add(l.Repaid)
	p.Credit, m.Credits, m.Reserve = p.Credit.Add(l.Surplus), m.Credits.Add(l.Surplus), m.Reserve.Add(l.ReserveFee)
	if left.IsZero() {
		k.absorb(ctx, &m, &p, &l)
	}
	impair(&m, &p, sdkmath.MaxInt(zero, p.Debt.Sub(rate.Value(left))))
	if err := k.record(ctx, m, p, l); err != nil {
		return fail(err)
	}

	if err := k.escrow.Expect(ctx, m.Id, debt(m, quote.Net()), func(ctx sdk.Context) error {
		fill, err := k.queue.Fill(ctx, sale, func(ctx sdk.Context, to sdk.AccAddress, sold sdk.Coin) error {
			return k.escrow.Pay(ctx, m.Id, to, sold)
		})
		if err != nil {
			return err
		}
		if !fill.Collateral.Equal(quote.Collateral) || !fill.Proceeds.Equal(quote.Proceeds) || !fill.LiquidatorFee.Equal(quote.LiquidatorFee) || !fill.ReserveFee.Equal(quote.ReserveFee) {
			return errorsmod.Wrap(sdkerrors.ErrLogic, "the queue did not fill what it quoted")
		}
		return nil
	}); err != nil {
		return fail(err)
	}
	return l, k.backed(ctx, m)
}

// absorb resolves a debt that has no collateral left, in the declared order:
// first the reserve, up to its limit for one liquidation, then the lender.
func (k *Keeper) absorb(ctx sdk.Context, m *types.Market, p *types.Position, l *types.Liquidation) {
	if p.Debt.IsZero() {
		return
	}
	l.Shortfall = p.Debt
	l.ReserveDraw = sdkmath.MinInt(l.Shortfall, sdkmath.MinInt(m.Reserve, m.Config.MaxReserveDraw))
	l.Deficit = l.Shortfall.Sub(l.ReserveDraw)
	m.Reserve, m.Cash, m.ReserveDrawn = m.Reserve.Sub(l.ReserveDraw), m.Cash.Add(l.ReserveDraw), m.ReserveDrawn.Add(l.ReserveDraw)
	m.Deficit, m.DeficitTotal = m.Deficit.Add(l.Deficit), m.DeficitTotal.Add(l.Deficit)
	m.Debt, p.Debt = m.Debt.Sub(l.Shortfall), sdkmath.ZeroInt()
	emit(ctx, "ShortfallResolved", m.Id, attr("liquidation", number(l.Id)), attr("shortfall", l.Shortfall.String()),
		attr("reserve_draw", l.ReserveDraw.String()), attr("deficit", l.Deficit.String()))
}

func (k *Keeper) record(ctx sdk.Context, m types.Market, p types.Position, l types.Liquidation) error {
	if err := k.Liquidations.Set(ctx, collections.Join(m.Id, l.Id), l); err != nil {
		return err
	}
	emit(ctx, "PositionLiquidated", m.Id, attr("liquidation", number(l.Id)), attr("borrower", l.Borrower), attr("liquidator", l.Liquidator),
		attr("settlement", strconv.FormatBool(l.Settlement)), attr("seized", l.Seized.String()), attr("repaid", l.Repaid.String()), attr("surplus", l.Surplus.String()))
	return k.save(ctx, m, p)
}

// settlePosition exchanges a debt for collateral at the final price. The
// borrower may do it at once, and anyone after the exit time.
func (k *Keeper) settlePosition(ctx sdk.Context, msg *types.MsgSettlePosition) (types.Liquidation, error) {
	fail := func(err error) (types.Liquidation, error) { return types.Liquidation{}, err }
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	if m.Lifecycle != types.Lifecycle_LIFECYCLE_SETTLED {
		return fail(errorsmod.Wrapf(pledgeway.ErrState, "market %s is in %s", m.Id, m.Lifecycle))
	}
	if msg.Signer != msg.Borrower && ctx.BlockTime().Unix() < m.SettledUnixTime+m.Terms.ExitSeconds {
		return fail(errorsmod.Wrap(pledgeway.ErrUnauthorized, "only the borrower can settle the position during the exit time"))
	}
	p, err := k.position(ctx, m.Id, msg.Borrower)
	if err != nil {
		return fail(err)
	}
	if p.Debt.IsZero() {
		return fail(errorsmod.Wrap(pledgeway.ErrState, "the position owes nothing"))
	}
	rate := m.Rate(*m.FinalPrice)
	m.LastLiquidation++
	zero := sdkmath.ZeroInt()
	l := types.Liquidation{
		Market: m.Id, Id: m.LastLiquidation, Borrower: p.Borrower, Liquidator: msg.Signer, Settlement: true, Price: *m.FinalPrice, ConfigVersion: m.Config.Version,
		DebtBefore: p.Debt, CollateralBefore: p.Collateral, Seized: sdkmath.MinInt(p.Collateral, rate.Collateral(p.Debt)),
		Proceeds: zero, LiquidatorFee: zero, ReserveFee: zero, Surplus: zero, Shortfall: zero, ReserveDraw: zero, Deficit: zero, Height: ctx.BlockHeight(),
	}
	l.Repaid = sdkmath.MinInt(p.Debt, rate.Value(l.Seized))
	if err := k.gate(ctx, m, types.ActionSettle, "settle/"+number(l.Id), false, collateral(m, l.Seized)); err != nil {
		return fail(err)
	}
	p.Collateral, m.Collateral, m.Inventory = p.Collateral.Sub(l.Seized), m.Collateral.Sub(l.Seized), m.Inventory.Add(l.Seized)
	p.Debt, m.Debt, m.InventoryValue = p.Debt.Sub(l.Repaid), m.Debt.Sub(l.Repaid), m.InventoryValue.Add(l.Repaid)
	k.absorb(ctx, &m, &p, &l)
	impair(&m, &p, zero)
	return l, k.record(ctx, m, p, l)
}

// markPosition records the part of a debt that its collateral is not worth.
// Without a bid nothing can be sold, and the loss must still be visible.
func (k *Keeper) markPosition(ctx sdk.Context, msg *types.MsgMarkPosition) (sdkmath.Int, error) {
	fail := func(err error) (sdkmath.Int, error) { return sdkmath.Int{}, err }
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	p, err := k.Positions.Get(ctx, collections.Join(m.Id, msg.Borrower))
	if err != nil {
		return fail(market.NotFound(err, "position", msg.Borrower))
	}
	price, err := k.price(ctx, m)
	if err != nil {
		return fail(err)
	}
	impair(&m, &p, sdkmath.MaxInt(sdkmath.ZeroInt(), p.Debt.Sub(m.Rate(price).Value(p.Collateral))))
	emit(ctx, "PositionMarked", m.Id, attr("borrower", p.Borrower), attr("impaired", p.Impaired.String()))
	return p.Impaired, k.save(ctx, m, p)
}

// observe reports the market to its scope. Signals that the scope does not
// have, or expects from someone else, are left out.
func (k *Keeper) observe(ctx sdk.Context, id string) ([]string, error) {
	m, err := k.load(ctx, id)
	if err != nil {
		return nil, err
	}
	if m.ObservedHeight == ctx.BlockHeight() {
		return nil, errorsmod.Wrap(pledgeway.ErrState, "this block already has an observation of the market")
	}
	m.ObservedHeight = ctx.BlockHeight()
	if err := k.Markets.Set(ctx, id, m); err != nil {
		return nil, err
	}
	now := ctx.BlockTime().Unix()
	gap := sdkmath.ZeroInt()
	for _, d := range []struct {
		denom string
		owed  sdkmath.Int
	}{{m.Terms.CollateralDenom, m.CollateralOwed()}, {m.Terms.DebtDenom, m.DebtOwed()}} {
		gap = sdkmath.MaxInt(gap, d.owed.Sub(k.escrow.Held(ctx, id, d.denom)))
	}
	list := []operationalrisk.Observation{
		{Signal: types.SignalCustodyGap, ObservedUnixTime: now, Value: gap},
		{Signal: types.SignalDeficit, ObservedUnixTime: now, Value: sdkmath.MinInt(m.Deficit, exact.MaxAmount())},
	}
	// Without a usable price the scope's own rule for a stale signal applies.
	if p, err := k.price(ctx, m); err == nil {
		list = append(list, operationalrisk.Observation{
			Signal: types.SignalPrice, ObservedUnixTime: p.ObservedUnixTime, Value: exact.Capped(p.Mantissa, exact.Pow10(18), exact.Pow10(p.Scale)),
		})
	} else if !errors.Is(err, pledgeway.ErrHeld) {
		return nil, err
	}
	commitment, err := k.snapshot(ctx, m)
	if err != nil {
		return nil, err
	}
	var accepted []string
	for _, o := range list {
		o.SchemaVersion, o.Unit, o.Revision, o.Commitment = 1, types.SignalUnit, uint64(ctx.BlockHeight()), commitment
		outcome, err := k.risk.Observe(ctx, scope(id), o)
		switch {
		case errors.Is(err, pledgeway.ErrNotAllowed) || errors.Is(err, pledgeway.ErrUnauthorized):
		case err != nil:
			return nil, err
		case outcome != operationalrisk.SignalOutcome_SIGNAL_OUTCOME_UNSPECIFIED:
			accepted = append(accepted, o.Signal)
		}
	}
	return accepted, nil
}

// snapshot commits to a market's records and to what its custody holds.
func (k *Keeper) snapshot(ctx sdk.Context, m types.Market) ([]byte, error) {
	b, err := pledgeway.SigningBytes(pledgeway.MarketSnapshotDomain, &types.SnapshotBinding{
		ChainId: ctx.ChainID(), Height: ctx.BlockHeight(), Market: m,
		CollateralHeld: k.escrow.Held(ctx, m.Id, m.Terms.CollateralDenom), DebtHeld: k.escrow.Held(ctx, m.Id, m.Terms.DebtDenom),
	})
	if err != nil {
		return nil, err
	}
	return pledgeway.Hash(b), nil
}

// reconcile tells the scope that the records and custody agree. It fails while
// they do not, so that a recovery cannot start.
func (k *Keeper) reconcile(ctx sdk.Context, id string) ([]byte, error) {
	m, err := k.load(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := k.backed(ctx, m); err != nil {
		return nil, err
	}
	commitment, err := k.snapshot(ctx, m)
	if err != nil {
		return nil, err
	}
	emit(ctx, "MarketReconciled", id, attr("commitment", hex.EncodeToString(commitment)))
	return commitment, k.risk.Reconcile(ctx, scope(id), commitment, ctx.BlockHeight(), 0)
}
