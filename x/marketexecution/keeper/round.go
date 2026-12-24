package keeper

import (
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// SearchPrice does one bounded step of the search for the one price at which
// the whole book trades. It is done when the book ends or no longer crosses.
// The price is zero when nothing trades.
func (k *Keeper) SearchPrice(ctx sdk.Context, market string, s *types.PriceSearch) (price uint64, done bool, err error) {
	m, err := k.market(ctx, market)
	if err != nil {
		return 0, false, err
	}
	b, err := k.newBook(ctx, m.Eligible(ctx.BlockHeight()))
	if err != nil {
		return 0, false, err
	}
	b.bids.from, b.asks.from = s.Buys, s.Sells
	if err := k.read(ctx, m, b); err != nil {
		return 0, false, err
	}
	step := s.Step(b.bids.entries, b.asks.entries)
	if !b.cut(step.Lots) {
		return step.Price, true, nil
	}
	for _, side := range []struct {
		q       *queue
		at      *types.SearchPosition
		reached types.Reached
	}{{&b.bids, &s.Buys, step.Bid}, {&b.asks, &s.Sells, step.Ask}} {
		if side.reached.ID == "" {
			if len(side.q.entries) == 0 && side.q.last != nil {
				side.at.Skip(side.q.last.K3(), side.q.last.K4())
			}
			continue
		}
		o, err := k.order(ctx, side.reached.ID)
		if err != nil {
			return 0, false, err
		}
		*side.at = types.SearchPosition{Rank: o.Rank(), Sequence: o.Sequence, Used: o.Left() - side.reached.Left}
	}
	return 0, false, nil
}

// Settlement is what one call of SettleAt did.
type Settlement struct {
	*types.MsgSettleBatchResponse
	// More tells that another call may find more to do.
	More bool
	// Failed tells that an order's own transfer failed. It was taken out of the
	// book, and nothing traded.
	Failed bool
}

// SettleAt settles the market's next batch at a price that was found for a
// closed set of orders, out of those that accept it. It does not wait for
// batch_blocks, because all batches of the set are one settlement.
//
// It is for modules that keep others from settling the market in between.
func (k *Keeper) SettleAt(ctx sdk.Context, executor, market string, price uint64) (s Settlement, err error) {
	if _, err := pledgeway.Address("executor", executor); err != nil {
		return s, err
	}
	m, err := k.market(ctx, market)
	if err != nil {
		return s, err
	}
	if m.Paused {
		return s, errorsmod.Wrapf(pledgeway.ErrHeld, "market %s is paused", m.Id)
	}
	b, err := k.newBook(ctx, m.Eligible(ctx.BlockHeight()))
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
	s.Failed = len(s.Suspended) > len(b.removals())
	// An order that waited for its minimum may have come to the front.
	waited := len(b.bids.passed)+len(b.asks.passed) > 0
	s.More = len(s.Suspended) > 0 || s.Batch.Lots > 0 && (waited || b.cut(s.Batch.Lots))
	return s, nil
}
