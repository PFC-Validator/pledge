package keeper

import (
	"bytes"
	"encoding/hex"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	operationalrisk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/exact"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

// load returns a market after doing what has become due: an approved config,
// the end of funding windows, or the final price. Everything that uses a market
// starts here, so the work of a block never decides what a user gets.
func (k *Keeper) load(ctx sdk.Context, id string) (types.Market, error) {
	m, err := k.GetMarket(ctx, id)
	if err != nil {
		return m, err
	}
	changed, err := k.applyConfig(ctx, &m)
	if err != nil {
		return m, err
	}
	switch m.Lifecycle {
	case types.Lifecycle_LIFECYCLE_ACTIVE:
		ended, err := k.endWindows(ctx, &m)
		if err != nil {
			return m, err
		}
		changed = changed || ended
	case types.Lifecycle_LIFECYCLE_SETTLEMENT_ONLY:
		// The final price is the first usable one that was observed after the
		// end. After the deadline only the settlement authority can set it.
		if ctx.BlockTime().Unix() >= m.PriceDeadline() {
			break
		}
		if p, err := k.price(ctx, m); err == nil {
			changed = true
			finalize(ctx, &m, types.FinalPrice{Price: p.index, ObservedUnixTime: p.observed})
		}
	}
	if changed {
		err = k.save(ctx, m)
	}
	return m, err
}

func (k *Keeper) applyConfig(ctx sdk.Context, m *types.Market) (bool, error) {
	next, found, err := market.Lookup(ctx, k.Pending, m.Id)
	if err != nil || !found || !next.Approved || ctx.BlockHeight() < next.EffectiveHeight {
		return false, err
	}
	if err := k.dropConfig(ctx, next); err != nil {
		return false, err
	}
	m.Config = next.Config
	emit(ctx, "ConfigApplied", m.Id, attr("version", number(m.Config.Version)))
	return true, k.Configs.Set(ctx, collections.Join(m.Id, m.Config.Version), types.ConfigRecord{Market: m.Id, Config: m.Config})
}

func (k *Keeper) dropConfig(ctx sdk.Context, next types.PendingConfig) error {
	if next.Approved {
		if err := k.ConfigDue.Remove(ctx, collections.Join(next.EffectiveHeight, next.Market)); err != nil {
			return err
		}
	}
	return k.Pending.Remove(ctx, next.Market)
}

// endWindows ends the funding windows whose time has come. Only the last one
// can still be paid, because the grace time is shorter than a window. So a long
// outage costs one record and not one for each window.
func (k *Keeper) endWindows(ctx sdk.Context, m *types.Market) (changed bool, err error) {
	now, period := ctx.BlockTime().Unix(), m.Config.FundingPeriodSeconds
	ended := (now - m.EpochUnixTime) / period
	if ended <= 0 {
		return false, nil
	}
	if ended > 1 {
		if err := k.skip(ctx, m, uint64(ended-1), types.ReasonWindowMissed); err != nil {
			return false, err
		}
		changed = true
	}
	p, err := k.price(ctx, *m)
	switch {
	case now-m.EpochUnixTime-period > m.Config.FundingGraceSeconds:
		reason := types.ReasonWindowMissed
		if codes := pledgeway.Reasons(err); len(codes) > 0 {
			reason = codes[0]
		}
		return true, k.skip(ctx, m, 1, reason)
	case err != nil:
		// The window can still be paid when a price arrives in time.
		return changed, nil
	}
	e := types.FundingEpoch{Market: m.Id, First: m.Epoch + 1, Index: p.index}
	payment, counted := m.EndWindow(p.index)
	if e.Payment = payment; !counted {
		e.Reason = types.ReasonVolumeLow
	}
	return true, k.recordWindow(ctx, *m, e)
}

func (k *Keeper) skip(ctx sdk.Context, m *types.Market, n uint64, reason string) error {
	e := types.FundingEpoch{Market: m.Id, First: m.Epoch + 1, Reason: reason, Payment: sdkmath.ZeroInt()}
	m.SkipWindows(n)
	return k.recordWindow(ctx, *m, e)
}

func (k *Keeper) recordWindow(ctx sdk.Context, m types.Market, e types.FundingEpoch) error {
	e.Last, e.EndUnixTime, e.Premium, e.FundingIndex = m.Epoch, m.EpochUnixTime, m.Basis, m.FundingIndex
	e.ConfigVersion, e.Height = m.Config.Version, ctx.BlockHeight()
	event := "FundingAccrued"
	if e.Reason != "" {
		event = "FundingSkipped"
	}
	emit(ctx, event, m.Id, attr("first", number(e.First)), attr("last", number(e.Last)), attr("reason", e.Reason),
		attr("payment", e.Payment.String()), attr("funding_index", e.FundingIndex.String()))
	return k.Epochs.Set(ctx, collections.Join(m.Id, e.Last), e)
}

// end makes a market settlement-only.
func end(ctx sdk.Context, m *types.Market, reason string) {
	m.Lifecycle, m.Reason, m.EndedUnixTime = types.Lifecycle_LIFECYCLE_SETTLEMENT_ONLY, reason, ctx.BlockTime().Unix()
	emit(ctx, "MarketEnded", m.Id, attr("reason", reason), attr("deficit", m.Deficit.String()))
}

// finalize pins the final price. The positions are closed at it afterwards.
func finalize(ctx sdk.Context, m *types.Market, p types.FinalPrice) {
	m.FinalPrice, m.Lifecycle = &p, types.Lifecycle_LIFECYCLE_FINALIZING
	emit(ctx, "FinalPriceSet", m.Id, attr("price", number(p.Price)), attr("by_authority", strconv.FormatBool(p.ByAuthority)))
	settleIfClosed(ctx, m)
}

// settleIfClosed fixes the part that claims are paid once no position is open.
func settleIfClosed(ctx sdk.Context, m *types.Market) {
	if m.LongLots > 0 || m.ShortLots > 0 {
		return
	}
	m.Settle()
	emit(ctx, "MarketSettled", m.Id, attr("pool", m.SettledPool.String()), attr("claims", m.SettledClaims.String()), attr("deficit", m.Deficit.String()))
}

// closeFinal closes one position at the final price. The order in which the
// positions are closed changes nothing for anyone, because claims are paid only
// after the last one.
func (k *Keeper) closeFinal(ctx sdk.Context, m *types.Market, p *types.Position) error {
	price, lots := m.FinalPrice.Price, p.Lots
	p.SettleFunding(*m)
	equity := p.Risk(m.Terms, price).Equity
	closed, _, realized := p.Trade(-lots, m.Terms.Value(1, price))
	if lots > 0 {
		m.LongLots -= closed
	} else {
		m.ShortLots -= closed
	}
	shortfall := m.Realize(p, realized)
	emit(ctx, "PositionSettled", m.Id, attr("trader", p.Trader), attr("lots", strconv.FormatInt(lots, 10)), attr("realized", realized.String()),
		attr("shortfall", shortfall.String()))
	if shortfall.IsPositive() {
		l := types.Liquidation{
			Trader: p.Trader, Lots: closed, Price: price, Index: price, Mark: price, Equity: equity, Realized: realized,
			Shortfall: shortfall, InsuranceFee: sdkmath.ZeroInt(), LiquidatorFee: sdkmath.ZeroInt(),
		}
		absorb(ctx, m, &l)
		if err := k.Liquidations.Set(ctx, collections.Join(m.Id, l.Id), l); err != nil {
			return err
		}
	}
	settleIfClosed(ctx, m)
	return nil
}

// absorb numbers a liquidation and covers its shortfall.
func absorb(ctx sdk.Context, m *types.Market, l *types.Liquidation) {
	m.LastLiquidation++
	l.Market, l.Id, l.ConfigVersion, l.Height = m.Id, m.LastLiquidation, m.Config.Version, ctx.BlockHeight()
	l.InsuranceDraw, l.Deficit = m.Absorb(l.Shortfall)
	if l.Shortfall.IsPositive() {
		emit(ctx, "ShortfallRecorded", m.Id, attr("liquidation", number(l.Id)), attr("trader", l.Trader), attr("shortfall", l.Shortfall.String()),
			attr("insurance_draw", l.InsuranceDraw.String()), attr("deficit", l.Deficit.String()))
	}
}

// BeginBlocker does a bounded amount of what is due, the longest waiting
// first. What is left over is done in later blocks, or when someone uses the
// market. How many positions a crash puts under water changes nothing here.
func (k *Keeper) BeginBlocker(ctx sdk.Context) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	budget := int(params.MaxBlockMarkets)
	configs, err := market.Keys(ctx, k.ConfigDue, collections.NewPrefixUntilPairRange[int64, string](ctx.BlockHeight()), budget)
	if err != nil {
		return err
	}
	for _, d := range configs {
		if err := k.ConfigDue.Remove(ctx, d); err != nil {
			return err
		}
		if err := k.attempt(ctx, d.K2(), func(ctx sdk.Context) error {
			_, err := k.load(ctx, d.K2())
			return err
		}); err != nil {
			return err
		}
	}
	now := ctx.BlockTime().Unix()
	due, err := market.Keys(ctx, k.Due, collections.NewPrefixUntilPairRange[int64, string](now), budget-len(configs))
	if err != nil {
		return err
	}
	closes := int(params.MaxBlockCloses)
	for _, d := range due {
		if err := k.attempt(ctx, d.K2(), func(ctx sdk.Context) error {
			m, err := k.load(ctx, d.K2())
			if err != nil {
				return err
			}
			if m.Lifecycle == types.Lifecycle_LIFECYCLE_FINALIZING {
				if closes == 0 {
					return nil
				}
				done, err := k.closePositions(ctx, &m, closes)
				if err != nil {
					return err
				}
				closes -= done
			}
			return k.schedule(ctx, m)
		}); err != nil {
			return err
		}
	}
	return nil
}

