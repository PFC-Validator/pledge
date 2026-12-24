package keeper

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	intents "github.com/terra-money/core/v2/x/intents/types"
	marketexecution "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/marketprivacy/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

func roundName(r types.Round) string { return r.Market + "/" + number(r.Number) }

// round returns a round that has orders, its venue, and where it is now.
func (k *Keeper) round(ctx sdk.Context, id string, n uint64) (types.Venue, types.Round, types.Schedule, error) {
	v, err := k.venue(ctx, id)
	if err != nil {
		return v, types.Round{}, types.Schedule{}, err
	}
	r, err := k.Rounds.Get(ctx, collections.Join(id, n))
	if err != nil {
		return v, r, types.Schedule{}, market.NotFound(err, "round", id+"/"+number(n))
	}
	return v, r, v.Schedule(n, ctx.BlockHeight()), nil
}

// Commit adds a hash to the current round. There is no limit on how many a
// round takes, because one party could then use all of them up.
func (k *Keeper) Commit(ctx sdk.Context, msg *types.MsgCommit) (sequence uint64, existing bool, err error) {
	if _, err := pledgeway.Address("committer", msg.Committer); err != nil {
		return 0, false, err
	}
	if err := types.CheckHash(msg.Hash); err != nil {
		return 0, false, err
	}
	v, err := k.venue(ctx, msg.Market)
	if err != nil {
		return 0, false, err
	}
	key := collections.Join(v.Market, msg.Round)
	byHash := collections.Join(key, collections.Join(msg.Committer, msg.Hash))
	if sequence, existing, err = market.Lookup(ctx, k.ByHash, byHash); err != nil || existing {
		return sequence, existing, err
	}
	now, started := v.Current(ctx.BlockHeight())
	switch {
	case !v.Active || !started:
		return 0, false, errorsmod.Wrapf(pledgeway.ErrHeld, "market %s takes no sealed orders now", v.Market)
	case msg.Round < now.Round || msg.Round == now.Round && now.Phase != types.Phase_PHASE_COMMIT:
		return 0, false, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrExpired, "round %d takes no more orders", msg.Round))
	case msg.Round > now.Round:
		return 0, false, errorsmod.Wrapf(pledgeway.ErrState, "the round is %d", now.Round)
	}
	r, found, err := market.Lookup(ctx, k.Rounds, key)
	if err != nil {
		return 0, false, err
	}
	if !found {
		r = types.Round{Market: v.Market, Number: msg.Round}
	}
	c := types.Commitment{
		Market: r.Market, Round: r.Number, Sequence: r.Commitments + 1, Committer: msg.Committer, Hash: msg.Hash, Height: ctx.BlockHeight(),
	}
	if err := r.Extend(ctx.ChainID(), c); err != nil {
		return 0, false, err
	}
	emit(ctx, types.EventCommitted, roundName(r),
		attribute(types.AttributeSequence, number(c.Sequence)),
		attribute(types.AttributeCommitter, c.Committer),
		attribute(types.AttributeHash, hex.EncodeToString(c.Hash)))
	return c.Sequence, false, errors.Join(k.Rounds.Set(ctx, key, r), k.setCommitment(ctx, c))
}

func (k *Keeper) setCommitment(ctx sdk.Context, c types.Commitment) error {
	round := collections.Join(c.Market, c.Round)
	return errors.Join(
		k.Commitments.Set(ctx, collections.Join(round, c.Sequence), c),
		k.ByHash.Set(ctx, collections.Join(round, collections.Join(c.Committer, c.Hash)), c.Sequence),
	)
}

