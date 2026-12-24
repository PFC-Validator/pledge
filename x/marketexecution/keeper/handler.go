package keeper

import (
	"errors"
	"strings"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

// step marks the context of the one fill that a settlement is making. A fill
// that comes any other way would take one side's coins without paying it.
type step struct{}

type fillStep struct {
	intent string
	// batch, lots and price are set for an order that is not collected.
	batch, lots, price uint64
	collect            bool
}

func stepOf(ctx sdk.Context, intent string) (fillStep, error) {
	s, ok := ctx.Value(step{}).(fillStep)
	if !ok || s.intent != intent {
		return s, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "intent %s is filled only by a settlement of both sides", intent))
	}
	return s, nil
}

// funding is what an intent pays with.
type funding struct {
	handler, vault, reservation string
}

// checkFunding requires that the reservation can pay an amount to the clearing
// account.
func (k *Keeper) checkFunding(ctx sdk.Context, f funding, denom string, amount sdkmath.Int) (collateral.Reservation, error) {
	r, err := k.funds.GetReservation(ctx, f.reservation)
	if err != nil {
		return r, err
	}
	switch {
	case r.Handler != f.handler || r.Vault != f.vault || r.Denom != denom || r.Beneficiary != types.ClearingAddress().String():
		return r, pledgeway.Terminal(errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "reservation %s does not pay %s to the clearing account for %s", r.Id, denom, f.handler))
	case r.State != collateral.ReservationState_RESERVATION_STATE_ACTIVE || r.Remaining.LT(amount) || !r.AllowPartial && !r.Remaining.Equal(amount):
		return r, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrInsufficient, "reservation %s cannot pay %s%s", r.Id, amount, denom))
	case r.Expires.Reached(ctx):
		return r, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrExpired, "reservation %s", r.Id))
	}
	return r, nil
}

// open does what every new intent of the module needs: no earlier
// cancellation, the current fee, and a reservation of its own that lasts as
// long and that the principal may use.
func (k *Keeper) open(ctx sdk.Context, i intents.Intent, f funding, beneficiary string) error {
	if err := refuseReentry(ctx); err != nil {
		return err
	}
	principal := i.Doc.Principal
	if has, err := k.CancelMarks.Has(ctx, collections.Join(principal, i.Id)); err != nil {
		return err
	} else if has {
		return pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrState, "%s was cancelled before it arrived", i.Id))
	}
	r, err := k.checkFunding(ctx, f, i.Doc.Denom, i.Doc.Quantity)
	if err != nil {
		return err
	}
	if !outlives(r.Expires, i.Doc.Deadline) {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "reservation %s can expire before the intent", r.Id)
	}
	if used, err := k.Uses.Has(ctx, r.Id); err != nil {
		return err
	} else if used {
		return errorsmod.Wrapf(pledgeway.ErrConflict, "reservation %s backs another intent", r.Id)
	}
	vault, err := k.funds.GetVault(ctx, f.vault)
	if err != nil {
		return err
	}
	// Someone who could never pay from the vault must not hold up its
	// reservations.
	if vault.Owner != principal {
		decision, err := k.policy.Evaluate(ctx, policy.Action{
			Scope: vault.Id, Action: expected.ActionConsume, Principal: principal, Signer: principal,
			Denom: i.Doc.Denom, Amount: i.Doc.Quantity, Recipient: r.Beneficiary,
		})
		if err != nil {
			return err
		}
		if !decision.Granted {
			return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s may not pay from vault %s", principal, vault.Id)
		}
	}
	if err := k.checkRecipient(beneficiary); err != nil {
		return err
	}
	return k.Uses.Set(ctx, r.Id, i.Id)
}

// outlives reports whether funds are held at least until a deadline.
func outlives(funds, deadline pledgeway.Deadline) bool {
	return (funds.Height == 0 || deadline.Height > 0 && deadline.Height <= funds.Height) &&
		(funds.UnixTime == 0 || deadline.UnixTime > 0 && deadline.UnixTime <= funds.UnixTime)
}

