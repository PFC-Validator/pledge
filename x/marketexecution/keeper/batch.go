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
	// from is where a search left off, and last is where to read on from.
	from types.SearchPosition
	last *bookKey
	// begun is the order that the search was in the middle of.
	begun string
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
	// newest is the last sequence that takes part.
	newest uint64
	// price is what the batch trades at, when that is already decided. Only
	// collected orders take part then.
	price uint64
	// paid tells which entries are collected.
	paid map[string]bool
	// executor is set for a search. handled counts the orders that it took in or
	// out, and unfinished tells that there are more.
	executor   string
	handled    int
	unfinished bool
}

func (k *Keeper) newBook(ctx sdk.Context, newest uint64) (*book, error) {
	p, err := k.Params.Get(ctx)
	return &book{bids: queue{side: types.Side_SIDE_BUY}, asks: queue{side: types.Side_SIDE_SELL}, most: int(p.MaxBatchOrders), newest: newest, paid: map[string]bool{}}, err
}

// cut reports whether a match of so many lots stopped because the batch had no
// room for the next orders, and not because the book no longer crosses.
func (b *book) cut(lots uint64) bool {
	return !b.bids.done && types.UsedUp(b.bids.entries, lots) || !b.asks.done && types.UsedUp(b.asks.entries, lots)
}