// attempt does one market's work, or none of it. A block must not fail because
// of a market, and the market must not keep the others waiting.
func (k *Keeper) attempt(ctx sdk.Context, id string, do func(sdk.Context) error) error {
	err := atomic(ctx, do)
	if err == nil {
		return nil
	}
	ctx.Logger().Error("cannot do what is due", "market", id, "err", err)
	emit(ctx, "MarketDueFailed", id)
	at, found, err := market.Lookup(ctx, k.DueTimes, id)
	if err != nil || !found {
		return err
	}
	if err := k.Due.Remove(ctx, collections.Join(at, id)); err != nil {
		return err
	}
	at = ctx.BlockTime().Unix() + 1
	if err := k.DueTimes.Set(ctx, id, at); err != nil {
		return err
	}
	return k.Due.Set(ctx, collections.Join(at, id))
}

func (k *Keeper) closePositions(ctx sdk.Context, m *types.Market, most int) (int, error) {
	open, err := market.Keys(ctx, k.Open, collections.NewPrefixedPairRange[string, string](m.Id), most)
	if err != nil {
		return 0, err
	}
	closed := make([]types.Position, 0, len(open))
	for _, key := range open {
		p, err := k.Positions.Get(ctx, key)
		if err != nil {
			return 0, err
		}
		if err := k.closeFinal(ctx, m, &p); err != nil {
			return 0, err
		}
		closed = append(closed, p)
	}
	return len(closed), k.save(ctx, *m, closed...)
}

