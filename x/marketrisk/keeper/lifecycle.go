package keeper

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/big"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/marketrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

func number(n uint64) string { return strconv.FormatUint(n, 10) }

// load returns a market after applying what has become due: an approved
// config, an event, or the final price of a delisting. Everything that uses a
// market starts here, so no block has to visit every market.
func (k *Keeper) load(ctx sdk.Context, id string) (types.Market, error) {
	m, err := k.GetMarket(ctx, id)
	if err != nil {
		return m, err
	}
	next, found, err := market.Lookup(ctx, k.Pending, id)
	if err != nil {
		return m, err
	}
	changed := false
	if found && next.Approved && ctx.BlockHeight() >= next.EffectiveHeight {
		m.Config, changed = next.Config, true
		if err := k.Configs.Set(ctx, collections.Join(id, next.Config.Version), types.ConfigRecord{Market: id, Config: next.Config}); err != nil {
			return m, err
		}
		if err := k.Pending.Remove(ctx, id); err != nil {
			return m, err
		}
		emit(ctx, "ConfigApplied", id, attr("version", number(m.Config.Version)))
	}
	n, found, err := market.Lookup(ctx, k.OpenEvents, id)
	if err != nil {
		return m, err
	}
	if found {
		e, err := k.Events.Get(ctx, collections.Join(id, n))
		if err != nil {
			return m, err
		}
		if ctx.BlockTime().Unix() >= e.EffectiveUnixTime {
			changed = true
			if err := k.apply(ctx, &m, e); err != nil {
				return m, err
			}
		}
	}
	// The final price is the first usable one. After the deadline only the
	// settlement authority can set it.
	if m.Lifecycle == types.Lifecycle_LIFECYCLE_SETTLEMENT_ONLY && ctx.BlockTime().Unix() < priceDeadline(m) {
		p, err := k.price(ctx, m)
		if err == nil {
			changed = true
			finish(ctx, &m, p)
		} else if !errors.Is(err, pledgeway.ErrHeld) {
			return m, err
		}
	}
	if changed {
		err = k.Markets.Set(ctx, id, m)
	}
	return m, err
}

func priceDeadline(m types.Market) int64 { return m.PriceAfterUnixTime + m.Terms.FinalPriceSeconds }

// apply consumes an event whose time has come. One that nobody approved in
// time is dropped.
func (k *Keeper) apply(ctx sdk.Context, m *types.Market, e types.MarketEvent) error {
	if e.State != types.EventState_EVENT_STATE_APPROVED {
		return k.closeEvent(ctx, e, types.EventState_EVENT_STATE_CANCELLED)
	}
	e.PriorNum, e.PriorDen, e.AppliedHeight = m.UnitNum, m.UnitDen, ctx.BlockHeight()
	m.PriceAfterUnixTime = e.EffectiveUnixTime
	if e.Kind == types.EventKind_EVENT_KIND_ADJUST {
		num, den, err := adjusted(*m, e)
		if err != nil {
			return err
		}
		m.UnitNum, m.UnitDen = num, den
	} else {
		m.Lifecycle = types.Lifecycle_LIFECYCLE_SETTLEMENT_ONLY
		if err := k.Due.Set(ctx, collections.Join(ctx.BlockTime().Unix()+1, m.Id)); err != nil {
			return err
		}
	}
	return k.closeEvent(ctx, e, types.EventState_EVENT_STATE_APPLIED)
}

func (k *Keeper) closeEvent(ctx sdk.Context, e types.MarketEvent, state types.EventState) error {
	e.State = state
	if err := k.OpenEvents.Remove(ctx, e.Market); err != nil {
		return err
	}
	if err := k.Due.Remove(ctx, collections.Join(e.EffectiveUnixTime, e.Market)); err != nil {
		return err
	}
	emit(ctx, "MarketEventClosed", e.Market, attr("event", number(e.Id)), attr("state", state.String()), attr("commitment", hex.EncodeToString(e.Commitment)))
	return k.Events.Set(ctx, collections.Join(e.Market, e.Id), e)
}

