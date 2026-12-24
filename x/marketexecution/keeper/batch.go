package keeper

import (
	"bytes"
	"encoding/hex"
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

// culprit is a failure that belongs to one order. The others can settle
// without it.
type culprit struct {
	order string
	error
}

func (c culprit) Unwrap() error { return c.error }

// removal is an order that leaves the book because it cannot be settled.
type removal struct{ order, reason string }

// queue is one side of a book, read in priority order as far as a batch needs.
type queue struct {
	side types.Side
	// last is where to read on from.
	last *bookKey
	// entries can take part, unsettleable cannot be settled, and passed are
	// those whose minimum the other side cannot meet.
	entries              []types.Entry
	unsettleable, passed []removal
	read                 int
	// done is the end of the side, and full the end of what a batch may read.
	done, full bool
}

type book struct {
	bids, asks queue
	most       int
}

func newBook(p types.Params) *book {
	return &book{bids: queue{side: types.Side_SIDE_BUY}, asks: queue{side: types.Side_SIDE_SELL}, most: int(p.MaxBatchOrders)}
}

// removals are the orders to take out of the book. Those that wait for their
// minimum normally stay. When there are so many that the batch could not read
// past them, they go too, or they would hide the rest for good.
func (b *book) removals() (all []removal) {
	for _, q := range []*queue{&b.bids, &b.asks} {
		all = append(all, q.unsettleable...)
		if q.full {
			all = append(all, q.passed[:min(len(q.passed), b.most)]...)
		}
	}
	return all
}

func (b *book) drop(id string) {
	b.bids.entries, b.asks.entries = without(b.bids.entries, id), without(b.asks.entries, id)
}

// keep replaces the entries by those that are left of them.
func (q *queue) keep(rest []types.Entry) {
	next := 0
	for _, e := range q.entries {
		if next < len(rest) && rest[next].ID == e.ID {
			next++
			continue
		}
		q.passed = append(q.passed, removal{e.ID, types.ReasonMinimumNotMet})
	}
	q.entries = rest
}

// fill reads on until the side has as many orders as a batch may have.
//
// An order takes part from the block after the one it arrived in, so nobody
// can answer an order in front of a batch. Orders of this block are not counted
// at all: there are only as many as fit in the block, and each cost more to
// place than it costs to pass over. The others that cannot take part count
// against a wider limit.
func (k *Keeper) fill(ctx sdk.Context, m types.Market, q *queue, most int) error {
	if q.done || q.full || len(q.entries) >= most {
		return nil
	}
	span := new(collections.Range[bookKey]).EndExclusive(collections.Join4(m.Id, int32(q.side)+1, uint64(0), uint64(0)))
	if q.last == nil {
		span = span.StartInclusive(collections.Join4(m.Id, int32(q.side), uint64(0), uint64(0)))
	} else {
		span = span.StartExclusive(*q.last)
	}
	q.done = true
	return k.Book.Walk(ctx, span, func(key bookKey, id string) (bool, error) {
		q.last = &key
		o, err := k.order(ctx, id)
		if err != nil {
			return true, err
		}
		if o.OpenedHeight >= ctx.BlockHeight() {
			return false, nil
		}
		if q.read >= most*types.ReadFactor {
			q.done, q.full = false, true
			return true, nil
		}
		q.read++
		reason, err := k.unsettleable(ctx, m, o)
		if err != nil {
			return true, err
		}
		switch {
		case reason == "":
			q.entries = append(q.entries, o.Entry())
		case len(q.unsettleable) < most:
			q.unsettleable = append(q.unsettleable, removal{id, reason})
		}
		if len(q.entries) >= most {
			q.done = false
			return true, nil
		}
		return false, nil
	})
}

// propose applies the rules to the book. Orders that the rules leave out make
// room for the next ones.
func (k *Keeper) propose(ctx sdk.Context, m types.Market, b *book) (types.BatchResult, error) {
	r := types.BatchResult{ChainId: ctx.ChainID(), Market: m.Id, Number: m.LastBatch + 1}
	for {
		if err := k.fill(ctx, m, &b.bids, b.most); err != nil {
			return r, err
		}
		if err := k.fill(ctx, m, &b.asks, b.most); err != nil {
			return r, err
		}
		bids, asks := types.LeaveOut(b.bids.entries, b.asks.entries)
		if len(bids) == len(b.bids.entries) && len(asks) == len(b.asks.entries) {
			r.Price, r.Lots, r.Fills = types.Match(bids, asks)
			return r, nil
		}
		b.bids.keep(bids)
		b.asks.keep(asks)
	}
}

func without(side []types.Entry, id string) []types.Entry {
	var rest []types.Entry
	for _, e := range side {
		if e.ID != id {
			rest = append(rest, e)
		}
	}
	return rest
}

// SettleBatch matches a market's book and settles the result. A batch number
// that is settled returns its receipt.
//
// An order whose own transfer fails is left out and the rest is matched again,
// so that it cannot hold up the market. When nothing trades without it, the
// call fails and changes nothing, because the cause may pass.
func (k *Keeper) SettleBatch(ctx sdk.Context, msg *types.MsgSettleBatch) (*types.MsgSettleBatchResponse, error) {
	if _, err := pledgeway.Address("executor", msg.Executor); err != nil {
		return nil, err
	}
	if len(msg.Digest) != 0 && len(msg.Digest) != 32 {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a digest has 32 bytes")
	}
	m, err := k.market(ctx, msg.Market)
	if err != nil {
		return nil, err
	}
	if msg.Number >= 1 && msg.Number <= m.LastBatch {
		return k.settled(ctx, msg)
	}
	switch next := m.LastBatchHeight + int64(m.BatchBlocks); {
	case msg.Number != m.LastBatch+1:
		return nil, errorsmod.Wrapf(pledgeway.ErrState, "the next batch of market %s is %d", m.Id, m.LastBatch+1)
	case m.Paused:
		return nil, errorsmod.Wrapf(pledgeway.ErrHeld, "market %s is paused", m.Id)
	case m.LastBatch > 0 && ctx.BlockHeight() < next:
		return nil, errorsmod.Wrapf(pledgeway.ErrState, "the next batch of market %s is at height %d", m.Id, next)
	}
	var res *types.MsgSettleBatchResponse
	err = atomic(ctx, func(ctx sdk.Context) error {
		res, err = k.settleBatch(ctx, m, msg)
		return err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// settled returns the receipt of an earlier batch.
func (k *Keeper) settled(ctx sdk.Context, msg *types.MsgSettleBatch) (*types.MsgSettleBatchResponse, error) {
	b, err := k.Batches.Get(ctx, collections.Join(msg.Market, msg.Number))
	if err != nil {
		return nil, notFound(err, "batch %d of market %s", msg.Number, msg.Market)
	}
	if len(msg.Digest) > 0 && !bytes.Equal(msg.Digest, b.Digest) {
		return nil, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrConflict, "batch %d of market %s had another result", b.Number, b.Market))
	}
	fills, err := k.batchFills(ctx, b)
	return &types.MsgSettleBatchResponse{Batch: b, Fills: fills, Existing: true}, err
}

func (k *Keeper) batchFills(ctx sdk.Context, b types.Batch) ([]types.Fill, error) {
	var fills []types.Fill
	err := k.Fills.Walk(ctx, collections.NewSuperPrefixedTripleRange[string, uint64, string](b.Market, b.Number), func(_ fillKey, f types.Fill) (bool, error) {
		fills = append(fills, f)
		return false, nil
	})
	return fills, err
}

func (k *Keeper) settleBatch(ctx sdk.Context, m types.Market, msg *types.MsgSettleBatch) (*types.MsgSettleBatchResponse, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	// No order is to blame while a denom cannot be sent at all.
	if err := k.bank.IsSendEnabledCoins(ctx, sdk.NewCoin(m.BaseDenom, m.Lot), sdk.NewCoin(m.QuoteDenom, m.Tick)); err != nil {
		return nil, err
	}
	b := newBook(params)
	res := &types.MsgSettleBatchResponse{Batch: types.Batch{
		Market: m.Id, Executor: msg.Executor, Height: ctx.BlockHeight(), BaseFee: sdkmath.ZeroInt(), QuoteFee: sdkmath.ZeroInt(),
	}}
	var failed []removal
	cleared := false
	var failure error
	for failures := uint32(0); ; {
		r, err := k.propose(ctx, m, b)
		if err != nil {
			return nil, err
		}
		if r.Lots == 0 {
			break
		}
		digest, err := r.Hash()
		if err != nil {
			return nil, err
		}
		if len(msg.Digest) > 0 && !bytes.Equal(msg.Digest, digest) {
			// The book has moved on. The solver has to look at it again, and a
			// queue must not wait for the old one to come back.
			return nil, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrConflict, "the book of market %s gives the result %x", m.Id, digest))
		}
		failure = atomic(ctx, func(ctx sdk.Context) error {
			res.Batch.Number, res.Batch.Digest = r.Number, digest
			return k.settleResult(ctx, m, r, res)
		})
		if failure == nil {
			break
		}
		var c culprit
		if len(msg.Digest) > 0 || !errors.As(failure, &c) {
			return nil, failure
		}
		failed = append(failed, removal{c.order, types.ReasonSettlementFails})
		b.drop(c.order)
		if failures++; failures >= params.MaxFailures {
			// Enough to let the next call start behind them.
			failure, cleared = nil, true
			res.Batch.Number, res.Batch.Digest = 0, nil
			break
		}
	}
	removed := b.removals()
	if res.Batch.Lots == 0 {
		if failure != nil {
			return nil, failure
		}
		if len(removed) == 0 && !cleared {
			return nil, errorsmod.Wrapf(pledgeway.ErrState, "nothing in the book of market %s can trade", m.Id)
		}
		if len(msg.Digest) > 0 {
			return nil, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrConflict, "nothing in the book of market %s can trade", m.Id))
		}
	}
	for _, r := range append(removed, failed...) {
		if err := k.suspend(ctx, r); err != nil {
			return nil, err
		}
		res.Suspended = append(res.Suspended, r.order)
	}
	return res, nil
}

