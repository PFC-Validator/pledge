package keeper

import (
	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/exact"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

// party is one side of a trade while it is worked out.
type party struct {
	// p is the position after the trade, and before has its funding settled.
	p, before types.Position
	leg       types.Leg
	shortfall sdkmath.Int
	// order is nil for a position that is being liquidated.
	order *types.Order
}

func (k *Keeper) party(ctx sdk.Context, m types.Market, trader string, o *types.Order) (*party, error) {
	p, err := k.position(ctx, m, trader)
	if err != nil {
		return nil, err
	}
	p.SettleFunding(m)
	s := &party{p: p, before: p, order: o, leg: types.Leg{Trader: trader, Fee: sdkmath.ZeroInt()}}
	if o != nil {
		s.leg.OrderId = o.Id
	}
	return s, nil
}

// exchange moves lots from the seller to the buyer. Every unit one side gains
// the other side has paid or still owes. Losses are taken first, so that they
// can pay the other side's profit at once.
func exchange(m *types.Market, buy, sell *party, lots, price uint64) error {
	each := m.Terms.Value(1, price)
	buy.leg.Closed, buy.leg.Opened, buy.leg.Realized = buy.p.Trade(int64(lots), each)
	sell.leg.Closed, sell.leg.Opened, sell.leg.Realized = sell.p.Trade(-int64(lots), each)
	first, second := buy, sell
	if sell.leg.Realized.LT(buy.leg.Realized) {
		first, second = sell, buy
	}
	first.shortfall = m.Realize(&first.p, first.leg.Realized)
	second.shortfall = m.Realize(&second.p, second.leg.Realized)
	// The buyer's opened lots are new long ones, and its closed lots were short.
	m.LongLots = m.LongLots + buy.leg.Opened - sell.leg.Closed
	m.ShortLots = m.ShortLots + sell.leg.Opened - buy.leg.Closed
	m.WindowLots = max(m.WindowLots, m.LongLots)
	if m.LongLots != m.ShortLots {
		return errorsmod.Wrapf(sdkerrors.ErrLogic, "market %s would have %d long lots and %d short ones", m.Id, m.LongLots, m.ShortLots)
	}
	return nil
}

// settleOrder pays an order's side what the pool has for it, takes the fee, and
// checks that the position may be what it has become. q is nil without a usable
// price, and held then says why.
func settleOrder(m *types.Market, s *party, fee sdkmath.Int, q *prices, held error, liquidation bool) error {
	if s.shortfall.IsPositive() {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s would lose %s more than its margin", s.p.Trader, s.shortfall)
	}
	m.PayClaim(&s.p)
	if s.p.Margin.LT(fee) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s has a margin of %s and the fee is %s", s.p.Trader, s.p.Margin, fee)
	}
	m.Charge(&s.p, fee)
	s.leg.Fee = fee
	if s.leg.Opened == 0 {
		// A reduction needs no price when the lots that stay are backed as well
		// as before. With one it may also use margin that is not needed.
		if s.p.KeptShare(s.before) {
			return nil
		}
		if q == nil {
			return errorsmod.Wrapf(held, "%s can only close lots that lose no more than their share of the margin", s.p.Trader)
		}
		if r := s.p.Risk(m.Terms, q.index); r.Equity.LT(r.Required(m.Config.MaintenanceMarginBps)) {
			return errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s would have %s left for a position of %s", s.p.Trader, r.Equity, r.Value)
		}
		return nil
	}
	c := m.Config
	switch {
	case s.order.Terms.ReduceOnly:
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "order %s may only reduce a position", s.order.Id)
	case q == nil:
		return held
	case s.p.AbsLots() > c.MaxPositionLots:
		return errorsmod.Wrapf(pledgeway.ErrLimit, "%s would have %d lots, and %d are allowed", s.p.Trader, s.p.AbsLots(), c.MaxPositionLots)
	// Whoever takes over a failing position lowers the market's risk, so this
	// does not stand in the way of a liquidation.
	case m.Insurance.LT(c.MinInsurance) && !liquidation:
		return pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrHeld, "market %s has an insurance of %s and needs %s", m.Id, m.Insurance, c.MinInsurance), types.ReasonInsuranceLow)
	}
	if r := s.p.Risk(m.Terms, q.index); r.Funded.LT(r.Required(c.InitialMarginBps)) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s would have %s in funds for a position of %s", s.p.Trader, r.Funded, r.Value)
	}
	return nil
}