func (k *Keeper) checkRecipient(address string) error {
	a, err := pledgeway.Address("recipient", address)
	if err != nil {
		return err
	}
	if k.bank.BlockedAddr(a) {
		return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "%s is not allowed to receive funds", address)
	}
	return nil
}

// checkFee requires the rate in force. A revision that kept the market's rate
// leaves signed fees valid.
func (k *Keeper) checkFee(ctx sdk.Context, market string, signed types.FeeTerms, exact bool) error {
	revision, bps, err := k.fees.TradeFee(ctx, market)
	if err != nil {
		return err
	}
	if signed.Bps != bps || signed.Revision > revision || exact && signed.Revision != revision {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the fee is %d basis points in revision %d, and %d in %d were signed", bps, revision, signed.Bps, signed.Revision)
	}
	return nil
}

// use takes an intent's coins to the clearing account. The policy judges the
// principal alone, because the executor has no say in the terms.
func (k *Keeper) use(ctx sdk.Context, i intents.Intent, f funding, req expected.FillRequest) (collateral.ConsumeReceipt, error) {
	clearing := types.ClearingAddress().String()
	receipt, err := k.funds.Consume(inTransfer(ctx), expected.ConsumeRequest{
		Handler: f.handler, Reservation: f.reservation, Operation: i.Id + "." + req.FillID, Vault: f.vault,
		Beneficiary: clearing, Denom: i.Doc.Denom, Amount: req.Quantity, Principal: i.Doc.Principal, Signer: i.Doc.Principal,
	})
	if err == nil && (receipt.Recipient != clearing || receipt.Denom != i.Doc.Denom || !receipt.Amount.Equal(req.Quantity)) {
		err = errorsmod.Wrapf(sdkerrors.ErrLogic, "reservation %s paid something else", f.reservation)
	}
	return receipt, err
}

// closed lets go of a reservation and returns what is left of it to its
// vault. A refusal there leaves the owner to release it and never keeps an
// intent from closing.
func (k *Keeper) closed(ctx sdk.Context, intent string, f funding) error {
	if err := refuseReentry(ctx); err != nil {
		return err
	}
	if id, err := k.Uses.Get(ctx, f.reservation); err != nil || id != intent {
		if errors.Is(err, collections.ErrNotFound) {
			return nil
		}
		return err
	}
	if err := k.Uses.Remove(ctx, f.reservation); err != nil {
		return err
	}
	_ = atomic(ctx, func(ctx sdk.Context) error {
		r, err := k.funds.GetReservation(ctx, f.reservation)
		if err != nil || !r.IsActive() {
			return err
		}
		vault, err := k.funds.GetVault(ctx, r.Vault)
		if err != nil {
			return err
		}
		_, err = k.funds.Release(ctx, &collateral.MsgRelease{Owner: vault.Owner, Reservation: r.Id})
		return err
	})
	return nil
}

// orderHandler keeps the book.
type orderHandler struct{ k *Keeper }

// OrderHandler returns the handler of intents that are orders.
func (k *Keeper) OrderHandler() expected.IntentHandler { return orderHandler{k} }

func orderFunding(o types.OrderPayload) funding {
	return funding{expected.HandlerOrder, o.Vault, o.Reservation}
}