// adjusted returns a market's priced units after an event, in lowest terms.
func adjusted(m types.Market, e types.MarketEvent) (num, den sdkmath.Int, err error) {
	n := new(big.Int).Mul(m.UnitNum.BigInt(), new(big.Int).SetUint64(e.Num))
	d := new(big.Int).Mul(m.UnitDen.BigInt(), new(big.Int).SetUint64(e.Den))
	g := new(big.Int).GCD(nil, nil, n, d)
	num, den = sdkmath.NewIntFromBigInt(n.Quo(n, g)), sdkmath.NewIntFromBigInt(d.Quo(d, g))
	if num.GT(types.MaxUnits) || den.GT(types.MaxUnits) {
		return num, den, errorsmod.Wrap(pledgeway.ErrLimit, "the priced units would exceed 2^64")
	}
	return num, den, nil
}

// finish pins the final price.
func finish(ctx sdk.Context, m *types.Market, p types.Price) {
	m.FinalPrice, m.SettledUnixTime, m.Lifecycle = &p, ctx.BlockTime().Unix(), types.Lifecycle_LIFECYCLE_SETTLED
	emit(ctx, "MarketSettled", m.Id, attr("mantissa", p.Mantissa.String()), attr("scale", number(uint64(p.Scale))),
		attr("observed_unix_time", strconv.FormatInt(p.ObservedUnixTime, 10)))
}

// BeginBlocker looks at a bounded number of markets that have something due,
// the longest waiting first. Those left over are looked at when someone uses
// them or in a later block.
func (k *Keeper) BeginBlocker(ctx sdk.Context) error {
	if err := k.BlockWork.Set(ctx, 0); err != nil {
		return err
	}
	p, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	now := ctx.BlockTime().Unix()
	due, err := market.Keys(ctx, k.Due, collections.NewPrefixUntilPairRange[int64, string](now), int(p.MaxBlockMarkets))
	if err != nil {
		return err
	}
	for _, d := range due {
		if err := k.Due.Remove(ctx, d); err != nil {
			return err
		}
		if err := market.Atomic(ctx, func(ctx sdk.Context) error {
			m, err := k.load(ctx, d.K2())
			if err != nil || m.Lifecycle != types.Lifecycle_LIFECYCLE_SETTLEMENT_ONLY || now >= priceDeadline(m) {
				return err
			}
			return k.Due.Set(ctx, collections.Join(now+1, m.Id))
		}); err != nil {
			// A block must not fail. The next use of the market tries again.
			ctx.Logger().Error("cannot apply what is due", "market", d.K2(), "err", err)
			emit(ctx, "MarketDueFailed", d.K2())
		}
	}
	return nil
}

// checkQueue makes sure that a config's queue serves this market and cannot
// make a position worse.
func (k *Keeper) checkQueue(ctx sdk.Context, id string, terms types.Terms, c types.Config) error {
	q, err := k.queue.GetQueue(ctx, c.Queue)
	if err != nil {
		return err
	}
	t := q.Terms
	if t.Market != id || t.Handler != types.ModuleName || t.CollateralDenom != terms.CollateralDenom || t.SettlementDenom != terms.DebtDenom {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "queue %s does not serve market %s", q.Id, id)
	}
	worst := uint64(types.BasisPoints-c.MaxDiscountBps) * uint64(types.BasisPoints-t.LiquidatorFeeBps-t.ReserveFeeBps)
	if uint64(c.FullLtvBps)*types.BasisPoints > worst {
		return errorsmod.Wrap(pledgeway.ErrNotAllowed, "full_ltv_bps is above what a sale at max_discount_bps brings in after the queue's fees")
	}
	return nil
}