func (k *Keeper) suspend(ctx sdk.Context, r removal) error {
	o, err := k.order(ctx, r.order)
	if err != nil {
		return err
	}
	o.State, o.Reason, o.Revision = types.OrderState_ORDER_STATE_SUSPENDED, r.reason, o.Revision+1
	emit(ctx, types.EventOrderSuspended, o.Id,
		attribute(types.AttributeMarket, o.Terms.Market), attribute(types.AttributeReason, o.Reason))
	return k.setOrder(ctx, o)
}

// settleResult takes the coins of every order, then pays every order and the
// fees. The clearing account must end as it began.
func (k *Keeper) settleResult(ctx sdk.Context, m types.Market, r types.BatchResult, res *types.MsgSettleBatchResponse) error {
	base, quote, err := m.Exchange(r.Lots, r.Price)
	if err != nil {
		return err
	}
	clearing := types.ClearingAddress()
	if _, err := k.policy.Authorize(ctx, policy.Action{
		Scope: m.Id, Action: expected.ActionMarketSettle, Principal: res.Batch.Executor, Signer: res.Batch.Executor,
		Denom: quote.Denom, Amount: quote.Amount, Recipient: clearing.String(),
		Operation: expected.ActionMarketSettle + "/" + m.Id + "/" + number(r.Number),
	}); err != nil {
		return err
	}
	before := k.held(ctx, base.Denom, quote.Denom)
	fills := make([]types.Fill, 0, len(r.Fills))
	fees := map[string]sdkmath.Int{base.Denom: sdkmath.ZeroInt(), quote.Denom: sdkmath.ZeroInt()}
	id := "batch-" + number(r.Number)
	for _, f := range r.Fills {
		fill, err := k.take(ctx, m, r, f, id, res.Batch.Executor)
		if err != nil {
			return culprit{f.OrderId, err}
		}
		fills = append(fills, fill)
		fees[fill.Spent.Denom] = fees[fill.Spent.Denom].Add(fill.Fee)
	}
	// Both sides are in. What comes from here on is paid out of them.
	for _, f := range fills {
		o, err := k.order(ctx, f.OrderId)
		if err != nil {
			return err
		}
		if err := k.pay(ctx, o.Terms.Beneficiary, f.Received); err != nil {
			return culprit{f.OrderId, err}
		}
		if err := k.creditFee(ctx, expected.TradeFeeCredit{
			Market: m.Id, Operation: f.OrderId, Fill: id, Revision: f.FeeRevision, Basis: f.Spent, Amount: f.Fee,
		}); err != nil {
			return err
		}
	}
	if err := k.checkCleared(ctx, before); err != nil {
		return err
	}
	b := &res.Batch
	b.Price, b.Lots, b.Fills, b.BaseFee, b.QuoteFee = r.Price, r.Lots, uint32(len(fills)), fees[base.Denom], fees[quote.Denom]
	res.Fills = fills
	m.LastBatch, m.LastBatchHeight, m.LastPrice = r.Number, ctx.BlockHeight(), r.Price
	emit(ctx, types.EventBatchSettled, m.Id,
		attribute(types.AttributeOperationID, id),
		attribute(types.AttributeBatch, number(r.Number)),
		attribute(types.AttributePrice, number(r.Price)),
		attribute(types.AttributeLots, number(r.Lots)),
		attribute(types.AttributeDigest, hex.EncodeToString(b.Digest)),
		attribute(types.AttributeExecutor, b.Executor))
	return errors.Join(k.Markets.Set(ctx, m.Id, m), k.Batches.Set(ctx, collections.Join(m.Id, r.Number), *b))
}