// accepts reports whether an order can trade at the batch's price. The orders
// behind one that cannot, cannot either.
func (b *book) accepts(o types.Order) bool {
	switch {
	case b.price == 0:
		return true
	case !o.Collected:
		return false
	case o.Terms.Side == types.Side_SIDE_BUY:
		return o.Terms.Price >= b.price
	default:
		return o.Terms.Price <= b.price
	}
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
// Orders that are too new are not counted at all. They are passed over by their
// key alone, which costs far less than placing one, and there are only as many
// as arrived since the run began. The others that cannot take part count
// against a wider limit.
func (k *Keeper) fill(ctx sdk.Context, m types.Market, b *book, q *queue) error {
	if q.done || q.full || len(q.entries) >= b.most {
		return nil
	}
	span := new(collections.Range[bookKey]).EndExclusive(collections.Join4(m.Id, int32(q.side)+1, uint64(0), uint64(0)))
	if q.last == nil {
		span = span.StartInclusive(collections.Join4(m.Id, int32(q.side), q.from.Rank, q.from.Sequence))
	} else {
		span = span.StartExclusive(*q.last)
	}
	q.done = true
	return k.Book.Walk(ctx, span, func(key bookKey, id string) (bool, error) {
		if key.K4() > b.newest {
			return false, nil
		}
		if q.read >= b.most*types.ReadFactor {
			q.done, q.full = false, true
			return true, nil
		}
		o, err := k.order(ctx, id)
		if err != nil {
			return true, err
		}
		if !b.accepts(o) {
			return true, nil
		}
		q.last = &key
		e := o.Entry()
		if key.K3() == q.from.Rank && key.K4() == q.from.Sequence {
			if q.from.Used >= e.Lots {
				return false, nil
			}
			e.Lots -= q.from.Used
			q.begun = id
		}
		q.read++
		reason, err := k.unsettleable(ctx, m, o)
		if err != nil {
			return true, err
		}
		switch {
		case reason == "":
			q.entries = append(q.entries, e)
			b.paid[id] = o.Collected
		case len(q.unsettleable) < b.most || b.executor != "":
			q.unsettleable = append(q.unsettleable, removal{id, reason})
		}
		if len(q.entries) >= b.most {
			q.done = false
			return true, nil
		}
		return false, nil
	})
}

// read brings the book's best orders in. Orders that the rules leave out make
// room for the next ones.
func (k *Keeper) read(ctx sdk.Context, m types.Market, b *book) error {
	for {
		if err := errors.Join(k.fill(ctx, m, b, &b.bids), k.fill(ctx, m, b, &b.asks)); err != nil {
			return err
		}
		bids, asks := types.LeaveOut(b.bids.entries, b.asks.entries)
		if len(bids) == len(b.bids.entries) && len(asks) == len(b.asks.entries) {
			return nil
		}
		b.bids.keep(bids)
		b.asks.keep(asks)
	}
}

// propose applies the rules to the book.
func (k *Keeper) propose(ctx sdk.Context, m types.Market, b *book) (types.BatchResult, error) {
	r := types.BatchResult{ChainId: ctx.ChainID(), Market: m.Id, Number: m.LastBatch + 1}
	if err := k.read(ctx, m, b); err != nil {
		return r, err
	}
	r.Price, r.Lots, r.Fills = types.Match(b.bids.entries, b.asks.entries)
	if r.Lots > 0 && b.price > 0 {
		r.Price = b.price
	}
	return r, nil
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
//
// A batch that has no room for all orders that cross starts a run. The next
// batches need not wait, and go on with the orders that were there, until
// those no longer cross.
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
	wait := errorsmod.Wrapf(pledgeway.ErrState, "the next batch of market %s is at height %d", m.Id, m.NextBatch())
	early := ctx.BlockHeight() < m.NextBatch()
	switch {
	case msg.Number != m.LastBatch+1:
		return nil, errorsmod.Wrapf(pledgeway.ErrState, "the next batch of market %s is %d", m.Id, m.LastBatch+1)
	case m.Paused:
		return nil, errorsmod.Wrapf(pledgeway.ErrHeld, "market %s is paused", m.Id)
	case m.RunSequence == 0 && early:
		return nil, wait
	}
	if m.RunSequence > 0 {
		if err := k.checkBudget(ctx, m); err != nil {
			return nil, err
		}
	}
	var res *types.MsgSettleBatchResponse
	err = atomic(ctx, func(ctx sdk.Context) error {
		waves := m.Waves(ctx.BlockHeight())
		for i, newest := range waves {
			b, err := k.newBook(ctx, newest)
			if err != nil {
				return err
			}
			res, err = k.settleBatch(ctx, m, b, msg)
			// A run that is stuck on failing orders does not keep others waiting.
			if c := (culprit{}); errors.As(err, &c) && i+1 < len(waves) {
				continue
			}
			if err != nil || !idle(res) {
				return err
			}
		}
		if early {
			return wait
		}
		return errorsmod.Wrapf(pledgeway.ErrState, "nothing in the book of market %s can trade", m.Id)
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// idle reports whether a settlement found nothing to do.
func idle(res *types.MsgSettleBatchResponse) bool {
	return res.Batch.Lots == 0 && len(res.Suspended) == 0
}

// checkBudget bounds the batches of a run in one block.
func (k *Keeper) checkBudget(ctx sdk.Context, m types.Market) error {
	if m.LastBatch < types.MaxBlockBatches {
		return nil
	}
	b, err := k.Batches.Get(ctx, collections.Join(m.Id, m.LastBatch+1-types.MaxBlockBatches))
	if err != nil {
		return err
	}
	if b.Height == ctx.BlockHeight() {
		return errorsmod.Wrapf(pledgeway.ErrState, "market %s had %d batches in this block and goes on in the next", m.Id, types.MaxBlockBatches)
	}
	return nil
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

// settleBatch does what there is to do for the orders of a book. That may be
// nothing.
func (k *Keeper) settleBatch(ctx sdk.Context, m types.Market, b *book, msg *types.MsgSettleBatch) (*types.MsgSettleBatchResponse, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	// No order is to blame while a denom cannot be sent at all.
	if err := k.checkDenoms(ctx, m); err != nil {
		return nil, err
	}
	res := &types.MsgSettleBatchResponse{Batch: types.Batch{
		Market: m.Id, Executor: msg.Executor, Height: ctx.BlockHeight(), BaseFee: sdkmath.ZeroInt(), QuoteFee: sdkmath.ZeroInt(),
	}}
	var failed []removal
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
		m.RunSequence = 0
		if b.price == 0 && b.cut(r.Lots) {
			m.RunSequence = b.newest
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
			failure = nil
			res.Batch.Number, res.Batch.Digest = 0, nil
			break
		}
	}
	removed := b.removals()
	if res.Batch.Lots == 0 {
		if failure != nil {
			return nil, failure
		}
		if len(removed) > 0 && len(msg.Digest) > 0 {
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

func (k *Keeper) checkDenoms(ctx sdk.Context, m types.Market) error {
	return k.bank.IsSendEnabledCoins(ctx, sdk.NewCoin(m.BaseDenom, m.Lot), sdk.NewCoin(m.QuoteDenom, m.Tick))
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
// fees. The clearing account must end as it began, apart from what it holds for
// collected orders.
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
	fills, orders := make([]types.Fill, 0, len(r.Fills)), make([]types.Order, 0, len(r.Fills))
	fees := map[string]sdkmath.Int{base.Denom: sdkmath.ZeroInt(), quote.Denom: sdkmath.ZeroInt()}
	// drawn is what the settlement takes out of what the clearing account holds
	// for collected orders, less what it adds.
	drawn := map[string]sdkmath.Int{base.Denom: sdkmath.ZeroInt(), quote.Denom: sdkmath.ZeroInt()}
	id := "batch-" + number(r.Number)
	for _, f := range r.Fills {
		o, fill, err := k.take(ctx, m, r, f, id, res.Batch.Executor)
		if err != nil {
			return culprit{f.OrderId, err}
		}
		fills, orders = append(fills, fill), append(orders, o)
		fees[fill.Spent.Denom] = fees[fill.Spent.Denom].Add(fill.Fee)
	}
	// Both sides are in. What comes from here on is paid out of them.
	for i, f := range fills {
		if o := orders[i]; o.Collected {
			spent, kept, err := k.payCollected(ctx, o, f)
			if err != nil {
				return err
			}
			drawn[f.Spent.Denom] = drawn[f.Spent.Denom].Add(spent)
			drawn[f.Received.Denom] = drawn[f.Received.Denom].Sub(kept)
		} else if err := k.pay(ctx, o.Terms.Beneficiary, f.Received); err != nil {
			return culprit{f.OrderId, err}
		}
		if err := k.creditFee(ctx, expected.TradeFeeCredit{
			Market: m.Id, Operation: f.OrderId, Fill: id, Revision: f.FeeRevision, Basis: f.Spent, Amount: f.Fee,
		}); err != nil {
			return err
		}
	}
	if err := k.checkCleared(ctx, before, drawn); err != nil {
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
// frees the rest. The coins of a collected order are there already, and
// payCollected stores it.
func (k *Keeper) take(ctx sdk.Context, m types.Market, r types.BatchResult, f types.BatchFill, id, executor string) (types.Order, types.Fill, error) {
	o, err := k.order(ctx, f.OrderId)
	if err != nil {
		return o, types.Fill{}, err
	}
	s := fillStep{intent: o.Id, batch: r.Number, lots: f.Lots, price: r.Price}
	if o.Collected {
		o, fill, err := k.record(ctx, m, o, s, id)
		if err == nil && o.Left() == 0 {
			o = k.closeOrder(ctx, o, types.OrderState_ORDER_STATE_FILLED)
		}
		return o, fill, err
	}
	leg, err := o.Leg(m, f.Lots, r.Price)
	if err != nil {
		return o, types.Fill{}, err
	}
	marked := ctx.WithValue(step{}, s)
	if _, existing, err := k.intents.Fill(marked, executor, intents.FillCommand{IntentId: o.Id, FillId: id, Quantity: leg.Debit()}); err != nil {
		return o, types.Fill{}, err
	} else if existing {
		return o, types.Fill{}, errorsmod.Wrapf(sdkerrors.ErrLogic, "order %s already has a fill %s", o.Id, id)
	}
	i, err := k.intents.GetIntent(ctx, o.Id)
	if err != nil {
		return o, types.Fill{}, err
	}
	if f.Lots == o.Left() && i.IsOpen() {
		if _, err := k.intents.Cancel(ctx, o.Principal, o.Id); err != nil {
			return o, types.Fill{}, err
		}
	}
	fill, err := k.Fills.Get(ctx, collections.Join3(m.Id, r.Number, o.Id))
	return o, fill, notFound(err, "the fill of order %s", o.Id)
}

// pay sends coins from the clearing account and checks that they arrived.
func (k *Keeper) pay(ctx sdk.Context, to string, amount sdk.Coin) error {
	if !amount.IsPositive() {
		return nil
	}
	if err := k.checkRecipient(to); err != nil {
		return err
	}
	return k.send(ctx, to, amount)
}

func (k *Keeper) send(ctx sdk.Context, to string, amount sdk.Coin) error {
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

// checkCleared requires that the clearing account has what it had, less what was
// drawn. Coins that someone sent there change nothing.
func (k *Keeper) checkCleared(ctx sdk.Context, before []sdk.Coin, drawn map[string]sdkmath.Int) error {
	for _, c := range before {
		if d, ok := drawn[c.Denom]; ok {
			c.Amount = c.Amount.Sub(d)
		}
		if now := k.held(ctx, c.Denom)[0]; !now.Equal(c) {
			return errorsmod.Wrapf(sdkerrors.ErrLogic, "the clearing account should have %s and has %s", c, now)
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
