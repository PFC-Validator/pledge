package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

// step marks the context of the one fill that a settlement is making. A fill
// that comes any other way would have no other side.
type step struct{}

type fillStep struct {
	intent, market, receipt string
	version                 uint64
	side                    types.Side
	lots, price             uint64
}

// orderHandler judges orders for x/intents, which checks the signature, the
// nonce, the deadline, the matcher and the lots that are left.
type orderHandler struct{ k *Keeper }

// OrderHandler returns the handler of intents that are orders.
func (k *Keeper) OrderHandler() expected.IntentHandler { return orderHandler{k} }

// Open accepts an order. It reserves nothing: the margin is checked at every
// fill, and an order that the trader cannot back is not filled.
func (h orderHandler) Open(ctx sdk.Context, i intents.Intent) error {
	k, doc := h.k, i.Doc
	terms, err := types.DecodeOrder(doc)
	if err != nil {
		return err
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		if has, err := k.CancelMarks.Has(ctx, collections.Join(doc.Principal, i.Id)); err != nil {
			return err
		} else if has {
			return pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrState, "%s was cancelled before it arrived", i.Id))
		}
		m, err := k.load(ctx, terms.Market)
		if err != nil {
			return err
		}
		if err := active(m); err != nil {
			return err
		}
		if terms.MarketVersion != m.Config.Version {
			return otherVersion(m, terms.MarketVersion)
		}
		t, err := k.intents.GetType(ctx, doc.Type, doc.TypeVersion)
		if err != nil {
			return err
		}
		if t.FillRule != intents.FillRule_FILL_RULE_PARTIAL {
			return errorsmod.Wrap(pledgeway.ErrNotAllowed, "orders need an intent type that can be filled in parts")
		}
		// Orders arrive also while there is no fee to sign. They can then only
		// reduce positions, or take over failing ones.
		if fee, _ := k.rate(ctx, m.Id); terms.Fee != fee {
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the fee is %d basis points in revision %d, and %d in %d were signed", fee.Bps, fee.Revision, terms.Fee.Bps, terms.Fee.Revision)
		}
		zero := sdkmath.ZeroInt()
		o := types.Order{Id: i.Id, Trader: doc.Principal, Terms: terms, Lots: doc.Quantity.Uint64(), Value: zero, Fee: zero, Waived: zero}
		emit(ctx, "OrderAccepted", o.Id, attr("market", m.Id), attr("trader", o.Trader), attr("side", terms.Side.String()),
			attr("lots", number(o.Lots)), attr("price", number(terms.Price)))
		return k.Orders.Set(ctx, o.Id, o)
	})
}

// rate is the fee that orders are signed with now, and nothing when x/fees
// cannot say.
func (k *Keeper) rate(ctx sdk.Context, id string) (types.FeeTerms, error) {
	revision, bps, err := k.fees.TradeFee(ctx, id)
	if err != nil {
		return types.FeeTerms{}, err
	}
	return types.FeeTerms{Revision: revision, Bps: bps}, nil
}

func otherVersion(m types.Market, signed uint64) error {
	return pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the order was signed for version %d of market %s, which is at %d", signed, m.Id, m.Config.Version))
}

// Fill compares a fill with the signed terms, which it reads again from the
// intent. The settlement that is under way does the rest.
func (h orderHandler) Fill(ctx sdk.Context, i intents.Intent, req expected.FillRequest) ([]pledgeway.EffectRef, error) {
	s, ok := ctx.Value(step{}).(fillStep)
	if !ok || s.intent != i.Id {
		return nil, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "order %s is filled only by a settlement of both sides", i.Id))
	}
	terms, err := types.DecodeOrder(i.Doc)
	if err != nil {
		return nil, err
	}
	switch {
	case terms.Market != s.market || terms.Side != s.side:
		return nil, pledgeway.Terminal(errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "order %s is a %s in market %s", i.Id, terms.Side, terms.Market))
	case terms.MarketVersion != s.version:
		return nil, otherVersion(types.Market{Id: s.market, Config: types.Config{Version: s.version}}, terms.MarketVersion)
	case s.side == types.Side_SIDE_BUY && s.price > terms.Price || s.side == types.Side_SIDE_SELL && s.price < terms.Price:
		return nil, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the price %d is beyond the limit %d of order %s", s.price, terms.Price, i.Id))
	case !req.Quantity.Equal(sdkmath.NewIntFromUint64(s.lots)):
		return nil, errorsmod.Wrapf(sdkerrors.ErrLogic, "the fill of order %s is for %s lots and not %d", i.Id, req.Quantity, s.lots)
	}
	return []pledgeway.EffectRef{pledgeway.NewEffect(ctx, types.ModuleName, "fill", s.market+"/"+s.receipt)}, nil
}

// Closed has nothing to give back.
func (orderHandler) Closed(sdk.Context, intents.Intent) error { return nil }