// take fills one order's intent, which brings its coins to the clearing
// account. An order that is done but could have cost more is closed, which
// frees the rest.
func (k *Keeper) take(ctx sdk.Context, m types.Market, r types.BatchResult, f types.BatchFill, id, executor string) (types.Fill, error) {
	o, err := k.order(ctx, f.OrderId)
	if err != nil {
		return types.Fill{}, err
	}
	leg, err := o.Leg(m, f.Lots, r.Price)
	if err != nil {
		return types.Fill{}, err
	}
	marked := ctx.WithValue(step{}, fillStep{intent: o.Id, batch: r.Number, lots: f.Lots, price: r.Price})
	if _, existing, err := k.intents.Fill(marked, executor, intents.FillCommand{IntentId: o.Id, FillId: id, Quantity: leg.Debit()}); err != nil {
		return types.Fill{}, err
	} else if existing {
		return types.Fill{}, errorsmod.Wrapf(sdkerrors.ErrLogic, "order %s already has a fill %s", o.Id, id)
	}
	i, err := k.intents.GetIntent(ctx, o.Id)
	if err != nil {
		return types.Fill{}, err
	}
	if f.Lots == o.Left() && i.IsOpen() {
		if _, err := k.intents.Cancel(ctx, o.Principal, o.Id); err != nil {
			return types.Fill{}, err
		}
	}
	fill, err := k.Fills.Get(ctx, collections.Join3(m.Id, r.Number, o.Id))
	return fill, notFound(err, "the fill of order %s", o.Id)
}