func (k *Keeper) createMarket(ctx sdk.Context, msg *types.MsgCreateMarket) (*types.MsgCreateMarketResponse, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	namespace, _, err := pledgeway.ParseRef(msg.Id, params.MaxIdLength)
	if err != nil {
		return nil, err
	}
	if err := sdk.ValidateDenom(types.Contract(msg.Id)); err != nil {
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "the ID is too long: %v", err)
	}
	owner, err := k.policy.NamespaceOwner(ctx, namespace)
	if err != nil {
		return nil, err
	}
	if owner.String() != msg.Owner {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own namespace %s", msg.Owner, namespace)
	}
	if err := msg.Terms.Validate(params, msg.Owner); err != nil {
		return nil, err
	}
	c := msg.Config
	c.Version = 1
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if !k.bank.HasSupply(ctx, msg.Terms.QuoteDenom) {
		return nil, errorsmod.Wrapf(pledgeway.ErrNotFound, "nothing of %s exists", msg.Terms.QuoteDenom)
	}
	if has, err := k.Markets.Has(ctx, msg.Id); err != nil {
		return nil, err
	} else if has {
		return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "market %s", msg.Id)
	}
	if err := k.policy.ClaimScope(ctx, msg.Id, owner); err != nil {
		return nil, err
	}
	zero := sdkmath.ZeroInt()
	m := types.Market{
		Id: msg.Id, Owner: msg.Owner, Terms: msg.Terms, Config: c, Custody: k.escrow.Address(msg.Id).String(), Lifecycle: types.Lifecycle_LIFECYCLE_INACTIVE,
		Margin: zero, Claims: zero, Pool: zero, Insurance: zero, Deficit: zero, Haircut: zero, Dust: zero, InsuranceDrawn: zero,
		FundingIndex: zero, FundingCarry: zero, Basis: zero, WindowPremium: zero, WindowDistance: zero, WindowValue: zero,
		SettledPool: zero, SettledClaims: zero, LastConfig: 1, CreatedHeight: ctx.BlockHeight(),
	}
	commitment, err := types.Commitment(ctx.ChainID(), m.Id, m.Terms, c)
	if err != nil {
		return nil, err
	}
	if err := k.Configs.Set(ctx, collections.Join(m.Id, c.Version), types.ConfigRecord{Market: m.Id, Config: c}); err != nil {
		return nil, err
	}
	emit(ctx, "MarketCreated", m.Id, attr("owner", m.Owner), attr("custody", m.Custody), attr("commitment", hex.EncodeToString(commitment)))
	return &types.MsgCreateMarketResponse{Custody: m.Custody, Commitment: commitment}, k.save(ctx, m)
}

