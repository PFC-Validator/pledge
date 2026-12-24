package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// quoteHandler is one side of a quoted trade. read takes what the sides have
// in common from an intent.
type quoteHandler struct {
	k    *Keeper
	read func(intents.IntentDoc, types.Params) (f funding, beneficiary string, fee *types.FeeTerms, err error)
}

// QuoteHandler returns the handler of intents that are a maker's quote.
func (k *Keeper) QuoteHandler() expected.IntentHandler {
	return quoteHandler{k, func(doc intents.IntentDoc, p types.Params) (funding, string, *types.FeeTerms, error) {
		q, err := types.CheckQuote(doc, p)
		return funding{expected.HandlerQuote, q.Vault, q.Reservation}, q.Beneficiary, nil, err
	}}
}

// AcceptHandler returns the handler of intents that accept a quote.
func (k *Keeper) AcceptHandler() expected.IntentHandler {
	return quoteHandler{k, func(doc intents.IntentDoc, p types.Params) (funding, string, *types.FeeTerms, error) {
		a, err := types.CheckAccept(doc, p)
		return funding{expected.HandlerAccept, a.Vault, a.Reservation}, a.Beneficiary, &a.Fee, err
	}}
}

// Open ties the intent to its reservation, which is used once.
func (h quoteHandler) Open(ctx sdk.Context, i intents.Intent) error {
	params, err := h.k.Params.Get(ctx)
	if err != nil {
		return err
	}
	f, beneficiary, fee, err := h.read(i.Doc, params)
	if err != nil {
		return err
	}
	if fee != nil {
		if err := h.k.checkFee(ctx, types.QuoteMarket, *fee, true); err != nil {
			return err
		}
	}
	t, err := h.k.intents.GetType(ctx, i.Doc.Type, i.Doc.TypeVersion)
	if err != nil {
		return err
	}
	if t.FillRule != intents.FillRule_FILL_RULE_EXACT {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "a quote and an acceptance need an intent type that is filled exactly")
	}
	return h.k.open(ctx, i, f, beneficiary)
}

// Fill takes one side's coins to the clearing account.
func (h quoteHandler) Fill(ctx sdk.Context, i intents.Intent, req expected.FillRequest) (effects []pledgeway.EffectRef, err error) {
	if _, err := stepOf(ctx, i.Id); err != nil {
		return nil, err
	}
	f, _, _, err := h.read(i.Doc, types.Ceilings())
	if err != nil {
		return nil, pledgeway.Terminal(err)
	}
	err = atomic(ctx, func(ctx sdk.Context) error {
		if _, err := h.k.checkFunding(ctx, f, i.Doc.Denom, i.Doc.Quantity); err != nil {
			return err
		}
		receipt, err := h.k.use(ctx, i, f, req)
		effects = []pledgeway.EffectRef{receipt.Effect}
		return err
	})
	return effects, err
}

func (h quoteHandler) Closed(ctx sdk.Context, i intents.Intent) error {
	f, _, _, err := h.read(i.Doc, types.Ceilings())
	if err != nil {
		return err
	}
	return h.k.closed(ctx, i.Id, f)
}

// intentFor returns an intent of one of the module's handlers.
func (k *Keeper) intentFor(ctx sdk.Context, id, handler string) (intents.Intent, error) {
	i, err := k.intents.GetIntent(ctx, id)
	if err != nil {
		return i, err
	}
	t, err := k.intents.GetType(ctx, i.Doc.Type, i.Doc.TypeVersion)
	if err == nil && t.Handler != handler {
		err = pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "intent %s is not for %s", id, handler))
	}
	return i, err
}