// Open puts an order behind the others at its price.
func (h orderHandler) Open(ctx sdk.Context, i intents.Intent) error {
	k := h.k
	terms, err := types.DecodeOrder(i.Doc)
	if err != nil {
		return err
	}
	m, err := k.market(ctx, terms.Market)
	if err != nil {
		return err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if err := types.CheckOrder(i.Doc, terms, m, params); err != nil {
		return err
	}
	if terms.Lots < m.MinLots {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "market %s takes orders of at least %d lots", m.Id, m.MinLots)
	}
	t, err := k.intents.GetType(ctx, i.Doc.Type, i.Doc.TypeVersion)
	if err != nil {
		return err
	}
	if t.FillRule != intents.FillRule_FILL_RULE_PARTIAL {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "orders need an intent type that can be filled in parts")
	}
	// A batch takes the best orders, whoever settles it and whenever.
	if len(i.Doc.Executors) > 0 || i.Doc.NotBeforeUnixTime > ctx.BlockTime().Unix() {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "an order cannot name executors or start later")
	}
	if err := k.checkFee(ctx, m.Id, terms.Fee, true); err != nil {
		return err
	}
	if err := k.open(ctx, i, orderFunding(terms), terms.Beneficiary); err != nil {
		return err
	}
	r, err := k.funds.GetReservation(ctx, terms.Reservation)
	if err != nil {
		return err
	}
	if !r.AllowPartial {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "reservation %s does not allow partial use", r.Id)
	}
	o := types.Order{
		Id: i.Id, Principal: i.Doc.Principal, Terms: terms, Sequence: m.NextSequence(ctx.BlockHeight()), State: types.OrderState_ORDER_STATE_OPEN,
		Spent: sdkmath.ZeroInt(), Received: sdkmath.ZeroInt(), Fee: sdkmath.ZeroInt(), Revision: 1, OpenedHeight: ctx.BlockHeight(),
		Held: sdkmath.ZeroInt(), Owed: sdkmath.ZeroInt(),
	}
	if err := errors.Join(k.Markets.Set(ctx, m.Id, m), k.setOrder(ctx, o)); err != nil {
		return err
	}
	emit(ctx, types.EventOrderAccepted, o.Id,
		attribute(types.AttributeMarket, m.Id),
		attribute(types.AttributePrincipal, o.Principal),
		attribute(types.AttributeSide, strings.ToLower(strings.TrimPrefix(terms.Side.String(), "SIDE_"))),
		attribute(types.AttributeLots, number(terms.Lots)),
		attribute(types.AttributePrice, number(terms.Price)),
		attribute(types.AttributeSequence, number(o.Sequence)))
	return nil
}

func bookKeyOf(o types.Order) bookKey {
	return collections.Join4(o.Terms.Market, int32(o.Terms.Side), o.Rank(), o.Sequence)
}

// setOrder stores an order and keeps the indexes. Its sequence must not have
// changed while it was in the book.
func (k *Keeper) setOrder(ctx sdk.Context, o types.Order) error {
	if err := k.Orders.Set(ctx, o.Id, o); err != nil {
		return err
	}
	if err := k.OrdersByAccount.Set(ctx, collections.Join(o.Principal, o.Id)); err != nil {
		return err
	}
	if o.State == types.OrderState_ORDER_STATE_OPEN {
		return k.Book.Set(ctx, bookKeyOf(o), o.Id)
	}
	return k.Book.Remove(ctx, bookKeyOf(o))
}

// Fill takes an order's side of a batch. It works the leg out again from the
// signed terms, so no mistake in the matching can go beyond them.
func (h orderHandler) Fill(ctx sdk.Context, i intents.Intent, req expected.FillRequest) (effects []pledgeway.EffectRef, err error) {
	s, err := stepOf(ctx, i.Id)
	if err != nil {
		return nil, err
	}
	err = atomic(ctx, func(ctx sdk.Context) error {
		k := h.k
		o, err := k.order(ctx, i.Id)
		if err != nil {
			return err
		}
		m, err := k.market(ctx, o.Terms.Market)
		if err != nil {
			return err
		}
		if err := types.CheckOrder(i.Doc, o.Terms, m, types.Ceilings()); err != nil {
			return err
		}
		if o.State != types.OrderState_ORDER_STATE_OPEN {
			return errorsmod.Wrapf(pledgeway.ErrState, "order %s is not in the book", o.Id)
		}
		if s.collect {
			receipt, err := k.collected(ctx, i, o, req)
			effects = []pledgeway.EffectRef{receipt.Effect}
			return err
		}
		o, fill, err := k.record(ctx, m, o, s, req.FillID)
		if err != nil {
			return err
		}
		if debit := fill.Spent.Amount.Add(fill.Fee); !debit.Equal(req.Quantity) {
			return errorsmod.Wrapf(sdkerrors.ErrLogic, "the fill of order %s is for %s and not %s", o.Id, req.Quantity, debit)
		}
		if err := k.Orders.Set(ctx, o.Id, o); err != nil {
			return err
		}
		receipt, err := k.use(ctx, i, orderFunding(o.Terms), req)
		effects = []pledgeway.EffectRef{receipt.Effect, pledgeway.NewEffect(ctx, types.ModuleName, "fill", m.Id+"/"+number(s.batch)+"/"+o.Id)}
		return err
	})
	return effects, err
}