func (k *Keeper) createMarket(ctx sdk.Context, msg *types.MsgCreateMarket) (string, error) {
	p, err := k.Params.Get(ctx)
	if err != nil {
		return "", err
	}
	namespace, _, err := pledgeway.ParseRef(msg.Id, p.MaxIdLength)
	if err != nil {
		return "", err
	}
	owner, err := k.policy.NamespaceOwner(ctx, namespace)
	if err != nil {
		return "", err
	}
	if owner.String() != msg.Owner || msg.Terms.RiskAuthority != msg.RiskAuthority {
		return "", errorsmod.Wrapf(pledgeway.ErrUnauthorized, "the owner of namespace %s and the market's risk authority have to sign", namespace)
	}
	if err := msg.Terms.Validate(p, msg.Owner); err != nil {
		return "", err
	}
	c := msg.Config
	c.Version = 1
	if err := c.Validate(p); err != nil {
		return "", err
	}
	if err := k.checkQueue(ctx, msg.Id, msg.Terms, c); err != nil {
		return "", err
	}
	if has, err := k.Markets.Has(ctx, msg.Id); err != nil {
		return "", err
	} else if has {
		return "", errorsmod.Wrapf(pledgeway.ErrConflict, "market %s", msg.Id)
	}
	if err := k.policy.ClaimScope(ctx, msg.Id, owner); err != nil {
		return "", err
	}
	zero, one := sdkmath.ZeroInt(), sdkmath.OneInt()
	m := types.Market{
		Id: msg.Id, Owner: msg.Owner, Terms: msg.Terms, Config: c, Custody: k.escrow.Address(msg.Id).String(), Lifecycle: types.Lifecycle_LIFECYCLE_ACTIVE,
		Cash: zero, Debt: zero, Collateral: zero, Credits: zero, Reserve: zero, Supplied: zero, Deficit: zero, Inventory: zero, InventoryValue: zero,
		Impaired: zero, UnitNum: one, UnitDen: one, ReserveDrawn: zero, DeficitTotal: zero, LastConfig: 1, CreatedHeight: ctx.BlockHeight(),
	}
	if err := k.Configs.Set(ctx, collections.Join(m.Id, c.Version), types.ConfigRecord{Market: m.Id, Config: c}); err != nil {
		return "", err
	}
	emit(ctx, "MarketCreated", m.Id, attr("owner", m.Owner), attr("custody", m.Custody), attr("queue", c.Queue))
	return m.Custody, k.Markets.Set(ctx, m.Id, m)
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
	if has, err := k.Pending.Has(ctx, m.Id); err != nil {
		return fail(err)
	} else if has {
		return fail(errorsmod.Wrapf(pledgeway.ErrState, "market %s has a pending config, which has to be cancelled first", m.Id))
	}
	p, err := k.Params.Get(ctx)
	if err != nil {
		return fail(err)
	}
	m.LastConfig++
	next := types.PendingConfig{Market: m.Id, Config: msg.Config}
	next.Config.Version = m.LastConfig
	if err := next.Config.Validate(p); err != nil {
		return fail(err)
	}
	if err := k.checkQueue(ctx, m.Id, m.Terms, next.Config); err != nil {
		return fail(err)
	}
	if next.Commitment, err = next.Config.Digest(ctx.ChainID(), m.Id); err != nil {
		return fail(err)
	}
	if err := k.Pending.Set(ctx, m.Id, next); err != nil {
		return fail(err)
	}
	emit(ctx, "ConfigProposed", m.Id, attr("version", number(m.LastConfig)), attr("commitment", hex.EncodeToString(next.Commitment)))
	return next, k.Markets.Set(ctx, m.Id, m)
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
	p, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	earliest := ctx.BlockHeight() + int64(m.Terms.NoticeBlocks)
	if msg.EffectiveHeight < earliest || msg.EffectiveHeight > earliest+int64(p.MaxNoticeBlocks) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "effective_height must be %d to %d", earliest, earliest+int64(p.MaxNoticeBlocks))
	}
	next.Approved, next.EffectiveHeight = true, msg.EffectiveHeight
	emit(ctx, "ConfigApproved", m.Id, attr("version", number(next.Config.Version)), attr("effective_height", strconv.FormatInt(next.EffectiveHeight, 10)))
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
	return k.Pending.Remove(ctx, m.Id)
}

