package keeper

import (
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// SearchPrice does one bounded step of the search for the one price at which
// the orders up to a sequence trade. It is done when they end or no longer
// cross. The price is zero when nothing trades.
//
// No order has a say in the price before it has paid all that it can cost to the
// clearing account. Whoever does not pay is taken out of the book first, so that
// nothing is left that can fail for want of money once the price is found. The
// caller ends every order that paid with EndCollected.
func (k *Keeper) SearchPrice(ctx sdk.Context, executor, market string, newest uint64, s *types.PriceSearch) (price uint64, done bool, err error) {
	m, b, err := k.closedSet(ctx, executor, market, newest)
	if err != nil {
		return 0, false, err
	}
	// The orders are not to blame while a denom cannot be sent at all.
	if err := k.checkDenoms(ctx, m); err != nil {
		return 0, false, err
	}
	b.executor = executor
	b.bids.from, b.asks.from = s.Buys, s.Sells
	if err := k.readPaid(ctx, m, b, s); err != nil {
		return 0, false, err
	}
	if b.unfinished {
		return 0, false, nil
	}
	step := s.Step(b.bids.entries, b.asks.entries)
	if !b.cut(step.Lots) {
		return step.Price, true, nil
	}
	for _, side := range []struct {
		at      *types.SearchPosition
		reached types.Reached
	}{{&s.Buys, step.Bid}, {&s.Sells, step.Ask}} {
		o, err := k.order(ctx, side.reached.ID)
		if err != nil {
			return 0, false, err
		}
		*side.at = types.SearchPosition{Rank: o.Rank(), Sequence: o.Sequence, Used: o.Left() - side.reached.Left}
	}
	return 0, false, nil
}

// closedSet opens the book for the orders up to a sequence.
func (k *Keeper) closedSet(ctx sdk.Context, executor, market string, newest uint64) (m types.Market, b *book, err error) {
	if _, err := pledgeway.Address("executor", executor); err != nil {
		return m, nil, err
	}
	if m, err = k.market(ctx, market); err != nil {
		return m, nil, err
	}
	if m.Paused {
		return m, nil, errorsmod.Wrapf(pledgeway.ErrHeld, "market %s is paused", m.Id)
	}
	b, err = k.newBook(ctx, min(newest, m.Eligible(ctx.BlockHeight())))
	return m, b, err
}

// Settlement is what one call of SettleAt did.
type Settlement struct {
	*types.MsgSettleBatchResponse
	// More tells that another call may find more to do.
	More bool
}

// SettleAt settles the market's next batch at a price that was found for a
// closed set of orders, out of those that paid and accept it. It does not wait
// for batch_blocks, because all batches of the set are one settlement.
//
// It is for modules that keep others from settling the market in between.
func (k *Keeper) SettleAt(ctx sdk.Context, executor, market string, newest, price uint64) (s Settlement, err error) {
	m, b, err := k.closedSet(ctx, executor, market, newest)
	if err != nil {
		return s, err
	}
	b.price = price
	err = atomic(ctx, func(ctx sdk.Context) error {
		s.MsgSettleBatchResponse, err = k.settleBatch(ctx, m, b, &types.MsgSettleBatch{Executor: executor, Market: market, Number: m.LastBatch + 1})
		return err
	})
	if err != nil {
		return Settlement{}, err
	}
	// An order that waited for its minimum may have come to the front.
	waited := len(b.bids.passed)+len(b.asks.passed) > 0
	s.More = len(s.Suspended) > 0 || s.Batch.Lots > 0 && (waited || b.cut(s.Batch.Lots))
	return s, nil
}