// record writes a fill down and gives the order as it is after that. Storing it
// and moving the coins are the caller's concern.
func (k *Keeper) record(ctx sdk.Context, m types.Market, o types.Order, s fillStep, id string) (types.Order, types.Fill, error) {
	leg, err := o.Leg(m, s.lots, s.price)
	if err != nil {
		return o, types.Fill{}, err
	}
	fill := types.Fill{
		Market: m.Id, Batch: s.batch, OrderId: o.Id, Lots: s.lots, Price: s.price, Spent: leg.Gives, Received: leg.Gets,
		Fee: leg.Fee, FeeRevision: o.Terms.Fee.Revision,
	}
	o.Filled, o.Revision = o.Filled+s.lots, o.Revision+1
	o.Spent, o.Received, o.Fee = o.Spent.Add(leg.Gives.Amount), o.Received.Add(leg.Gets.Amount), o.Fee.Add(leg.Fee)
	emit(ctx, types.EventTradeSettled, o.Id,
		attribute(types.AttributeOperationID, id),
		attribute(types.AttributeMarket, m.Id),
		attribute(types.AttributeBatch, number(s.batch)),
		attribute(types.AttributeLots, number(s.lots)),
		attribute(types.AttributePrice, number(s.price)),
		attribute(types.AttributeSpent, leg.Gives.String()),
		attribute(types.AttributeReceived, leg.Gets.String()),
		attribute(types.AttributeFee, leg.Fee.String()),
		attribute(types.AttributeFeeRevision, number(o.Terms.Fee.Revision)),
		attribute(types.AttributeFilled, number(o.Filled)))
	return o, fill, errors.Join(
		k.Fills.Set(ctx, collections.Join3(m.Id, s.batch, o.Id), fill),
		k.FillsByOrder.Set(ctx, collections.Join(o.Id, s.batch)),
	)
}

// Closed takes the order out of the book. A collected order stays there: its
// intent is closed because it has nothing more to give.
func (h orderHandler) Closed(ctx sdk.Context, i intents.Intent) error {
	k := h.k
	o, err := k.order(ctx, i.Id)
	if err != nil {
		return err
	}
	if err := k.closed(ctx, o.Id, orderFunding(o.Terms)); err != nil || o.Collected {
		return err
	}
	state := types.OrderState_ORDER_STATE_CANCELLED
	if i.State == intents.IntentState_INTENT_STATE_EXPIRED {
		state = types.OrderState_ORDER_STATE_EXPIRED
	}
	return k.setOrder(ctx, k.closeOrder(ctx, o, state))
}

// closeOrder ends an order, as filled when nothing is left of it. The caller
// stores it.
func (k *Keeper) closeOrder(ctx sdk.Context, o types.Order, state types.OrderState) types.Order {
	if o.Left() == 0 {
		state = types.OrderState_ORDER_STATE_FILLED
	}
	o.State, o.Reason, o.ClosedHeight, o.Revision = state, "", ctx.BlockHeight(), o.Revision+1
	emit(ctx, types.EventOrderClosed, o.Id,
		attribute(types.AttributeMarket, o.Terms.Market),
		attribute(types.AttributeState, strings.ToLower(strings.TrimPrefix(o.State.String(), "ORDER_STATE_"))),
		attribute(types.AttributeFilled, number(o.Filled)))
	return o
}

