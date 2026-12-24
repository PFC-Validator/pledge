package keeper_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

const (
	open      = types.OrderState_ORDER_STATE_OPEN
	suspended = types.OrderState_ORDER_STATE_SUSPENDED
	filled    = types.OrderState_ORDER_STATE_FILLED
	cancelled = types.OrderState_ORDER_STATE_CANCELLED
)

func TestBatchSettlesAtOnePrice(t *testing.T) {
	f := newFixture(t)
	b := f.buy(alice, 10, 110)
	s := f.sell(bob, 4, 90)
	f.refused(pledgeway.ErrState, func() error { _, err := f.settle(1); return err })
	f.block()
	preview, err := f.query.Preview(f.ctx.WithBlockHeight(f.ctx.BlockHeight()-1), &types.QueryPreviewRequest{Market: venue})
	require.NoError(t, err)
	res, err := f.settle(1)
	require.NoError(t, err)
	require.Equal(t, preview.Digest, res.Batch.Digest)
	// The buyer has lots left over at 110, so nothing below that is fair to
	// it, and the seller's limit is lower.
	require.EqualValues(t, 110, res.Batch.Price)
	require.EqualValues(t, 4, res.Batch.Lots)
	require.Len(t, res.Fills, 2)

	const cost = 4 * 110 * tick
	require.EqualValues(t, 1_000_000_000-cost-cost/1000, f.has(alice, usd))
	require.EqualValues(t, 1_000_000_000+4*lot, f.has(alice, luna))
	require.EqualValues(t, 1_000_000_000+cost, f.has(bob, usd))
	require.EqualValues(t, 1_000_000_000-4*lot-4, f.has(bob, luna))
	require.EqualValues(t, cost/1000, f.balance(community(), usd))
	require.EqualValues(t, 4, f.balance(community(), luna))
	require.Equal(t, open, f.get(b).State)
	require.EqualValues(t, 4, f.get(b).Filled)
	require.Equal(t, filled, f.get(s).State)
	require.Zero(t, f.reserved(bob, luna))
	f.sound()

	// The same call again gives the receipt, also after a restart.
	f.restart()
	before := f.dump()
	again, err := f.settle(1)
	require.NoError(t, err)
	require.True(t, again.Existing)
	require.Equal(t, res.Batch, again.Batch)
	require.ElementsMatch(t, res.Fills, again.Fills)
	require.Equal(t, before, f.dump())
}

func TestPriceImprovementGoesBack(t *testing.T) {
	f := newFixture(t)
	b := f.buy(alice, 10, 200)
	f.sell(bob, 10, 100)
	f.sell(bob, 10, 120)
	f.block()
	res, err := f.settle(1)
	require.NoError(t, err)
	require.EqualValues(t, 110, res.Batch.Price)
	require.Equal(t, filled, f.get(b).State)
	require.Zero(t, f.reserved(alice, usd))
	require.EqualValues(t, 1_000_000_000-11_000-11, f.has(alice, usd))
	f.sound()
}

func TestPriceAndTimePriority(t *testing.T) {
	f := newFixture(t)
	early := f.buy(alice, 5, 100)
	late := f.buy(carol, 5, 100)
	better := f.buy(bob, 3, 101)
	f.sell(bob, 6, 100)
	f.block()
	_, err := f.settle(1)
	require.NoError(t, err)
	require.EqualValues(t, 3, f.get(better).Filled)
	require.EqualValues(t, 3, f.get(early).Filled)
	require.Zero(t, f.get(late).Filled)
	f.sound()
}