// checkSize refuses a position that is too small to be liquidated in time. One
// that is smaller already may still be reduced.
func checkSize(m types.Market, s *party) error {
	least := m.Config.MinPositionLots
	if s.p.Lots == 0 || s.p.AbsLots() >= least || s.leg.Opened == 0 && s.before.AbsLots() < least {
		return nil
	}
	return errorsmod.Wrapf(pledgeway.ErrLimit, "%s would have %d lots, and a position has at least %d", s.p.Trader, s.p.AbsLots(), least)
}

// closed tells whether the market refuses every trade that opens lots. A budget
// that is used up does not count: a group could use it up to leave positions
// below the minimum, and it has room again by itself.
func (k *Keeper) closed(ctx sdk.Context, m types.Market, q *prices, op string, value sdkmath.Int) bool {
	if q == nil || m.Insurance.LT(m.Config.MinInsurance) {
		return true
	}
	trial, _ := ctx.CacheContext()
	err := k.gate(trial, m, types.ActionOpen, op, true, value)
	return err != nil && !overBudget(pledgeway.Reasons(err))
}

// authorize asks the policy about a side that adds to a position.
func (k *Keeper) authorize(ctx sdk.Context, m types.Market, s *party, executor, receipt string, price uint64) error {
	if s.leg.Opened == 0 {
		return nil
	}
	_, err := k.policy.Authorize(ctx, policytypes.Action{
		Scope: m.Id, Action: types.ActionOpen, Principal: s.p.Trader, Signer: executor, Denom: m.Terms.QuoteDenom,
		Amount: m.Terms.Value(s.leg.Opened, price), Recipient: m.Custody, Operation: operation("open", m.Id, receipt, s.p.Trader),
	})
	return err
}

func checkTrade(m types.Market, lots, price uint64) (sdkmath.Int, error) {
	if lots == 0 || lots > types.MaxLots || price == 0 || price > types.MaxPrice {
		return sdkmath.Int{}, errorsmod.Wrap(pledgeway.ErrLimit, "lots and price must be 1 to 2^48")
	}
	value := m.Terms.Value(lots, price)
	return value, room("the trade's value", value)
}

// settleFills settles matches one after the other, all of them or none.
func (k *Keeper) settleFills(ctx sdk.Context, msg *types.MsgSettleFills) (*types.MsgSettleFillsResponse, error) {
	if _, err := pledgeway.Address("executor", msg.Executor); err != nil {
		return nil, err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	if len(msg.Matches) == 0 || len(msg.Matches) > int(params.MaxFills) {
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "a message has 1 to %d matches", params.MaxFills)
	}
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return nil, err
	}
	res := &types.MsgSettleFillsResponse{}
	for _, x := range msg.Matches {
		f, found, err := market.Lookup(ctx, k.Fills, collections.Join(m.Id, x.FillId))
		if err != nil {
			return nil, err
		}
		if found {
			if f.Lots != x.Lots || f.Price != x.Price || f.Buy.OrderId != x.BuyOrder || f.Sell.OrderId != x.SellOrder {
				return nil, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrConflict, "fill %s was another trade", x.FillId))
			}
			res.Existing++
		} else if f, err = k.settleMatch(ctx, &m, msg.Executor, x); err != nil {
			return nil, errorsmod.Wrapf(err, "fill %.80q", x.FillId)
		}
		res.Fills = append(res.Fills, f)
	}
	return res, nil
}