// SettleQuote exchanges a quote and an acceptance. The acceptance names the
// trade: once it is settled, the same call returns the receipt.
func (k *Keeper) SettleQuote(ctx sdk.Context, msg *types.MsgSettleQuote) (trade types.Trade, existing bool, err error) {
	if _, err := pledgeway.Address("executor", msg.Executor); err != nil {
		return trade, false, err
	}
	trade, err = k.Trades.Get(ctx, msg.AcceptId)
	if err == nil {
		if trade.QuoteId != msg.QuoteId {
			return types.Trade{}, false, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrConflict, "%s took quote %s", trade.AcceptId, trade.QuoteId))
		}
		return trade, true, nil
	}
	if !errors.Is(err, collections.ErrNotFound) {
		return trade, false, err
	}
	err = atomic(ctx, func(ctx sdk.Context) error {
		trade, err = k.settleQuote(ctx, msg)
		return err
	})
	if err != nil {
		return types.Trade{}, false, err
	}
	return trade, false, nil
}

func (k *Keeper) settleQuote(ctx sdk.Context, msg *types.MsgSettleQuote) (types.Trade, error) {
	fail := func(err error) (types.Trade, error) { return types.Trade{}, err }
	quote, err := k.intentFor(ctx, msg.QuoteId, expected.HandlerQuote)
	if err != nil {
		return fail(err)
	}
	accept, err := k.intentFor(ctx, msg.AcceptId, expected.HandlerAccept)
	if err != nil {
		return fail(err)
	}
	q, err := types.CheckQuote(quote.Doc, types.Ceilings())
	if err != nil {
		return fail(err)
	}
	a, err := types.CheckAccept(accept.Doc, types.Ceilings())
	if err != nil {
		return fail(err)
	}
	t, err := types.NewTrade(quote, accept, q, a)
	if err != nil {
		return fail(err)
	}
	if err := k.checkFee(ctx, types.QuoteMarket, a.Fee, false); err != nil {
		return fail(err)
	}
	t.Executor, t.Height = msg.Executor, ctx.BlockHeight()

	before := k.held(ctx, t.Input.Denom, t.Gross.Denom)
	for _, i := range []intents.Intent{quote, accept} {
		marked := ctx.WithValue(step{}, fillStep{intent: i.Id})
		if _, existing, err := k.intents.Fill(marked, msg.Executor, intents.FillCommand{IntentId: i.Id, FillId: types.QuoteFillID, Quantity: i.Doc.Quantity}); err != nil {
			return fail(err)
		} else if existing {
			return fail(pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrState, "intent %s was used", i.Id)))
		}
	}
	if err := k.pay(ctx, q.Beneficiary, t.Input); err != nil {
		return fail(err)
	}
	if err := k.pay(ctx, t.Beneficiary, sdk.Coin{Denom: t.Gross.Denom, Amount: t.Net}); err != nil {
		return fail(err)
	}
	for _, f := range t.OutputFees {
		if err := k.pay(ctx, f.Recipient, sdk.Coin{Denom: t.Gross.Denom, Amount: f.Amount}); err != nil {
			return fail(err)
		}
	}
	if err := k.creditFee(ctx, expected.TradeFeeCredit{
		Market: types.QuoteMarket, Operation: accept.Id, Fill: types.QuoteFillID, Revision: a.Fee.Revision, Basis: t.Input, Amount: t.Fee,
	}); err != nil {
		return fail(err)
	}
	if err := k.checkCleared(ctx, before, nil); err != nil {
		return fail(err)
	}
	if err := k.Trades.Set(ctx, t.AcceptId, t); err != nil {
		return fail(err)
	}
	emit(ctx, types.EventQuoteSettled, t.AcceptId,
		attribute(types.AttributeOperationID, t.AcceptId),
		attribute(types.AttributeQuote, t.QuoteId),
		attribute(types.AttributePrincipal, t.Taker),
		attribute(types.AttributeSpent, t.Input.String()),
		attribute(types.AttributeReceived, t.Gross.String()),
		attribute(types.AttributeNet, t.Net.String()),
		attribute(types.AttributeFee, t.Fee.String()),
		attribute(types.AttributeFeeRevision, number(t.FeeRevision)),
		attribute(types.AttributeExecutor, t.Executor))
	return t, nil
}