// MX5: ten units and a fill for four, in both orders.
func TestCancelAndFillOrdering(t *testing.T) {
	t.Run("cancel first", func(t *testing.T) {
		f := newFixture(t)
		id := f.sell(alice, 10, 100)
		f.buy(bob, 4, 100)
		f.block()
		res, err := f.cancel(alice, id)
		require.NoError(t, err)
		require.EqualValues(t, 10*lot+10, res.Released.Int64())
		f.refused(pledgeway.ErrState, func() error { _, err := f.settle(1); return err })
		require.Zero(t, f.get(id).Filled)
		require.Zero(t, f.reserved(alice, luna))
		f.sound()
	})
	t.Run("fill first", func(t *testing.T) {
		f := newFixture(t)
		id := f.sell(alice, 10, 100)
		f.buy(bob, 4, 100)
		f.block()
		_, err := f.settle(1)
		require.NoError(t, err)
		res, err := f.cancel(alice, id)
		require.NoError(t, err)
		require.EqualValues(t, 6*lot+6, res.Released.Int64())
		o := f.get(id)
		require.Equal(t, cancelled, o.State)
		require.EqualValues(t, 4, o.Filled)
		require.Zero(t, f.reserved(alice, luna))
		fills, err := f.query.OrderFills(f.ctx, &types.QueryOrderFillsRequest{OrderId: id})
		require.NoError(t, err)
		require.Len(t, fills.Fills, 1)
		f.refused(nil, func() error { _, err := f.cancel(alice, id); return err })
		f.sound()
	})
	t.Run("cancel before arrival", func(t *testing.T) {
		f := newFixture(t)
		p, most := f.order(alice, types.Side_SIDE_SELL, 10, 100, 0)
		doc := f.doc(alice, orderType, most, &p)
		_, id, err := doc.SigningBytes()
		require.NoError(t, err)
		// Someone else's mark does nothing.
		_, err = f.cancel(bob, id)
		require.NoError(t, err)
		res, err := f.cancel(alice, id)
		require.NoError(t, err)
		require.True(t, res.BeforeArrival)
		f.restart()
		f.refused(pledgeway.ErrState, func() error { _, err := f.submit(alice, doc); return err })
	})
}

func TestCancelNeedsThePrincipal(t *testing.T) {
	f := newFixture(t)
	id := f.sell(alice, 10, 100)
	f.refused(pledgeway.ErrUnauthorized, func() error { _, err := f.cancel(bob, id); return err })
}

// MX6: a failed transfer or fee leaves everything as it was.
func TestFailureRollsEverythingBack(t *testing.T) {
	for name, failing := range map[string]string{"transfer": alice.Addr, "payment": bob.Addr, "fee": community(), "clearing": types.ClearingAddress().String()} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.buy(alice, 10, 100)
			f.sell(bob, 10, 100)
			f.block()
			f.failTo(failing)
			err := f.refused(errTransfer, func() error { _, err := f.settle(1); return err })
			require.False(t, pledgeway.IsTerminal(err))
			f.bank.Fail = nil
			res, err := f.settle(1)
			require.NoError(t, err)
			require.EqualValues(t, 10, res.Batch.Lots)
			f.sound()
		})
	}
}

func TestDisabledDenomBlamesNoOrder(t *testing.T) {
	f := newFixture(t)
	f.buy(alice, 10, 100)
	f.sell(bob, 10, 100)
	f.block()
	f.bank.Disabled[usd] = true
	f.refused(nil, func() error { _, err := f.settle(1); return err })
}

func TestFailingOrderDoesNotHoldUpTheMarket(t *testing.T) {
	f := newFixture(t)
	bad := f.buy(carol, 10, 120)
	good := f.buy(alice, 10, 100)
	f.sell(bob, 10, 100)
	f.block()
	f.failTo(carol.Addr)
	res, err := f.settle(1)
	require.NoError(t, err)
	require.Equal(t, []string{bad}, res.Suspended)
	require.Equal(t, suspended, f.get(bad).State)
	require.Equal(t, types.ReasonSettlementFails, f.get(bad).Reason)
	require.EqualValues(t, 10, f.get(good).Filled)
	require.EqualValues(t, 1_000_000_000, f.has(carol, usd))
	f.sound()
	f.restart()

	// The principal can put it back, behind the others.
	f.refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.msg.ResumeOrder(f.ctx, &types.MsgResumeOrder{Principal: alice.Addr, OrderId: bad})
		return err
	})
	_, err = f.msg.ResumeOrder(f.ctx, &types.MsgResumeOrder{Principal: carol.Addr, OrderId: bad})
	require.NoError(t, err)
	f.sell(bob, 10, 100)
	f.block()
	_, err = f.settle(2)
	require.NoError(t, err)
	require.Equal(t, filled, f.get(bad).State)
	f.sound()
}

func TestManyFailingOrdersAreClearedAway(t *testing.T) {
	f := newFixture(t)
	for range 6 {
		f.buy(carol, 1, 120)
	}
	f.sell(bob, 10, 100)
	f.block()
	f.failTo(carol.Addr)
	res, err := f.settle(1)
	require.NoError(t, err)
	require.Len(t, res.Suspended, 5)
	require.Zero(t, res.Batch.Lots)
	require.Zero(t, res.Batch.Number)
	f.sound()
	f.buy(alice, 1, 100)
	f.block()
	res, err = f.settle(1)
	require.NoError(t, err)
	require.Len(t, res.Suspended, 1)
	require.EqualValues(t, 1, res.Batch.Lots)
	f.sound()
}