// Reveal opens a sealed order. It has to be exactly the one that was
// committed, signed by its principal, and good enough to go to the book now.
func (k *Keeper) Reveal(ctx sdk.Context, msg *types.MsgReveal) (id string, existing bool, err error) {
	fail := func(err error) (string, bool, error) { return "", false, err }
	if _, err := pledgeway.Address("sender", msg.Sender); err != nil {
		return fail(err)
	}
	v, r, now, err := k.round(ctx, msg.Market, msg.Round)
	if err != nil {
		return fail(err)
	}
	sealed, err := msg.Sealed(ctx.ChainID())
	if err != nil {
		return fail(err)
	}
	hash, err := sealed.Hash()
	if err != nil {
		return fail(err)
	}
	round := collections.Join(r.Market, r.Number)
	sequence, found, err := market.Lookup(ctx, k.ByHash, collections.Join(round, collections.Join(msg.Committer, hash)))
	if err != nil {
		return fail(err)
	}
	if !found {
		return fail(errorsmod.Wrapf(pledgeway.ErrNotFound, "round %s has no commitment to this order", roundName(r)))
	}
	entry := collections.Join(round, sequence)
	if old, found, err := market.Lookup(ctx, k.Reveals, entry); err != nil || found {
		return old.IntentId, found, err
	}
	switch now.Phase {
	case types.Phase_PHASE_REVEAL:
	case types.Phase_PHASE_COMMIT:
		return fail(errorsmod.Wrapf(pledgeway.ErrState, "round %s is revealed from height %d on", roundName(r), now.RevealHeight))
	default:
		return fail(pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrExpired, "the reveal phase of round %s", roundName(r))))
	}
	if !bytes.Equal(msg.SetDigest, r.SetDigest) {
		return fail(types.ErrDigest(r))
	}
	order, err := k.checkSealed(v, now, msg)
	if err != nil {
		return fail(err)
	}
	// Submit it and throw the result away. Whoever reveals learns now what is
	// wrong with the order, while there is still time to mend it.
	trial, _ := ctx.CacheContext()
	id, submitted, err := k.intents.Submit(mark(trial, v.Market), submission(msg.Sender, msg.Doc, msg.PublicKey, msg.Signature))
	if err != nil {
		return fail(err)
	}
	if known, err := k.ByIntent.Has(ctx, id); err != nil {
		return fail(err)
	} else if known || submitted {
		return fail(errorsmod.Wrapf(pledgeway.ErrConflict, "order %s was revealed under another commitment", id))
	}
	reveal := types.Reveal{
		Market: r.Market, Round: r.Number, Sequence: sequence, IntentId: id, Doc: msg.Doc, PublicKey: msg.PublicKey, Signature: msg.Signature,
		Side: int32(order.Side), Rank: marketexecution.Order{Terms: order}.Rank(), State: types.RevealState_REVEAL_STATE_WAITING, Height: ctx.BlockHeight(),
	}
	r.Reveals++
	emit(ctx, types.EventRevealed, id,
		attribute(types.AttributeRound, roundName(r)),
		attribute(types.AttributeSequence, number(sequence)))
	return id, false, errors.Join(k.Rounds.Set(ctx, round, r), k.setReveal(ctx, reveal))
}

func submission(sender string, doc intents.IntentDoc, publicKey, signature []byte) *intents.MsgSubmitIntent {
	return &intents.MsgSubmitIntent{Submitter: sender, Doc: doc, PublicKey: publicKey, Signature: signature}
}

// checkSealed requires what only a sealed order needs. x/intents and
// x/marketexecution check the rest.
func (k *Keeper) checkSealed(v types.Venue, now types.Schedule, msg *types.MsgReveal) (marketexecution.OrderPayload, error) {
	order, err := marketexecution.DecodeOrder(msg.Doc)
	if err != nil {
		return order, err
	}
	switch {
	case order.Market != v.Market:
		err = errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "the order is for market %.260s", order.Market)
	case msg.Doc.Type != v.Terms.IntentType || msg.Doc.TypeVersion != v.Terms.IntentVersion:
		err = errorsmod.Wrapf(pledgeway.ErrNotAllowed, "market %s takes intents of %s version %d", v.Market, v.Terms.IntentType, v.Terms.IntentVersion)
	// The order then cannot trade in a later round, whose traders would know it.
	case msg.Doc.Deadline.Height != now.EndHeight:
		err = errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "an order of round %d has the deadline %d", now.Round, now.EndHeight)
	// Without it, x/intents would take the sender's word when the sender is
	// the principal, and the order could not be loaded by anyone else.
	case len(msg.PublicKey) == 0 || len(msg.Signature) == 0:
		err = errorsmod.Wrap(pledgeway.ErrUnauthorized, "a sealed order carries its principal's signature")
	}
	return order, err
}