// checkLiquidations refuses a config under which keepers would not liquidate
// the smallest positions, or could not liquidate all of them. Whoever holds
// both sides gains from either, and the insurance pays.
func (k *Keeper) checkLiquidations(ctx sdk.Context, m types.Market, c types.Config) error {
	q, err := k.price(ctx, m)
	if err != nil {
		return err
	}
	if !c.LiquidationCost.IsPositive() {
		return errorsmod.Wrap(pledgeway.ErrNotAllowed, "liquidation_cost must say what the gas of a liquidation costs")
	}
	least, ok := c.SafePositionLots(m.Terms, q.index)
	if !ok {
		return errorsmod.Wrap(pledgeway.ErrNotAllowed, "the liquidator gets no fee, so no position is worth a liquidation")
	}
	if sdkmath.NewIntFromUint64(c.MinPositionLots).LT(least) {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "min_position_lots is %d and must be at least %s: at the index %d a smaller sale does not pay for a gas of %s", c.MinPositionLots, least, q.index, c.LiquidationCost)
	}
	// Long and short positions can fail at the same index.
	all := sdkmath.MinInt(m.Terms.Value(c.MaxOpenLots, q.index).MulRaw(2), exact.MaxAmount())
	d, err := k.risk.Check(ctx, operationalrisk.Request{
		Scope: scope(m.Id), Action: types.ActionLiquidate, Operation: operation("check", m.Id), Amounts: []operationalrisk.Amount{{Measure: m.Terms.QuoteDenom, Amount: all}},
	})
	if err != nil {
		return err
	}
	for _, r := range d.Reasons {
		if budgetReason(r.Code) {
			return pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the budget %s for %s must have room for %s%s, also in one operation: twice what max_open_lots is worth", r.Subject, types.ActionLiquidate, all, m.Terms.QuoteDenom), r.Code)
		}
	}
	return nil
}