func TestOrdersThatCannotSettleLeaveTheBook(t *testing.T) {
	f := newFixture(t)
	old := f.buy(alice, 10, 100)
	f.setFee(20)
	f.sell(bob, 10, 100)
	f.block()
	res, err := f.settle(1)
	require.NoError(t, err)
	require.Zero(t, res.Batch.Lots)
	require.Equal(t, []string{old}, res.Suspended)
	require.Equal(t, types.ReasonFeeChanged, f.get(old).Reason)
	f.refused(pledgeway.ErrState, func() error {
		_, err := f.msg.ResumeOrder(f.ctx, &types.MsgResumeOrder{Principal: alice.Addr, OrderId: old})
		return err
	})
	_, err = f.cancel(alice, old)
	require.NoError(t, err)
	require.Zero(t, f.reserved(alice, usd))

	late := f.buy(alice, 10, 100)
	f.ctx = f.ctx.WithBlockHeight(10_000)
	res, err = f.settle(1)
	require.NoError(t, err)
	require.Len(t, res.Suspended, 2)
	require.Equal(t, types.ReasonExpired, f.get(late).Reason)
	require.NoError(t, f.intents.Expire(f.ctx, late))
	require.Equal(t, types.OrderState_ORDER_STATE_EXPIRED, f.get(late).State)
	f.sound()
	f.restart()
}

func TestSolverBindsTheResult(t *testing.T) {
	f := newFixture(t)
	f.buy(alice, 10, 100)
	first := f.sell(bob, 10, 90)
	preview, err := f.query.Preview(f.ctx, &types.QueryPreviewRequest{Market: venue})
	require.NoError(t, err)
	f.block()
	settle := func() error {
		_, err := f.msg.SettleBatch(f.ctx, &types.MsgSettleBatch{Executor: solver.Addr, Market: venue, Number: 1, Digest: preview.Digest})
		return err
	}
	_, err = f.cancel(bob, first)
	require.NoError(t, err)
	f.sell(bob, 10, 90)
	f.block()
	require.True(t, pledgeway.IsTerminal(f.refused(pledgeway.ErrConflict, settle)), "a stale proposal can never be right again")
	preview, err = f.query.Preview(f.ctx, &types.QueryPreviewRequest{Market: venue})
	require.NoError(t, err)
	require.NoError(t, settle())
	require.NoError(t, settle())
	preview.Digest = pledgeway.Hash([]byte("other"))
	require.True(t, pledgeway.IsTerminal(f.refused(pledgeway.ErrConflict, settle)))
}

func TestBatchNumbersAndPauses(t *testing.T) {
	f := newFixture(t)
	f.market("desk/slow", 2, 10)
	f.buy(alice, 10, 100)
	f.sell(bob, 5, 100)
	f.block()
	f.refused(pledgeway.ErrState, func() error { _, err := f.settle(0); return err })
	f.refused(pledgeway.ErrState, func() error { _, err := f.settle(2); return err })
	pause := func(paused bool) {
		_, err := f.msg.PauseMarket(f.ctx, &types.MsgPauseMarket{Owner: desk.Addr, Market: venue, Paused: paused})
		require.NoError(t, err)
	}
	f.refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.msg.PauseMarket(f.ctx, &types.MsgPauseMarket{Owner: alice.Addr, Market: venue, Paused: true})
		return err
	})
	pause(true)
	f.refused(pledgeway.ErrHeld, func() error { _, err := f.settle(1); return err })
	pause(false)
	_, err := f.settle(1)
	require.NoError(t, err)
	f.sell(bob, 5, 100)
	f.refused(pledgeway.ErrState, func() error { _, err := f.settle(2); return err })
	f.block()
	_, err = f.settle(2)
	require.NoError(t, err)
}