func waitingKeyOf(v types.Reveal) waitingKey {
	return collections.Join3(collections.Join(v.Market, v.Round), v.Side, collections.Join(v.Rank, v.Sequence))
}

// setReveal stores a reveal and keeps the indexes.
func (k *Keeper) setReveal(ctx sdk.Context, v types.Reveal) error {
	waiting, inBook := k.Waiting.Remove, k.InBook.Remove
	switch v.State {
	case types.RevealState_REVEAL_STATE_WAITING:
		waiting = k.Waiting.Set
	case types.RevealState_REVEAL_STATE_LOADED:
		inBook = k.InBook.Set
	}
	return errors.Join(
		k.Reveals.Set(ctx, collections.Join(collections.Join(v.Market, v.Round), v.Sequence), v),
		k.ByIntent.Set(ctx, v.IntentId),
		waiting(ctx, waitingKeyOf(v)),
		inBook(ctx, collections.Join3(v.Market, v.Round, v.Sequence)),
	)
}

// Advance does one bounded piece of a round's work. In the settle phase it
// first puts all revealed orders in the book, the best price first and then
// the earlier commitment, and in a later block settles them at one price. After
// the round it deletes what is not needed any more.
func (k *Keeper) Advance(ctx sdk.Context, msg *types.MsgAdvance) (r types.Round, handled uint32, err error) {
	if _, err := pledgeway.Address("executor", msg.Executor); err != nil {
		return r, 0, err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return r, 0, err
	}
	limit := params.MaxStep
	if msg.Limit > 0 {
		limit = min(limit, msg.Limit)
	}
	v, r, now, err := k.round(ctx, msg.Market, msg.Round)
	if err != nil {
		return r, 0, err
	}
	err = market.Atomic(ctx, func(ctx sdk.Context) error {
		switch {
		case now.Phase == types.Phase_PHASE_OVER:
			handled, err = k.remove(ctx, &r, limit)
		case now.Phase != types.Phase_PHASE_SETTLE:
			err = errorsmod.Wrapf(pledgeway.ErrState, "round %s is settled from height %d on", roundName(r), now.SettleHeight)
		case r.Batch > 0:
			err = errorsmod.Wrapf(pledgeway.ErrState, "round %s was settled in batch %d", roundName(r), r.Batch)
		case r.LoadedHeight == 0:
			handled, err = k.load(ctx, v, &r, msg.Executor, limit)
		case r.LoadedHeight == ctx.BlockHeight():
			err = errorsmod.Wrapf(pledgeway.ErrState, "round %s is settled in a later block than it was loaded", roundName(r))
		default:
			handled, err = k.settle(ctx, &r, msg.Executor)
		}
		if err != nil {
			return err
		}
		return k.Rounds.Set(ctx, collections.Join(r.Market, r.Number), r)
	})
	if err != nil {
		return types.Round{}, 0, err
	}
	return r, handled, nil
}