// take uses lots of an order and works out the fee on them. For all fills of an
// order together it is the fee of their sum.
func (k *Keeper) take(ctx sdk.Context, m types.Market, executor, receipt, id string, side types.Side, lots, price uint64) (types.Order, sdkmath.Int, error) {
	fail := func(err error) (types.Order, sdkmath.Int, error) { return types.Order{}, sdkmath.Int{}, err }
	marked := ctx.WithValue(step{}, fillStep{intent: id, market: m.Id, receipt: receipt, version: m.Config.Version, side: side, lots: lots, price: price})
	if _, existing, err := k.intents.Fill(marked, executor, intents.FillCommand{IntentId: id, FillId: receipt, Quantity: sdkmath.NewIntFromUint64(lots)}); err != nil {
		return fail(err)
	} else if existing {
		return fail(errorsmod.Wrapf(sdkerrors.ErrLogic, "order %s already has a fill %s", id, receipt))
	}
	o, err := k.Orders.Get(ctx, id)
	if err != nil {
		return fail(market.NotFound(err, "order", id))
	}
	// The schedule may have changed since the order arrived, but not its rate.
	// Without any rate payFee decides.
	if now, err := k.rate(ctx, m.Id); err == nil && now.Bps != o.Terms.Fee.Bps {
		return fail(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the fee is now %d basis points, and order %s was signed for %d", now.Bps, o.Id, o.Terms.Fee.Bps))
	}
	o.Filled, o.Value = o.Filled+lots, o.Value.Add(sdkmath.NewIntFromUint64(lots).Mul(sdkmath.NewIntFromUint64(price)))
	total := o.Due(m.Terms)
	fee := total.Sub(o.Fee)
	o.Fee = total
	return o, fee, k.Orders.Set(ctx, o.Id, o)
}

// payFee sends an order's fee out of the market's custody, after the records
// were saved. When x/fees has no price for it, a trade that lowers risk goes on
// without a fee, because no schedule may keep a position open. A transfer that
// fails is no reason for that, and can be tried again.
func (k *Keeper) payFee(ctx sdk.Context, m *types.Market, s *party, receipt string, basis sdkmath.Int, reduces bool) error {
	fee, before := s.leg.Fee, k.escrow.Held(ctx, m.Id, m.Terms.QuoteDenom)
	_, unpriced := k.rate(ctx, m.Id)
	err := market.Atomic(ctx, func(ctx sdk.Context) error {
		if unpriced != nil {
			return unpriced
		}
		return k.fees.CreditTradeFee(inTransfer(ctx), k.escrow.Address(m.Id), expected.TradeFeeCredit{
			Market: m.Id, Operation: s.order.Id, Fill: receipt, Revision: s.order.Terms.Fee.Revision, Basis: quote(*m, basis), Amount: fee,
		})
	})
	if err != nil {
		// ErrNotAllowed is the answer of a rule that does not list the denom.
		if !reduces || unpriced == nil && !errors.Is(err, pledgeway.ErrNotAllowed) {
			return err
		}
		m.Charge(&s.p, fee.Neg())
		s.leg.Fee = sdkmath.ZeroInt()
		s.order.Fee, s.order.Waived = s.order.Fee.Sub(fee), s.order.Waived.Add(basis.Quo(m.Terms.Tick))
		emit(ctx, "FeeWaived", m.Id, attr("order", s.order.Id), attr("receipt", receipt), attr("fee", fee.String()))
		ctx.Logger().Error("a trade went on without its fee", "market", m.Id, "order", s.order.Id, "err", err)
		if err := k.Orders.Set(ctx, s.order.Id, *s.order); err != nil {
			return err
		}
		return k.save(ctx, *m, s.p)
	}
	if paid := before.Sub(k.escrow.Held(ctx, m.Id, m.Terms.QuoteDenom)); !paid.Equal(fee) {
		return errorsmod.Wrapf(sdkerrors.ErrLogic, "the fee of order %s is %s and %s was paid", s.order.Id, fee, paid)
	}
	return nil
}

// cancelOrder withdraws what is left of an order. One that is not known yet is
// marked, so that it is refused when it arrives. It asks for no price and no
// permission, and works in every state of a market.
func (k *Keeper) cancelOrder(ctx sdk.Context, msg *types.MsgCancelOrder) (*types.MsgCancelOrderResponse, error) {
	if _, err := pledgeway.Address("trader", msg.Trader); err != nil {
		return nil, err
	}
	if err := intents.ValidateIntentID(msg.OrderId); err != nil {
		return nil, err
	}
	switch o, err := k.Orders.Get(ctx, msg.OrderId); {
	case err == nil:
		left, err := k.intents.Cancel(ctx, msg.Trader, o.Id)
		if err != nil {
			return nil, err
		}
		emit(ctx, "OrderCancelled", o.Id, attr("market", o.Terms.Market), attr("lots", left.String()))
		return &types.MsgCancelOrderResponse{Lots: left.Uint64()}, nil
	case !errors.Is(err, collections.ErrNotFound):
		return nil, err
	}
	if _, err := k.intents.GetIntent(ctx, msg.OrderId); err == nil {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "intent %s is not an order for a perpetual market", msg.OrderId)
	} else if !errors.Is(err, pledgeway.ErrNotFound) {
		return nil, err
	}
	emit(ctx, "OrderCancelled", msg.OrderId, attr("trader", msg.Trader), attr("early", "true"))
	return &types.MsgCancelOrderResponse{Early: true}, k.CancelMarks.Set(ctx, collections.Join(msg.Trader, msg.OrderId),
		types.CancelMark{Trader: msg.Trader, OrderId: msg.OrderId, Height: ctx.BlockHeight()})
}