// Nobody can fill an order outside a batch, where nothing would be paid for
// what it gives.
func TestOrdersAreFilledOnlyByBatches(t *testing.T) {
	f := newFixture(t)
	id := f.buy(alice, 10, 100)
	for _, n := range []int64{1, 10_010} {
		err := f.refused(pledgeway.ErrNotAllowed, func() error {
			_, _, err := f.intents.Fill(f.ctx, solver.Addr, intents.FillCommand{IntentId: id, FillId: "batch-1", Quantity: sdkmath.NewInt(n)})
			return err
		})
		require.True(t, pledgeway.IsTerminal(err))
	}
}

func TestReservationIsHeldWhileTheOrderIsOpen(t *testing.T) {
	f := newFixture(t)
	p, most := f.order(alice, types.Side_SIDE_BUY, 10, 100, 0)
	_, err := f.submit(alice, f.doc(alice, orderType, most, &p))
	require.NoError(t, err)
	f.refused(pledgeway.ErrState, func() error {
		_, err := f.funds.Release(f.ctx, &collateral.MsgRelease{Owner: alice.Addr, Reservation: p.Reservation})
		return err
	})
	// The same funds cannot back a second order.
	f.refused(pledgeway.ErrConflict, func() error { _, err := f.submit(alice, f.doc(alice, orderType, most, &p)); return err })
}

func TestOrderRefusals(t *testing.T) {
	f := newFixture(t)
	for name, change := range map[string]func(*types.OrderPayload, *intents.IntentDoc){
		"side":             func(p *types.OrderPayload, _ *intents.IntentDoc) { p.Side = 0 },
		"no lots":          func(p *types.OrderPayload, _ *intents.IntentDoc) { p.Lots = 0 },
		"no price":         func(p *types.OrderPayload, _ *intents.IntentDoc) { p.Price = 0 },
		"minimum":          func(p *types.OrderPayload, _ *intents.IntentDoc) { p.MinLots = 11 },
		"market":           func(p *types.OrderPayload, _ *intents.IntentDoc) { p.Market = "desk/none" },
		"fee rate":         func(p *types.OrderPayload, _ *intents.IntentDoc) { p.Fee.Bps = 9 },
		"fee revision":     func(p *types.OrderPayload, _ *intents.IntentDoc) { p.Fee.Revision++ },
		"beneficiary":      func(p *types.OrderPayload, _ *intents.IntentDoc) { p.Beneficiary = types.ClearingAddress().String() },
		"vault":            func(p *types.OrderPayload, _ *intents.IntentDoc) { p.Vault = "bob/funds" },
		"reservation":      func(p *types.OrderPayload, _ *intents.IntentDoc) { p.Reservation = "alice/none" },
		"too little":       func(_ *types.OrderPayload, d *intents.IntentDoc) { d.Quantity = d.Quantity.SubRaw(1) },
		"too much":         func(_ *types.OrderPayload, d *intents.IntentDoc) { d.Quantity = d.Quantity.AddRaw(1) },
		"denom":            func(_ *types.OrderPayload, d *intents.IntentDoc) { d.Denom = luna },
		"executors":        func(_ *types.OrderPayload, d *intents.IntentDoc) { d.Executors = []string{solver.Addr} },
		"later":            func(_ *types.OrderPayload, d *intents.IntentDoc) { d.NotBeforeUnixTime = 1_900 },
		"outlives reserve": func(_ *types.OrderPayload, d *intents.IntentDoc) { d.Deadline = pledgeway.Deadline{Height: 100_001} },
		"unlimited":        func(_ *types.OrderPayload, d *intents.IntentDoc) { d.Deadline = pledgeway.Deadline{UnixTime: 5_000} },
		"exact type": func(_ *types.OrderPayload, d *intents.IntentDoc) {
			d.Type, d.SchemaHash = takeType, pledgeway.Hash([]byte(takeType))
		},
		"unknown field": func(_ *types.OrderPayload, d *intents.IntentDoc) { d.Payload = append(d.Payload, 0xf8, 1, 1) },
	} {
		t.Run(name, func(t *testing.T) {
			p, most := f.order(alice, types.Side_SIDE_BUY, 10, 100, 0)
			doc := f.doc(alice, orderType, most, &p)
			change(&p, &doc)
			if name != "unknown field" {
				b, err := p.Marshal()
				require.NoError(t, err)
				doc.Payload = b
			}
			f.refused(nil, func() error { _, err := f.submit(alice, doc); return err })
		})
	}
	t.Run("another's vault", func(t *testing.T) {
		p, most := f.order(alice, types.Side_SIDE_BUY, 10, 100, 0)
		f.refused(pledgeway.ErrUnauthorized, func() error { _, err := f.submit(bob, f.doc(bob, orderType, most, &p)); return err })
	})
	t.Run("blocked beneficiary", func(t *testing.T) {
		f.bank.Blocked[wallet.Addr] = true
		p, most := f.order(alice, types.Side_SIDE_BUY, 10, 100, 0)
		p.Beneficiary = wallet.Addr
		f.refused(nil, func() error { _, err := f.submit(alice, f.doc(alice, orderType, most, &p)); return err })
	})
}