// pay sends coins from the clearing account and checks that they arrived.
func (k *Keeper) pay(ctx sdk.Context, to string, amount sdk.Coin) error {
	if !amount.IsPositive() {
		return nil
	}
	if err := k.checkRecipient(to); err != nil {
		return err
	}
	if err := k.bank.IsSendEnabledCoins(ctx, amount); err != nil {
		return err
	}
	recipient := sdk.MustAccAddressFromBech32(to)
	before := k.bank.GetBalance(ctx, recipient, amount.Denom)
	if err := k.bank.SendCoins(inTransfer(ctx), types.ClearingAddress(), recipient, sdk.NewCoins(amount)); err != nil {
		return err
	}
	if after := k.bank.GetBalance(ctx, recipient, amount.Denom); !after.Equal(before.Add(amount)) {
		return errorsmod.Wrapf(sdkerrors.ErrLogic, "%s of %s arrived at %s", after.Amount.Sub(before.Amount), amount, to)
	}
	return nil
}

func (k *Keeper) creditFee(ctx sdk.Context, fee expected.TradeFeeCredit) error {
	before := k.held(ctx, fee.Basis.Denom)
	if err := k.fees.CreditTradeFee(inTransfer(ctx), types.ClearingAddress(), fee); err != nil {
		return err
	}
	if paid := before[0].Sub(k.held(ctx, fee.Basis.Denom)[0]); !paid.Amount.Equal(fee.Amount) {
		return errorsmod.Wrapf(sdkerrors.ErrLogic, "the fee of %s is %s and %s was paid", fee.Operation, fee.Amount, paid)
	}
	return nil
}