// load puts up to limit orders in the book. The orders of earlier rounds go
// first: past their deadline they cannot trade, but a batch would still count
// them among the best.
func (k *Keeper) load(ctx sdk.Context, v types.Venue, r *types.Round, executor string, limit uint32) (handled uint32, err error) {
	for ; handled < limit; handled++ {
		old, err := market.Keys(ctx, k.InBook, collections.NewPrefixedTripleRange[string, uint64, uint64](v.Market), 1)
		if err != nil {
			return handled, err
		}
		if len(old) == 0 || old[0].K2() == r.Number {
			break
		}
		if err := k.close(ctx, collections.Join(collections.Join(old[0].K1(), old[0].K2()), old[0].K3())); err != nil {
			return handled, err
		}
	}
	round := collections.Join(r.Market, r.Number)
	for _, side := range []struct {
		side   marketexecution.Side
		loaded *uint32
	}{{marketexecution.Side_SIDE_BUY, &r.LoadedBuys}, {marketexecution.Side_SIDE_SELL, &r.LoadedSells}} {
		for {
			best, err := market.Keys(ctx, k.Waiting,
				collections.NewSuperPrefixedTripleRange[roundKey, int32, collections.Pair[uint64, uint64]](round, int32(side.side)), 1)
			if err != nil {
				return handled, err
			}
			if len(best) == 0 {
				break
			}
			if handled == limit {
				return handled, nil
			}
			loaded, err := k.loadOne(ctx, collections.Join(round, best[0].K3().K2()), executor)
			if err != nil {
				return handled, err
			}
			if handled++; loaded {
				*side.loaded++
			} else {
				r.Dropped++
			}
		}
	}
	m, err := k.execution.Market(ctx, r.Market)
	if err != nil {
		return handled, err
	}
	r.LoadedHeight, r.LastSequence = ctx.BlockHeight(), m.LastSequence
	return handled, nil
}

// loadOne submits one order. An order that is refused is dropped, so that it
// cannot hold up the others.
func (k *Keeper) loadOne(ctx sdk.Context, key entryKey, executor string) (loaded bool, err error) {
	v, err := k.Reveals.Get(ctx, key)
	if err != nil {
		return false, err
	}
	refusal := market.Atomic(ctx, func(ctx sdk.Context) error {
		_, _, err := k.intents.Submit(mark(ctx, v.Market), submission(executor, v.Doc, v.PublicKey, v.Signature))
		return err
	})
	if refusal == nil {
		v.State = types.RevealState_REVEAL_STATE_LOADED
		emit(ctx, types.EventLoaded, v.IntentId, attribute(types.AttributeSequence, number(v.Sequence)))
	} else {
		v.State, v.Reason = types.RevealState_REVEAL_STATE_DROPPED, reason(refusal)
		emit(ctx, types.EventDropped, v.IntentId, attribute(types.AttributeSequence, number(v.Sequence)), attribute(types.AttributeReason, v.Reason))
	}
	return refusal == nil, k.setReveal(ctx, v)
}

// reason is a refusal's registered code. Its text may differ between nodes.
func reason(err error) string {
	var e *errorsmod.Error
	if !errors.As(err, &e) {
		return "unregistered"
	}
	return fmt.Sprintf("%s/%d", e.Codespace(), e.ABCICode())
}

// settle does one bounded step of trading a loaded round. It first finds the one
// price for the whole round, and then settles batch after batch at that price
// until nothing is left that accepts it. The first batch comes with the last
// step of the search. Whatever happens to an order after it has paid, the price
// stays.
func (k *Keeper) settle(ctx sdk.Context, r *types.Round, executor string) (uint32, error) {
	found := r.Price == 0
	if found {
		if r.Search == nil {
			r.Search = &marketexecution.PriceSearch{}
		}
		price, done, err := k.execution.SearchPrice(ctx, executor, r.Market, r.LastSequence, r.Search)
		if err != nil || !done {
			return 0, err
		}
		if price == 0 {
			return 0, errorsmod.Wrapf(pledgeway.ErrState, "nothing in round %s can trade", roundName(*r))
		}
		r.Search, r.Price = nil, price
	}
	res, err := k.execution.SettleAt(mark(ctx, r.Market), executor, r.Market, r.LastSequence, r.Price)
	if err != nil {
		return 0, err
	}
	if res.Batch.Lots > 0 {
		r.Batches++
	}
	switch {
	case res.More:
	case r.Batches > 0:
		return uint32(len(res.Fills)), k.settled(ctx, r)
	case found:
		return 0, errorsmod.Wrapf(pledgeway.ErrState, "nothing in round %s can trade", roundName(*r))
	default:
		// The fee has changed. All orders that made the price are gone, and
		// nobody has traded at it.
		r.Price = 0
	}
	return uint32(len(res.Fills) + len(res.Suspended)), nil
}