func (k *Keeper) proposeEvent(ctx sdk.Context, msg *types.MsgProposeEvent) (types.MarketEvent, error) {
	fail := func(err error) (types.MarketEvent, error) { return types.MarketEvent{}, err }
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return fail(err)
	}
	if msg.Owner != m.Owner {
		return fail(errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own market %s", msg.Owner, m.Id))
	}
	if err := active(m); err != nil {
		return fail(err)
	}
	if has, err := k.OpenEvents.Has(ctx, m.Id); err != nil {
		return fail(err)
	} else if has {
		return fail(errorsmod.Wrapf(pledgeway.ErrState, "market %s has an open event", m.Id))
	}
	p, err := k.Params.Get(ctx)
	if err != nil {
		return fail(err)
	}
	zero := sdkmath.ZeroInt()
	m.LastEvent++
	e := types.MarketEvent{
		Market: m.Id, Id: m.LastEvent, Kind: msg.Kind, Num: msg.Num, Den: msg.Den, EffectiveUnixTime: msg.EffectiveUnixTime,
		Reference: msg.Reference, State: types.EventState_EVENT_STATE_PROPOSED, PriorNum: zero, PriorDen: zero,
	}
	if err := e.Validate(p); err != nil {
		return fail(err)
	}
	if e.EffectiveUnixTime <= ctx.BlockTime().Unix() {
		return fail(errorsmod.Wrap(pledgeway.ErrExpired, "the event's time has passed"))
	}
	if e.Kind == types.EventKind_EVENT_KIND_ADJUST {
		if _, _, err := adjusted(m, e); err != nil {
			return fail(err)
		}
	}
	if e.Commitment, err = e.Digest(ctx.ChainID()); err != nil {
		return fail(err)
	}
	if err := k.Events.Set(ctx, collections.Join(m.Id, e.Id), e); err != nil {
		return fail(err)
	}
	if err := k.OpenEvents.Set(ctx, m.Id, e.Id); err != nil {
		return fail(err)
	}
	if err := k.Due.Set(ctx, collections.Join(e.EffectiveUnixTime, m.Id)); err != nil {
		return fail(err)
	}
	emit(ctx, "MarketEventProposed", m.Id, attr("event", number(e.Id)), attr("kind", e.Kind.String()), attr("commitment", hex.EncodeToString(e.Commitment)))
	return e, k.Markets.Set(ctx, m.Id, m)
}

// openEvent returns the event that a message names while it can still change.
func (k *Keeper) openEvent(ctx sdk.Context, id string, event uint64) (types.Market, types.MarketEvent, error) {
	m, err := k.load(ctx, id)
	if err != nil {
		return m, types.MarketEvent{}, err
	}
	e, err := k.Events.Get(ctx, collections.Join(id, event))
	if err != nil {
		return m, e, market.NotFound(err, "event", event)
	}
	if !e.Open() {
		return m, e, errorsmod.Wrapf(pledgeway.ErrState, "event %d is in %s", e.Id, e.State)
	}
	return m, e, nil
}

func (k *Keeper) approveEvent(ctx sdk.Context, msg *types.MsgApproveEvent) error {
	m, e, err := k.openEvent(ctx, msg.Market, msg.Event)
	if err != nil {
		return err
	}
	switch {
	case msg.SettlementAuthority != m.Terms.SettlementAuthority:
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q is not the settlement authority of market %s", msg.SettlementAuthority, m.Id)
	case e.State != types.EventState_EVENT_STATE_PROPOSED:
		return errorsmod.Wrapf(pledgeway.ErrState, "event %d is already approved", e.Id)
	case !bytes.Equal(e.Commitment, msg.Commitment):
		return errorsmod.Wrap(pledgeway.ErrConflict, "the approval names another event")
	}
	e.State = types.EventState_EVENT_STATE_APPROVED
	emit(ctx, "MarketEventApproved", m.Id, attr("event", number(e.Id)))
	return k.Events.Set(ctx, collections.Join(m.Id, e.Id), e)
}

func (k *Keeper) cancelEvent(ctx sdk.Context, msg *types.MsgCancelEvent) error {
	m, e, err := k.openEvent(ctx, msg.Market, msg.Event)
	if err != nil {
		return err
	}
	if msg.Signer != m.Terms.SettlementAuthority && (msg.Signer != m.Owner || e.State == types.EventState_EVENT_STATE_APPROVED) {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q cannot cancel event %d of market %s", msg.Signer, e.Id, m.Id)
	}
	return k.closeEvent(ctx, e, types.EventState_EVENT_STATE_CANCELLED)
}

func (k *Keeper) setFinalPrice(ctx sdk.Context, msg *types.MsgSetFinalPrice) error {
	m, err := k.load(ctx, msg.Market)
	if err != nil {
		return err
	}
	if msg.SettlementAuthority != m.Terms.SettlementAuthority {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q is not the settlement authority of market %s", msg.SettlementAuthority, m.Id)
	}
	if m.Lifecycle != types.Lifecycle_LIFECYCLE_SETTLEMENT_ONLY || ctx.BlockTime().Unix() < priceDeadline(m) {
		return errorsmod.Wrapf(pledgeway.ErrState, "market %s is in %s and does not need a price from its authority", m.Id, m.Lifecycle)
	}
	p := types.Price{Mantissa: msg.Mantissa, Scale: msg.Scale, ObservedUnixTime: ctx.BlockTime().Unix()}
	if err := p.Validate(); err != nil {
		return err
	}
	finish(ctx, &m, p)
	return k.Markets.Set(ctx, m.Id, m)
}