func TestSendHookCannotReenter(t *testing.T) {
	f := newFixture(t)
	id := f.buy(alice, 10, 100)
	f.sell(bob, 10, 100)
	other := f.sell(bob, 10, 300)
	p, most := f.order(carol, types.Side_SIDE_SELL, 1, 100, 0)
	doc := f.doc(carol, orderType, most, &p)
	f.block()
	calls := 0
	f.bank.Hook = func(ctx sdk.Context, _, _ string, _ sdk.Coin) {
		calls++
		hook := *f
		hook.ctx = ctx
		_, err := hook.settle(1)
		require.Error(t, err)
		_, err = hook.cancel(alice, id)
		require.Error(t, err)
		_, err = hook.cancel(bob, other)
		require.Error(t, err)
		_, err = hook.submit(carol, doc)
		require.Error(t, err)
	}
	_, err := f.settle(1)
	require.NoError(t, err)
	require.Positive(t, calls)
	f.bank.Hook = nil
	require.Equal(t, open, f.get(other).State)
	f.sound()
}

func TestTaxedTransferIsRefused(t *testing.T) {
	f := newFixture(t)
	f.buy(alice, 10, 100)
	f.sell(bob, 10, 100)
	f.block()
	f.bank.Tax[usd] = 1
	f.refused(nil, func() error { _, err := f.settle(1); return err })
}

func TestCoinsSentToTheClearingAccountDoNoHarm(t *testing.T) {
	f := newFixture(t)
	clearing := types.ClearingAddress().String()
	f.bank.Give(f.ctx, clearing, sdk.NewInt64Coin(usd, 7))
	f.buy(alice, 10, 100)
	f.sell(bob, 10, 100)
	f.block()
	_, err := f.settle(1)
	require.NoError(t, err)
	require.EqualValues(t, 7, f.balance(clearing, usd))
}

func TestQueuedSettlement(t *testing.T) {
	f := newFixture(t)
	f.buy(alice, 10, 100)
	f.sell(bob, 10, 100)
	f.block()
	h := f.k.CommandHandler()
	body, err := (&types.SettleCommand{Market: venue, Number: 1}).Marshal()
	require.NoError(t, err)
	require.NoError(t, h.Validate(f.ctx, 1, body))
	require.Error(t, h.Validate(f.ctx, 1, append(body, 0xf8, 1, 1)))
	first, err := h.Handle(f.ctx, expected.CommandRequest{Executor: solver.Addr, Body: body})
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.NotEmpty(t, first[0].TxHash)
	first[0].TxHash = ""
	f.restart()
	h = f.k.CommandHandler()
	before := f.dump()
	f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + 5)
	again, err := h.Handle(f.ctx, expected.CommandRequest{Executor: carol.Addr, Body: body})
	require.NoError(t, err)
	require.Equal(t, first, again)
	require.Equal(t, before, f.dump())
}

func (f *fixture) limitBatch(orders uint32) {
	f.Helper()
	params, err := f.k.Params.Get(f.ctx)
	require.NoError(f, err)
	params.MaxBatchOrders = orders
	require.NoError(f, f.k.Params.Set(f.ctx, params))
}