// settled ends the trading of a round.
func (k *Keeper) settled(ctx sdk.Context, r *types.Round) error {
	m, err := k.execution.Market(ctx, r.Market)
	if err != nil {
		return err
	}
	r.Batch = m.LastBatch
	emit(ctx, types.EventRoundSettled, roundName(*r),
		attribute(types.AttributeOperationID, "batch-"+number(r.Batch)),
		attribute(types.AttributeBatch, number(r.Batch)),
		attribute(types.AttributeBatches, number(r.Batches)),
		attribute(types.AttributePrice, number(r.Price)),
		attribute(types.AttributeReveals, number(r.Reveals)),
		attribute(types.AttributeCommitments, number(r.Commitments)))
	return nil
}

// close ends an order whose round is over, which frees what it still reserves or
// has paid. If that fails, anyone can still expire the intent in x/intents, the
// principal can claim what was paid, and nothing here waits for it.
func (k *Keeper) close(ctx sdk.Context, key entryKey) error {
	v, err := k.Reveals.Get(ctx, key)
	if err != nil {
		return err
	}
	if i, err := k.intents.GetIntent(ctx, v.IntentId); err != nil {
		return err
	} else if i.IsOpen() {
		_ = market.Atomic(ctx, func(ctx sdk.Context) error { return k.intents.Expire(ctx, i.Id) })
	} else {
		_ = k.execution.EndCollected(ctx, i.Id)
	}
	v.State = types.RevealState_REVEAL_STATE_CLOSED
	return k.setReveal(ctx, v)
}

// remove deletes a finished round's commitments and reveals. The round stays
// as a receipt.
func (k *Keeper) remove(ctx sdk.Context, r *types.Round, limit uint32) (handled uint32, err error) {
	if r.Removed == r.Commitments {
		return 0, errorsmod.Wrapf(pledgeway.ErrState, "round %s is over and has nothing left", roundName(*r))
	}
	round := collections.Join(r.Market, r.Number)
	for ; handled < limit && r.Removed < r.Commitments; handled++ {
		r.Removed++
		key := collections.Join(round, r.Removed)
		if err := k.removeReveal(ctx, key); err != nil {
			return handled, err
		}
		c, err := k.Commitments.Get(ctx, key)
		if err != nil {
			return handled, err
		}
		if err := errors.Join(
			k.Commitments.Remove(ctx, key), k.ByHash.Remove(ctx, collections.Join(round, collections.Join(c.Committer, c.Hash))),
		); err != nil {
			return handled, err
		}
	}
	if r.Removed == r.Commitments {
		emit(ctx, types.EventRoundRemoved, roundName(*r), attribute(types.AttributeCommitments, number(r.Commitments)))
	}
	return handled, nil
}

func (k *Keeper) removeReveal(ctx sdk.Context, key entryKey) error {
	v, found, err := market.Lookup(ctx, k.Reveals, key)
	if err != nil || !found {
		return err
	}
	if v.State == types.RevealState_REVEAL_STATE_LOADED {
		if err := k.close(ctx, key); err != nil {
			return err
		}
	}
	return errors.Join(k.Waiting.Remove(ctx, waitingKeyOf(v)), k.ByIntent.Remove(ctx, v.IntentId), k.Reveals.Remove(ctx, key))
}