// CancelOrder withdraws what is left of an order. One that is not known yet is
// marked, so that it is refused when it arrives.
func (k *Keeper) CancelOrder(ctx sdk.Context, msg *types.MsgCancelOrder) (released sdkmath.Int, early bool, err error) {
	released = sdkmath.ZeroInt()
	if _, err := pledgeway.Address("principal", msg.Principal); err != nil {
		return released, false, err
	}
	if err := types.ValidateOrderID(msg.OrderId); err != nil {
		return released, false, err
	}
	err = atomic(ctx, func(ctx sdk.Context) error {
		o, err := k.Orders.Get(ctx, msg.OrderId)
		if err == nil && o.Collected {
			released, err = k.claim(ctx, msg.Principal, o)
			return err
		} else if err != nil && !errors.Is(err, collections.ErrNotFound) {
			return err
		}
		_, err = k.intents.GetIntent(ctx, msg.OrderId)
		if err == nil {
			released, err = k.intents.Cancel(ctx, msg.Principal, msg.OrderId)
			return err
		}
		if !errors.Is(err, pledgeway.ErrNotFound) {
			return err
		}
		early = true
		key := collections.Join(msg.Principal, msg.OrderId)
		if has, err := k.CancelMarks.Has(ctx, key); err != nil || has {
			return err
		}
		emit(ctx, types.EventCancelMarked, msg.OrderId, attribute(types.AttributePrincipal, msg.Principal))
		return k.CancelMarks.Set(ctx, key, types.CancelMark{Principal: msg.Principal, OrderId: msg.OrderId, Height: ctx.BlockHeight()})
	})
	return released, early, err
}

// ResumeOrder puts a suspended order back, behind the others at its price.
func (k *Keeper) ResumeOrder(ctx sdk.Context, msg *types.MsgResumeOrder) error {
	return atomic(ctx, func(ctx sdk.Context) error {
		o, err := k.order(ctx, msg.OrderId)
		if err != nil {
			return err
		}
		if o.Principal != msg.Principal {
			return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "order %s is not %.80q's", o.Id, msg.Principal)
		}
		if o.State != types.OrderState_ORDER_STATE_SUSPENDED {
			return errorsmod.Wrapf(pledgeway.ErrState, "order %s is not suspended", o.Id)
		}
		m, err := k.market(ctx, o.Terms.Market)
		if err != nil {
			return err
		}
		if reason, err := k.unsettleable(ctx, m, o); err != nil {
			return err
		} else if reason != "" {
			return pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrState, "order %s still cannot be settled: %s", o.Id, reason), reason)
		}
		o.State, o.Reason, o.Sequence, o.OpenedHeight, o.Revision = types.OrderState_ORDER_STATE_OPEN, "", m.NextSequence(ctx.BlockHeight()), ctx.BlockHeight(), o.Revision+1
		emit(ctx, types.EventOrderResumed, o.Id,
			attribute(types.AttributeMarket, m.Id), attribute(types.AttributeSequence, number(o.Sequence)))
		return errors.Join(k.Markets.Set(ctx, m.Id, m), k.setOrder(ctx, o))
	})
}

// unsettleable gives the reason why an order cannot be settled now, or none.
func (k *Keeper) unsettleable(ctx sdk.Context, m types.Market, o types.Order) (string, error) {
	if _, bps, err := k.fees.TradeFee(ctx, o.Terms.Market); err != nil {
		return "", err
	} else if bps != o.Terms.Fee.Bps {
		return types.ReasonFeeChanged, nil
	}
	if o.Collected {
		// Everything else was judged when its coins were taken.
		return "", nil
	}
	if o.Terms.Lots < m.MinLots {
		return types.ReasonTooSmall, nil
	}
	i, err := k.intents.GetIntent(ctx, o.Id)
	if err != nil {
		return "", err
	}
	if i.Doc.Deadline.Reached(ctx) {
		return types.ReasonExpired, nil
	}
	if err := k.checkRecipient(o.Terms.Beneficiary); err != nil {
		return types.ReasonBeneficiary, nil
	}
	if _, err := k.checkFunding(ctx, orderFunding(o.Terms), i.Doc.Denom, i.Remaining); err != nil {
		return types.ReasonReservation, nil
	}
	return "", nil
}