// Orders that cannot take part leave the places in a batch to the others.
func TestIneligibleOrdersTakeNoPlaces(t *testing.T) {
	const limit = 2
	t.Run("new", func(t *testing.T) {
		f := newFixture(t)
		f.limitBatch(limit)
		f.buy(alice, 10, 100)
		f.sell(bob, 10, 100)
		f.block()
		// More than a batch may read, too.
		for range limit*types.ReadFactor + 1 {
			f.buy(carol, 1, 101)
			f.sell(carol, 1, 99)
		}
		res, err := f.settle(1)
		require.NoError(t, err)
		require.EqualValues(t, 10, res.Batch.Lots)
		require.Empty(t, res.Suspended)
		f.sound()
	})
	t.Run("expired", func(t *testing.T) {
		f := newFixture(t)
		f.limitBatch(limit)
		for range limit * 2 {
			p, most := f.order(carol, types.Side_SIDE_BUY, 1, 101, 0)
			doc := f.doc(carol, orderType, most, &p)
			doc.Deadline = pledgeway.Deadline{Height: f.ctx.BlockHeight() + 1}
			_, err := f.submit(carol, doc)
			require.NoError(t, err)
		}
		f.buy(alice, 10, 100)
		f.sell(bob, 10, 100)
		f.block()
		res, err := f.settle(1)
		require.NoError(t, err)
		require.EqualValues(t, 10, res.Batch.Lots)
		require.Len(t, res.Suspended, limit, "the work of one batch is bounded")
		f.sound()
	})
	t.Run("minimum not met", func(t *testing.T) {
		f := newFixture(t)
		f.limitBatch(limit)
		var waiting []string
		for range limit * 2 {
			waiting = append(waiting, f.place(carol, types.Side_SIDE_BUY, 11, 101, 11))
		}
		f.buy(alice, 10, 100)
		f.sell(bob, 10, 100)
		f.block()
		res, err := f.settle(1)
		require.NoError(t, err)
		require.EqualValues(t, 10, res.Batch.Lots)
		require.Empty(t, res.Suspended)
		for _, id := range waiting {
			require.Equal(t, open, f.get(id).State)
		}
		f.sound()
	})
}

// Even more of them than a batch may read cannot stop a market for good.
func TestHiddenBookComesBack(t *testing.T) {
	f := newFixture(t)
	f.limitBatch(2)
	for range 2*types.ReadFactor + 3 {
		f.place(carol, types.Side_SIDE_BUY, 11, 101, 11)
	}
	f.buy(alice, 10, 100)
	f.sell(bob, 10, 100)
	f.block()
	suspended := 0
	for range 3 {
		res, err := f.settle(1)
		require.NoError(t, err)
		suspended += len(res.Suspended)
		for _, id := range res.Suspended {
			require.Equal(t, types.ReasonMinimumNotMet, f.get(id).Reason)
		}
		if res.Batch.Lots > 0 {
			require.EqualValues(t, 10, res.Batch.Lots)
			require.Equal(t, 4, suspended)
			f.sound()
			f.restart()
			return
		}
	}
	t.Fatal("the orders below never traded")
}

// Someone who trades tiny lots with themselves at the best price fills every
// batch. The owner can raise the smallest order, which clears them away.
func TestOwnerClearsTinyOrders(t *testing.T) {
	f := newFixture(t)
	f.limitBatch(2)
	var tiny []string
	for range 6 {
		tiny = append(tiny, f.buy(carol, 1, 101), f.sell(carol, 1, 99))
	}
	f.buy(alice, 10, 100)
	f.sell(bob, 10, 100)
	f.block()
	res, err := f.settle(1)
	require.NoError(t, err)
	require.EqualValues(t, 2, res.Batch.Lots)

	set := func(owner account, lots uint64) error {
		_, err := f.msg.SetMinLots(f.ctx, &types.MsgSetMinLots{Owner: owner.Addr, Market: venue, MinLots: lots})
		return err
	}
	f.refused(pledgeway.ErrUnauthorized, func() error { return set(carol, 5) })
	f.refused(nil, func() error { return set(desk, 0) })
	require.NoError(t, set(desk, 5))
	f.restart()
	f.block()
	res, err = f.settle(2)
	require.NoError(t, err)
	require.EqualValues(t, 10, res.Batch.Lots)
	require.NotEmpty(t, res.Suspended)
	id := res.Suspended[0]
	require.Contains(t, tiny, id)
	require.Equal(t, types.ReasonTooSmall, f.get(id).Reason)
	f.refused(pledgeway.ErrState, func() error {
		_, err := f.msg.ResumeOrder(f.ctx, &types.MsgResumeOrder{Principal: carol.Addr, OrderId: id})
		return err
	})
	p, most := f.order(carol, types.Side_SIDE_BUY, 4, 100, 0)
	doc := f.doc(carol, orderType, most, &p)
	f.refused(nil, func() error { _, err := f.submit(carol, doc); return err })
	_, err = f.cancel(carol, id)
	require.NoError(t, err)
	f.sound()
	f.restart()
}