func (k *Keeper) held(ctx sdk.Context, denoms ...string) []sdk.Coin {
	coins := make([]sdk.Coin, len(denoms))
	for i, denom := range denoms {
		coins[i] = k.bank.GetBalance(ctx, types.ClearingAddress(), denom)
	}
	return coins
}

// checkCleared requires that the clearing account has what it had. Coins that
// someone sent there change nothing.
func (k *Keeper) checkCleared(ctx sdk.Context, before []sdk.Coin) error {
	for _, c := range before {
		if now := k.held(ctx, c.Denom)[0]; !now.Equal(c) {
			return errorsmod.Wrapf(sdkerrors.ErrLogic, "the clearing account had %s and has %s", c, now)
		}
	}
	return nil
}

// settleCommand runs SettleBatch from a queue.
type settleCommand struct{ k *Keeper }

// CommandHandler returns the x/topics handler that settles batches.
func (k *Keeper) CommandHandler() expected.CommandHandler { return settleCommand{k} }

func decodeCommand(body []byte) (types.SettleCommand, error) {
	var c types.SettleCommand
	if err := pledgeway.DecodeCanonical(body, &c); err != nil {
		return c, err
	}
	if _, _, err := pledgeway.ParseRef(c.Market, types.Ceilings().MaxIdLength); err != nil {
		return c, err
	}
	if c.Number == 0 || len(c.Digest) != 0 && len(c.Digest) != 32 {
		return c, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a settlement names a batch, and a digest has 32 bytes")
	}
	return c, nil
}

func (h settleCommand) Validate(_ sdk.Context, _ uint32, body []byte) error {
	_, err := decodeCommand(body)
	return err
}

// Handle settles the batch the command names. When all it can do is take
// orders out of the book, it does that and is finished, because a queue would
// otherwise wait behind them.
func (h settleCommand) Handle(ctx sdk.Context, req expected.CommandRequest) ([]pledgeway.EffectRef, error) {
	c, err := decodeCommand(req.Body)
	if err != nil {
		return nil, pledgeway.Terminal(err)
	}
	res, err := h.k.SettleBatch(ctx, &types.MsgSettleBatch{Executor: req.Executor, Market: c.Market, Number: c.Number, Digest: c.Digest})
	if err != nil {
		return nil, err
	}
	var effects []pledgeway.EffectRef
	if res.Batch.Lots > 0 {
		effect := pledgeway.NewEffect(ctx, types.ModuleName, "batch", c.Market+"/"+number(res.Batch.Number))
		if res.Existing {
			// Another transaction did it, and the receipt has its height.
			effect.Height, effect.TxHash = res.Batch.Height, ""
		}
		effects = append(effects, effect)
	}
	for _, id := range res.Suspended {
		effects = append(effects, pledgeway.NewEffect(ctx, types.ModuleName, "suspension", id))
	}
	return effects, nil
}