func (k *Keeper) settleMatch(ctx sdk.Context, m *types.Market, executor string, x types.Match) (types.Fill, error) {
	fail := func(err error) (types.Fill, error) { return types.Fill{}, err }
	if err := active(*m); err != nil {
		return fail(err)
	}
	if err := pledgeway.ValidateID(x.FillId, types.MaxFillID); err != nil {
		return fail(err)
	}
	value, err := checkTrade(*m, x.Lots, x.Price)
	if err != nil {
		return fail(err)
	}
	var q *prices
	p, held := k.price(ctx, *m)
	if held == nil {
		q = &p
	}
	if q != nil && !types.Near(x.Price, q.index, m.Config.FillBandBps) {
		return fail(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the price %d is too far from the index %d", x.Price, q.index))
	}
	receipt := "f." + x.FillId
	bid, buyFee, err := k.take(ctx, *m, executor, receipt, x.BuyOrder, types.Side_SIDE_BUY, x.Lots, x.Price)
	if err != nil {
		return fail(err)
	}
	ask, sellFee, err := k.take(ctx, *m, executor, receipt, x.SellOrder, types.Side_SIDE_SELL, x.Lots, x.Price)
	if err != nil {
		return fail(err)
	}
	if bid.Trader == ask.Trader {
		return fail(errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a trader cannot trade with itself"))
	}
	buy, err := k.party(ctx, *m, bid.Trader, &bid)
	if err != nil {
		return fail(err)
	}
	sell, err := k.party(ctx, *m, ask.Trader, &ask)
	if err != nil {
		return fail(err)
	}
	open := m.LongLots
	if err := exchange(m, buy, sell, x.Lots, x.Price); err != nil {
		return fail(err)
	}
	if m.LongLots > open && m.LongLots > m.Config.MaxOpenLots {
		return fail(errorsmod.Wrapf(pledgeway.ErrLimit, "market %s would have %d open lots, and %d are allowed", m.Id, m.LongLots, m.Config.MaxOpenLots))
	}
	if err := settleOrder(m, buy, buyFee, q, held, false); err != nil {
		return fail(err)
	}
	if err := settleOrder(m, sell, sellFee, q, held, false); err != nil {
		return fail(err)
	}
	action, opens := types.ActionReduce, buy.leg.Opened+sell.leg.Opened > 0
	if opens {
		action = types.ActionOpen
	}
	for _, s := range []*party{buy, sell} {
		// While nobody can open, there may be no other trade that lets the two out.
		if err := checkSize(*m, s); err != nil && (opens || !k.closed(ctx, *m, q, operation(m.Id, receipt), value)) {
			return fail(err)
		}
	}
	if err := k.gate(ctx, *m, action, operation(m.Id, receipt), opens, value); err != nil {
		return fail(err)
	}
	m.LastPrice = x.Price
	for _, s := range []*party{buy, sell} {
		if err := k.authorize(ctx, *m, s, executor, receipt, x.Price); err != nil {
			return fail(err)
		}
	}
	if err := k.save(ctx, *m, buy.p, sell.p); err != nil {
		return fail(err)
	}
	// A trade that leaves no more lots open than before lets somebody out.
	reduces := m.LongLots <= open
	for _, s := range []*party{buy, sell} {
		if err := k.payFee(ctx, m, s, receipt, value, reduces); err != nil {
			return fail(err)
		}
	}
	f := types.Fill{
		Market: m.Id, Id: x.FillId, Lots: x.Lots, Price: x.Price, ConfigVersion: m.Config.Version, Buy: buy.leg, Sell: sell.leg,
		Executor: executor, Height: ctx.BlockHeight(),
	}
	if q != nil {
		f.Index, f.Mark = q.index, q.mark
		m.AddTrade(x.Lots, x.Price, q.index, sdkmath.MinInt(buy.leg.Fee, sell.leg.Fee), bid.Terms.Fee.Bps, ctx.BlockTime().Unix())
	}
	if err := k.Fills.Set(ctx, collections.Join(m.Id, f.Id), f); err != nil {
		return fail(err)
	}
	if err := k.save(ctx, *m); err != nil {
		return fail(err)
	}
	emit(ctx, "TradeSettled", m.Id, attr("operation_id", f.Id), attr("buy_order", bid.Id), attr("sell_order", ask.Id), attr("buyer", bid.Trader), attr("seller", ask.Trader),
		attr("lots", number(f.Lots)), attr("price", number(f.Price)), attr("mark", number(f.Mark)), attr("buy_fee", f.Buy.Fee.String()), attr("sell_fee", f.Sell.Fee.String()))
	return f, k.backed(ctx, *m)
}

// liquidate closes lots of a position that has too little margin, against a
// signed order whose trader can back them. The decision is made here from the
// current state. The position has to fail at the index and at the mark, and
// everything else is measured at the index, which no trade in the market moves.
// The liquidator only chooses the order, the lots and a price within the
// order's limit and the band around the index. No count can refuse a sale,
// since whoever gains from a delay would use it up.
func (k *Keeper) liquidate(ctx sdk.Context, msg *types.MsgLiquidate) (types.Liquidation, error) {
	fail := func(err error) (types.Liquidation, error) { return types.Liquidation{}, err }
	if _, err := pledgeway.Address("liquidator", msg.Liquidator); err != nil {
		return fail(err)
	}
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	if err := active(m); err != nil {
		return fail(err)
	}
	q, err := k.price(ctx, m)
	if err != nil {
		return fail(err)
	}
	failing, err := k.party(ctx, m, msg.Trader, nil)
	if err != nil {
		return fail(err)
	}
	c, risk := m.Config, failing.before.Risk(m.Terms, q.index)
	missing, backed := failing.before.Lacking(m, q.index)
	if failing.before.Lots == 0 || !missing.IsPositive() {
		return fail(errorsmod.Wrapf(pledgeway.ErrState, "the position has %s for a value of %s and cannot be liquidated", risk.Equity, risk.Value))
	}
	held := failing.before.AbsLots()
	most, urgent := held, risk.Equity.LTE(risk.Required(c.FullMarginBps))
	if !urgent {
		part := exact.MulDivUp(sdkmath.NewIntFromUint64(held), sdkmath.NewInt(int64(c.CloseFactorBps)), sdkmath.NewInt(types.BasisPoints)).Uint64()
		if held-part >= c.MinPositionLots {
			most = part
		}
	}
	lots := msg.Lots
	if msg.MinLots > 0 {
		o, err := k.Orders.Get(ctx, msg.OrderId)
		if err != nil {
			return fail(market.NotFound(err, "order", msg.OrderId))
		}
		if lots = min(lots, most, o.Lots-o.Filled); lots < held {
			lots = min(lots, held-min(held, c.MinPositionLots))
		}
	}
	if lots > most || lots < msg.MinLots {
		return fail(errorsmod.Wrapf(pledgeway.ErrLimit, "%d lots of the position can be liquidated now", most))
	}
	if left := held - lots; left > 0 && left < c.MinPositionLots {
		return fail(errorsmod.Wrapf(pledgeway.ErrLimit, "%d lots would be left, and a position has at least %d", left, c.MinPositionLots))
	}
	value, err := checkTrade(m, lots, msg.Price)
	if err != nil {
		return fail(err)
	}
	// What the sale may cost the position grows with what the position lacks. A
	// fixed cost would pay whoever pushes a position just below its margin.
	long, worth := failing.before.Lots > 0, m.Terms.Value(lots, q.index)
	cost := exact.MulDiv(worth, missing, backed)
	penalty := sdkmath.MinInt(cost, types.Share(worth, c.LiquidationFeeBps))
	below := worth.Sub(value)
	if !long {
		below = below.Neg()
	}
	if most := sdkmath.MinInt(cost.Sub(penalty), types.Share(worth, c.LiquidationBandBps)); below.GT(most) {
		return fail(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "at %d the position gives away %s of what the lots are worth at the index %d, and %s is allowed", msg.Price, below, q.index, most))
	}

	side, receipt := types.Side_SIDE_BUY, "l."+number(m.LastLiquidation+1)
	if !long {
		side = types.Side_SIDE_SELL
	}
	order, fee, err := k.take(ctx, m, msg.Liquidator, receipt, msg.OrderId, side, lots, msg.Price)
	if err != nil {
		return fail(err)
	}
	if order.Trader == msg.Trader {
		return fail(errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a trader cannot take over its own position"))
	}
	taker, err := k.party(ctx, m, order.Trader, &order)
	if err != nil {
		return fail(err)
	}
	buy, sell := taker, failing
	if !long {
		buy, sell = failing, taker
	}
	if err := exchange(&m, buy, sell, lots, msg.Price); err != nil {
		return fail(err)
	}
	// While the position is worth something, a price that costs the insurance
	// would be a gift to the taker.
	if failing.shortfall.IsPositive() && !risk.Equity.IsNegative() {
		return fail(errorsmod.Wrapf(pledgeway.ErrInsufficient, "at %d the position would lose %s more than its margin", msg.Price, failing.shortfall))
	}
	l := types.Liquidation{
		Trader: msg.Trader, Liquidator: msg.Liquidator, OrderId: order.Id, Counterparty: order.Trader, Lots: lots, Price: msg.Price, Index: q.index, Mark: q.mark,
		Equity: risk.Equity, Realized: failing.leg.Realized, Shortfall: failing.shortfall,
	}
	// What the insurance pays is in the pool before anyone is paid from it. A
	// deficit ends the market first, and then nobody is.
	absorb(ctx, &m, &l)
	if l.Deficit.IsPositive() {
		end(ctx, &m, types.ReasonDeficit)
	}
	m.PayClaim(&failing.p)
	due := sdkmath.MinInt(penalty, failing.p.Margin)
	// The insurance would have to pay back what such a position pays.
	if risk.Equity.IsNegative() {
		due = sdkmath.ZeroInt()
	}
	m.Charge(&failing.p, due)
	l.LiquidatorFee = types.Share(due, c.LiquidatorShareBps)
	l.InsuranceFee = due.Sub(l.LiquidatorFee)
	m.Insurance = m.Insurance.Add(l.InsuranceFee)
	if failing.p.Lots != 0 && !risk.Equity.IsNegative() && !failing.p.Risk(m.Terms, q.index).Improved(risk) {
		return fail(errorsmod.Wrap(pledgeway.ErrInsufficient, "the liquidation would leave the position worse than it is"))
	}
	if err := settleOrder(&m, taker, fee, &q, nil, true); err != nil {
		return fail(err)
	}
	// All that may be sold can be less than a position's minimum. Somebody
	// without a position can take it over even so.
	if lots < most || taker.leg.Opened < lots {
		if err := checkSize(m, taker); err != nil {
			return fail(err)
		}
	}
	// Once a position is about to cost the insurance, no budget makes it wait.
	if err := market.Atomic(ctx, func(ctx sdk.Context) error {
		return k.gate(ctx, m, types.ActionLiquidate, operation(m.Id, receipt), true, value)
	}); err != nil && !(urgent && overBudget(pledgeway.Reasons(err))) {
		return fail(err)
	}
	if err := k.authorize(ctx, m, taker, msg.Liquidator, receipt, msg.Price); err != nil {
		return fail(err)
	}
	m.LastPrice = msg.Price
	if err := k.Liquidations.Set(ctx, collections.Join(m.Id, l.Id), l); err != nil {
		return fail(err)
	}
	if err := k.save(ctx, m, failing.p, taker.p); err != nil {
		return fail(err)
	}
	emit(ctx, "PositionLiquidated", m.Id, attr("operation_id", msg.OperationId), attr("liquidation", number(l.Id)), attr("trader", l.Trader), attr("liquidator", l.Liquidator),
		attr("order", l.OrderId), attr("lots", number(l.Lots)), attr("price", number(l.Price)), attr("mark", number(l.Mark)), attr("shortfall", l.Shortfall.String()))
	if err := k.payFee(ctx, &m, taker, receipt, value, true); err != nil {
		return fail(err)
	}
	return l, k.pay(ctx, m, msg.Liquidator, l.LiquidatorFee)
}