// activateMarket needs governance, a usable price and the declared insurance.
func (k *Keeper) activateMarket(ctx sdk.Context, msg *types.MsgActivateMarket) error {
	if msg.Authority != k.authority {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s can activate a market", k.authority)
	}
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return err
	}
	if m.Lifecycle != types.Lifecycle_LIFECYCLE_INACTIVE {
		return errorsmod.Wrapf(pledgeway.ErrState, "market %s is in %s", m.Id, m.Lifecycle)
	}
	commitment, err := types.Commitment(ctx.ChainID(), m.Id, m.Terms, m.Config)
	if err != nil {
		return err
	}
	if !bytes.Equal(commitment, msg.Commitment) {
		return errorsmod.Wrap(pledgeway.ErrConflict, "the approval names other rules")
	}
	if err := k.checkLiquidations(ctx, m, m.Config); err != nil {
		return err
	}
	if m.Insurance.LT(m.Config.MinInsurance) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "market %s has an insurance of %s and needs %s", m.Id, m.Insurance, m.Config.MinInsurance)
	}
	m.Lifecycle, m.EpochUnixTime = types.Lifecycle_LIFECYCLE_ACTIVE, ctx.BlockTime().Unix()
	emit(ctx, "MarketActivated", m.Id, attr("version", number(m.Config.Version)), attr("commitment", hex.EncodeToString(commitment)))
	return k.save(ctx, m)
}

func (k *Keeper) proposeConfig(ctx sdk.Context, msg *types.MsgProposeConfig) (types.PendingConfig, error) {
	fail := func(err error) (types.PendingConfig, error) { return types.PendingConfig{}, err }
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	if msg.Owner != m.Owner {
		return fail(errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own market %s", msg.Owner, m.Id))
	}
	if m.Lifecycle > types.Lifecycle_LIFECYCLE_ACTIVE {
		return fail(active(m))
	}
	if has, err := k.Pending.Has(ctx, m.Id); err != nil {
		return fail(err)
	} else if has {
		return fail(errorsmod.Wrapf(pledgeway.ErrState, "market %s has a pending config, which has to be cancelled first", m.Id))
	}
	m.LastConfig++
	next := types.PendingConfig{Market: m.Id, Config: msg.Config}
	next.Config.Version = m.LastConfig
	if err := next.Config.Validate(); err != nil {
		return fail(err)
	}
	if next.Commitment, err = types.Commitment(ctx.ChainID(), m.Id, m.Terms, next.Config); err != nil {
		return fail(err)
	}
	if err := k.Pending.Set(ctx, m.Id, next); err != nil {
		return fail(err)
	}
	emit(ctx, "ConfigProposed", m.Id, attr("version", number(m.LastConfig)), attr("commitment", hex.EncodeToString(next.Commitment)))
	return next, k.save(ctx, m)
}

func (k *Keeper) approveConfig(ctx sdk.Context, msg *types.MsgApproveConfig) error {
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return err
	}
	if msg.RiskAuthority != m.Terms.RiskAuthority {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q is not the risk authority of market %s", msg.RiskAuthority, m.Id)
	}
	next, err := k.Pending.Get(ctx, m.Id)
	if err != nil {
		return market.NotFound(err, "pending config of market", m.Id)
	}
	if next.Approved {
		return errorsmod.Wrap(pledgeway.ErrState, "the config is already approved")
	}
	if !bytes.Equal(next.Commitment, msg.Commitment) {
		return errorsmod.Wrap(pledgeway.ErrConflict, "the approval names another config")
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	earliest := ctx.BlockHeight() + int64(m.Terms.NoticeBlocks)
	if msg.EffectiveHeight < earliest || msg.EffectiveHeight > earliest+int64(params.MaxNoticeBlocks) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "effective_height must be %d to %d", earliest, earliest+int64(params.MaxNoticeBlocks))
	}
	if m.Lifecycle <= types.Lifecycle_LIFECYCLE_ACTIVE {
		if err := k.checkLiquidations(ctx, m, next.Config); err != nil {
			return err
		}
	}
	next.Approved, next.EffectiveHeight = true, msg.EffectiveHeight
	emit(ctx, "ConfigApproved", m.Id, attr("version", number(next.Config.Version)), attr("effective_height", strconv.FormatInt(next.EffectiveHeight, 10)))
	if err := k.ConfigDue.Set(ctx, collections.Join(next.EffectiveHeight, m.Id)); err != nil {
		return err
	}
	return k.Pending.Set(ctx, m.Id, next)
}

func (k *Keeper) cancelConfig(ctx sdk.Context, msg *types.MsgCancelConfig) error {
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return err
	}
	if msg.Signer != m.Owner && msg.Signer != m.Terms.RiskAuthority {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q cannot cancel a config of market %s", msg.Signer, m.Id)
	}
	next, err := k.Pending.Get(ctx, m.Id)
	if err != nil {
		return market.NotFound(err, "pending config of market", m.Id)
	}
	emit(ctx, "ConfigCancelled", m.Id, attr("version", number(next.Config.Version)))
	return k.dropConfig(ctx, next)
}

func (k *Keeper) endMarket(ctx sdk.Context, msg *types.MsgEndMarket) error {
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return err
	}
	if msg.Authority != m.Terms.SettlementAuthority && msg.Authority != k.authority {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q cannot end market %s", msg.Authority, m.Id)
	}
	if err := active(m); err != nil {
		return err
	}
	end(ctx, &m, types.ReasonAuthority)
	return k.save(ctx, m)
}

func (k *Keeper) setFinalPrice(ctx sdk.Context, msg *types.MsgSetFinalPrice) error {
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return err
	}
	if msg.SettlementAuthority != m.Terms.SettlementAuthority {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q is not the settlement authority of market %s", msg.SettlementAuthority, m.Id)
	}
	if m.Lifecycle != types.Lifecycle_LIFECYCLE_SETTLEMENT_ONLY || ctx.BlockTime().Unix() < m.PriceDeadline() {
		return errorsmod.Wrapf(pledgeway.ErrState, "market %s is in %s and does not need a price from its authority", m.Id, m.Lifecycle)
	}
	if msg.Price == 0 || msg.Price > types.MaxPrice {
		return errorsmod.Wrap(pledgeway.ErrLimit, "price must be 1 to 2^48")
	}
	finalize(ctx, &m, types.FinalPrice{Price: msg.Price, ObservedUnixTime: ctx.BlockTime().Unix(), ByAuthority: true})
	return k.save(ctx, m)
}

func (k *Keeper) fundInsurance(ctx sdk.Context, msg *types.MsgFundInsurance) (sdkmath.Int, error) {
	fail := func(err error) (sdkmath.Int, error) { return sdkmath.Int{}, err }
	if err := positive("amount", msg.Amount); err != nil {
		return fail(err)
	}
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	if m.Lifecycle == types.Lifecycle_LIFECYCLE_SETTLED {
		return fail(active(m))
	}
	m.Insurance = m.Insurance.Add(msg.Amount)
	if err := room("the insurance", m.Insurance); err != nil {
		return fail(err)
	}
	if err := k.save(ctx, m); err != nil {
		return fail(err)
	}
	emit(ctx, "InsuranceFunded", m.Id, attr("operation_id", msg.OperationId), attr("amount", msg.Amount.String()))
	return m.Insurance, k.receive(ctx, m, msg.Payer, msg.Amount)
}

func (k *Keeper) withdrawInsurance(ctx sdk.Context, msg *types.MsgWithdrawInsurance) (sdkmath.Int, error) {
	fail := func(err error) (sdkmath.Int, error) { return sdkmath.Int{}, err }
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	if msg.Owner != m.Owner {
		return fail(errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own market %s", msg.Owner, m.Id))
	}
	if m.Lifecycle != types.Lifecycle_LIFECYCLE_INACTIVE && m.Lifecycle != types.Lifecycle_LIFECYCLE_SETTLED || !m.Insurance.IsPositive() {
		return fail(errorsmod.Wrapf(pledgeway.ErrState, "the insurance of market %s is not free", m.Id))
	}
	amount := sdkmath.MinInt(m.Insurance, exact.MaxAmount())
	m.Insurance = m.Insurance.Sub(amount)
	return amount, k.payOut(ctx, m, types.ActionExit, false, msg.Owner, msg.OperationId, amount)
}
