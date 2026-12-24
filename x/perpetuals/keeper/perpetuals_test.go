package keeper_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"

	intentskeeper "github.com/terra-money/core/v2/x/intents/keeper"
	intents "github.com/terra-money/core/v2/x/intents/types"
	risktypes "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
	"github.com/terra-money/core/v2/x/vaults/vaultstest"
)

func (f *fixture) lots(a account, id string) int64 { return f.position(a, id).Position.Lots }

// pair gives two traders margin and opens a trade between them at 10,000,
// which is 100,000 usd for a lot.
func (f *fixture) pair(long, short account, id string, lots uint64, margin int64) {
	f.t.Helper()
	f.NoError(f.deposit(long, id, margin))
	f.NoError(f.deposit(short, id, margin))
	f.NoError(f.trade(long, short, id, lots, 10_000))
}

func (f *fixture) reasoned(code string, err error) {
	f.t.Helper()
	f.ErrorIs(err, pledgeway.ErrHeld)
	f.Contains(pledgeway.Reasons(err), code)
}

func TestNoMarketIsActiveByDefault(t *testing.T) {
	f := empty(t)
	f.Empty(types.DefaultGenesis().Markets)
	f.Empty(f.export().Markets)
	res := f.create(mkt, idx, config())
	f.Equal(types.Lifecycle_LIFECYCLE_INACTIVE, f.market(mkt).Market.Lifecycle)
	f.refused(pledgeway.ErrState, func() error { return f.deposit(alice, mkt, 1_000) })
	p := f.payload(mkt, types.Side_SIDE_BUY, 10_000)
	f.refused(pledgeway.ErrState, func() error { _, err := f.submit(alice, f.doc(alice, p, 1)); return err })

	activate := func(by string, commitment []byte) func() error {
		return func() error {
			_, err := f.msg.ActivateMarket(f.ctx, &types.MsgActivateMarket{Authority: by, Market: mkt, Commitment: commitment})
			return err
		}
	}
	f.refused(pledgeway.ErrUnauthorized, activate(owner, res.Commitment))
	f.refused(pledgeway.ErrConflict, activate(gov, make([]byte, 32)))
	f.reasoned(market.ReasonPriceMissing, f.refused(pledgeway.ErrHeld, activate(gov, res.Commitment)))
	f.quote(10_000)
	f.refused(pledgeway.ErrInsufficient, activate(gov, res.Commitment))
	f.NoError(f.insure(mkt, 1_000))
	f.NoError(activate(gov, res.Commitment)())
	f.Equal(types.Lifecycle_LIFECYCLE_ACTIVE, f.market(mkt).Market.Lifecycle)
	f.refused(pledgeway.ErrState, activate(gov, res.Commitment))
	_, err := f.msg.CreateMarket(f.ctx, &types.MsgCreateMarket{Owner: alice.Addr, Id: "acme/mine", Terms: terms(idx), Config: config()})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
}

// PP1: only what both sides signed is settled, once, and with enough margin.
func TestPP1SignedFills(t *testing.T) {
	f := setup(t)
	f.pair(alice, bob, mkt, 10, 200_000)
	f.EqualValues(10, f.lots(alice, mkt))
	f.EqualValues(-10, f.lots(bob, mkt))
	m := f.market(mkt).Market
	f.EqualValues(10, m.LongLots)
	f.Equal(m.LongLots, m.ShortLots)
	f.EqualValues(199_000, m.Margin.QuoRaw(2).Int64(), "both paid 10 basis points of 1,000,000")

	buy, sell := f.order(alice, mkt, types.Side_SIDE_BUY, 5, 10_010), f.order(bob, mkt, types.Side_SIDE_SELL, 8, 9_990)
	match := types.Match{FillId: "one", Lots: 3, Price: 10_000, BuyOrder: buy, SellOrder: sell}
	first, err := f.settle(mkt, match)
	f.NoError(err)
	before := f.dump()
	again, err := f.settle(mkt, match)
	f.NoError(err)
	f.EqualValues(1, again.Existing)
	f.Equal(first.Fills, again.Fills)
	f.True(slices.Equal(before, f.dump()), "a retry changes nothing")

	try := func(change func(*types.Match)) func() error {
		x := match
		x.FillId = f.op()
		change(&x)
		return func() error { _, err := f.settle(mkt, x); return err }
	}
	f.refused(pledgeway.ErrConflict, try(func(x *types.Match) { x.FillId, x.Lots = "one", 2 }))
	f.refused(nil, try(func(x *types.Match) { x.Lots = 3 }))
	f.refused(pledgeway.ErrNotAllowed, try(func(x *types.Match) { x.Lots, x.Price = 1, 10_011 }))
	f.refused(pledgeway.ErrNotAllowed, try(func(x *types.Match) { x.Lots, x.Price = 1, 9_989 }))
	f.refused(nil, try(func(x *types.Match) { x.Lots, x.BuyOrder, x.SellOrder = 1, sell, buy }))
	f.refused(nil, try(func(x *types.Match) { x.Lots, x.SellOrder = 1, f.order(alice, mkt, types.Side_SIDE_SELL, 1, 9_000) }))
	f.refused(pledgeway.ErrNotFound, try(func(x *types.Match) {
		x.Lots, x.SellOrder = 1, "0000000000000000000000000000000000000000000000000000000000000000"
	}))
	f.refused(pledgeway.ErrLimit, try(func(x *types.Match) { x.Lots = 0 }))
	// All matches of a message settle, or none.
	f.refused(nil, func() error {
		_, err := f.settle(mkt, types.Match{FillId: "ok", Lots: 1, Price: 10_000, BuyOrder: buy, SellOrder: sell}, types.Match{FillId: "bad", Lots: 9, Price: 10_000, BuyOrder: buy, SellOrder: sell})
		return err
	})
	// An order cannot be filled past its settlement.
	f.refused(pledgeway.ErrNotAllowed, func() error {
		_, err := intentskeeper.NewMsgServerImpl(f.intents).Fill(f.ctx, &intents.MsgFill{Executor: matcher, IntentId: buy, FillId: "x", Quantity: n(1)})
		return err
	})
	// A matcher that the trader did not name.
	doc := f.doc(alice, f.payload(mkt, types.Side_SIDE_BUY, 10_000), 1)
	doc.Executors = []string{keep}
	named, err := f.submit(alice, doc)
	f.NoError(err)
	f.refused(nil, try(func(x *types.Match) { x.Lots, x.BuyOrder = 1, named }))

	// Reduce-only never opens or turns a position.
	f.refused(pledgeway.ErrNotAllowed, try(func(x *types.Match) { x.Lots, x.BuyOrder = 1, f.reduceOnly(alice, mkt, types.Side_SIDE_BUY, 1, 10_000) }))
	f.NoError(f.deposit(carol, mkt, 1_000_000))
	turn := f.reduceOnly(alice, mkt, types.Side_SIDE_SELL, 14, 10_000)
	taker := f.order(carol, mkt, types.Side_SIDE_BUY, 14, 10_000)
	f.refused(pledgeway.ErrNotAllowed, try(func(x *types.Match) { x.Lots, x.BuyOrder, x.SellOrder = 14, taker, turn }))
	f.NoError(try(func(x *types.Match) { x.Lots, x.BuyOrder, x.SellOrder = 13, taker, turn })())
	f.Zero(f.lots(alice, mkt))

	// Margin: a trade that lacks it, and a withdrawal that would break it.
	f.refused(pledgeway.ErrInsufficient, func() error { return f.trade(carol, bob, mkt, 100, 10_000) })
	free := f.position(carol, mkt).Withdrawable.Int64()
	f.refused(pledgeway.ErrInsufficient, func() error { _, err := f.withdraw(carol, mkt, free+1); return err })
	_, err = f.withdraw(carol, mkt, free)
	f.NoError(err)
	f.Zero(f.position(carol, mkt).Withdrawable.Int64())
	c := config()
	c.MaxPositionLots, c.MaxOpenLots = 2, 3
	f.open(mkt2, idx2, c, 1_000)
	f.pair(alice, bob, mkt2, 2, 200_000)
	f.refused(pledgeway.ErrLimit, func() error { return f.trade(alice, carol, mkt2, 1, 10_000) })
	f.NoError(f.deposit(carol, mkt2, 200_000))
	f.NoError(f.deposit(dave, mkt2, 200_000))
	f.NoError(f.trade(carol, dave, mkt2, 1, 10_000))
	f.refused(pledgeway.ErrLimit, func() error { return f.trade(carol, dave, mkt2, 1, 10_000) })
	f.sound()
}

func TestCancelOrder(t *testing.T) {
	f := setup(t)
	f.pair(alice, bob, mkt, 1, 200_000)
	cancel := func(a account, id string) (*types.MsgCancelOrderResponse, error) {
		return f.msg.CancelOrder(f.ctx, &types.MsgCancelOrder{Trader: a.Addr, OrderId: id})
	}
	buy := f.order(alice, mkt, types.Side_SIDE_BUY, 5, 10_000)
	sell := f.order(bob, mkt, types.Side_SIDE_SELL, 5, 10_000)
	f.refused(nil, func() error { _, err := cancel(bob, buy); return err })
	// It works without a price, without a permission and in a halted scope.
	f.risk.Trip(t, f.ctx, scopeOf(mkt), risktypes.State_STATE_HALTED)
	f.policy.Refuse[pledgeway.ChainScope] = pledgeway.ErrNotAllowed
	f.advance(10_000)
	res, err := cancel(alice, buy)
	f.NoError(err)
	f.EqualValues(5, res.Lots)
	f.NoError(f.deposit(alice, mkt, 1), "and so does a deposit")
	delete(f.policy.Refuse, pledgeway.ChainScope)
	f.refused(nil, func() error {
		_, err := f.settle(mkt, types.Match{FillId: "x", Lots: 1, Price: 10_000, BuyOrder: buy, SellOrder: sell})
		return err
	})

	// An order that was cancelled before it arrived is never accepted.
	doc := f.doc(alice, f.payload(mkt, types.Side_SIDE_BUY, 10_000), 1)
	_, id, err := doc.SigningBytes()
	f.NoError(err)
	res, err = cancel(alice, id)
	f.NoError(err)
	f.True(res.Early)
	f.restart()
	f.refused(pledgeway.ErrState, func() error { _, err := f.submit(alice, doc); return err })
}

// PP2: funding is paid once for each eligible window, and an outage skips
// windows on the record.
func TestPP2Funding(t *testing.T) {
	f := setup(t)
	f.pair(alice, bob, mkt, 10, 300_000)
	f.pair(carol, dave, mkt, 7, 300_000)
	// The last trade is 1 percent above the index. It counts for half of the
	// window, so each long lot pays 0.5 percent of 100,000 less the seconds
	// before it.
	f.NoError(f.trade(alice, bob, mkt, 1, 10_100))
	accrue := func() *types.MsgAccrueFundingResponse {
		res, err := f.msg.AccrueFunding(f.ctx, &types.MsgAccrueFunding{Signer: keep, Market: mkt})
		f.NoError(err)
		return res
	}
	f.advance(3_599)
	f.Zero(accrue().Epoch, "the window is not over")
	f.quote(10_000)
	f.advance(1)
	f.EqualValues(1, accrue().Epoch)
	f.EqualValues(500, accrue().FundingIndex.Int64())
	f.restart()
	f.EqualValues(500, accrue().FundingIndex.Int64(), "a retry pays nothing")
	due := func(a account) int64 { return f.position(a, mkt).OutstandingFunding.Int64() }
	f.EqualValues(11*500, due(alice))
	f.EqualValues(-11*500, due(bob))
	f.EqualValues(7*500, due(carol))
	f.EqualValues(-7*500, due(dave))
	f.Zero(due(alice) + due(bob) + due(carol) + due(dave))
	f.sound()

	// The price stops. The next window waits for its grace time and is skipped,
	// and those after it are one record.
	f.advance(3_600)
	f.EqualValues(1, accrue().Epoch, "the window waits for a price")
	f.NoError(f.deposit(alice, mkt, 5))
	f.advance(601)
	f.EqualValues(2, accrue().Epoch)
	f.restart()
	f.advance(20*3_600 - 1)
	f.EqualValues(21, accrue().Epoch, "the last window waits")
	f.quote(10_000)
	f.advance(0)
	f.EqualValues(22, accrue().Epoch, "and is paid when a price arrives in time")
	f.advance(2_000)
	f.quote(10_000)
	f.NoError(f.trade(alice, bob, mkt, 1, 9_900))
	f.advance(1_000)
	f.quote(10_000)
	f.EqualValues(23, accrue().Epoch)
	res, err := f.qry.FundingEpochs(f.ctx, &types.QueryFundingEpochsRequest{Market: mkt})
	f.NoError(err)
	f.Len(res.Epochs, 5)
	for i, want := range []struct {
		first, last uint64
		reason      string
		pays        bool
	}{{1, 1, "", true}, {2, 2, market.ReasonPriceStale, false}, {3, 21, types.ReasonWindowMissed, false}, {22, 22, "", false}, {23, 23, "", true}} {
		e := res.Epochs[i]
		f.Equal(want.first, e.First)
		f.Equal(want.last, e.Last)
		f.Equal(want.reason, e.Reason)
		f.Equal(want.pays, !e.Payment.IsZero())
	}
	f.True(res.Epochs[4].Payment.IsNegative(), "below the index the shorts pay")
	f.sound()
}

// PP3: a gap takes a position beyond its margin. The insurance pays what it
// has, the rest is on the record, the market ends, and nothing else pays.
func TestPP3GapThroughEquity(t *testing.T) {
	f := empty(t)
	c := config()
	f.open(mkt, idx, c, 30_000)
	f.open(mkt2, idx2, c, 50_000)
	vault := vaultstest.NewAccount("receivables").Addr
	f.NoError(f.bank.SendCoins(f.ctx, markettest.Addr(owner), markettest.Addr(vault), sdkCoins(777)))
	f.pair(carol, dave, mkt2, 10, 200_000)
	f.pair(alice, bob, mkt, 10, 151_000)
	f.pair(carol, dave, mkt, 5, 400_500)
	other := f.market(mkt2)

	// Alice has 150,000 for 1,000,000 and loses 200,000.
	f.quote(8_000)
	f.EqualValues(-50_000, f.position(alice, mkt).Equity.Int64())
	l, err := f.liquidate(alice, dave, mkt, 10, 8_000)
	f.NoError(err)
	f.EqualValues(-200_000, l.Realized.Int64())
	f.EqualValues(50_000, l.Shortfall.Int64())
	f.EqualValues(30_000, l.InsuranceDraw.Int64())
	f.EqualValues(20_000, l.Deficit.Int64())
	f.Zero(l.InsuranceFee.Int64() + l.LiquidatorFee.Int64())
	m := f.market(mkt).Market
	f.Equal(types.Lifecycle_LIFECYCLE_SETTLEMENT_ONLY, m.Lifecycle)
	f.Equal(types.ReasonDeficit, m.Reason)
	f.EqualValues(20_000, m.Deficit.Int64())
	f.Zero(m.Insurance.Int64())
	f.sound()

	// Nobody trades, and nobody leaves before the others.
	f.refused(pledgeway.ErrState, func() error { return f.settleAny(bob, carol) })
	f.refused(pledgeway.ErrState, func() error { _, err := f.withdraw(bob, mkt, 0); return err })
	f.restart()

	// The first price that was observed after the end is final.
	f.advance(5)
	f.Equal(types.Lifecycle_LIFECYCLE_SETTLEMENT_ONLY, f.market(mkt).Market.Lifecycle, "the old price is from before the end")
	f.quote(8_000)
	f.advance(5)
	m = f.market(mkt).Market
	f.Equal(types.Lifecycle_LIFECYCLE_SETTLED, m.Lifecycle)
	f.EqualValues(8_000, m.FinalPrice.Price)
	f.EqualValues(20_000, m.SettledClaims.Sub(m.SettledPool).Int64())
	f.quote(9_999)
	f.advance(5)
	f.EqualValues(8_000, f.market(mkt).Market.FinalPrice.Price)

	paid, claims := int64(0), int64(0)
	for _, a := range []account{bob, carol, dave} {
		p := f.position(a, mkt).Position
		want := p.Margin.Add(p.Claim.Mul(m.SettledPool).Quo(m.SettledClaims)).Int64()
		got, err := f.withdraw(a, mkt, 0)
		f.NoError(err)
		f.Equal(want, got)
		f.refused(nil, func() error { _, err := f.withdraw(a, mkt, 0); return err })
		paid, claims = paid+got-p.Margin.Int64(), claims+p.Claim.Int64()
		f.restart()
	}
	m = f.market(mkt).Market
	f.EqualValues(claims-20_000, paid+m.Dust.Int64())
	f.Equal(m.Dust.Int64(), f.market(mkt).Held.Int64(), "only the dust of the rounding is left")

	f.EqualValues(777, f.balance(vault))
	f.Equal(other.Held, f.market(mkt2).Held)
	f.quoteOf(idx2, 10_000)
	f.NoError(f.trade(dave, carol, mkt2, 10, 10_000), "the other market goes on")
	f.sound()
}

// settleAny tries a trade between orders that were signed for the version.
func (f *fixture) settleAny(a, b account) error {
	_, err := f.settle(mkt, types.Match{FillId: f.op(), Lots: 1, Price: 8_000, BuyOrder: a.Addr, SellOrder: b.Addr})
	return err
}

// TestStalePrices shows that everything that needs a price fails closed, and
// that two traders can still close against each other.
func TestStalePrices(t *testing.T) {
	f := setup(t)
	f.pair(alice, bob, mkt, 10, 150_000)
	f.NoError(f.deposit(carol, mkt, 500_000))
	f.quote(8_900)
	f.True(f.position(alice, mkt).Liquidatable)
	f.advance(61)
	pair := idx + " " + usd
	for _, why := range []struct {
		answer error
		code   string
	}{
		{nil, market.ReasonPriceStale}, {pledgeway.ErrHeld, market.ReasonPriceDisputed}, {pledgeway.ErrNotFound, market.ReasonPriceMissing},
		{errors.New("no answer"), market.ReasonPriceInvalid},
	} {
		f.prices.Errors[pair] = why.answer
		f.Contains(f.market(mkt).Prices.Problems, why.code)
		f.reasoned(why.code, f.refused(pledgeway.ErrHeld, func() error { return f.trade(carol, bob, mkt, 1, 10_000) }))
		f.reasoned(why.code, f.refused(pledgeway.ErrHeld, func() error { _, err := f.liquidate(alice, carol, mkt, 1, 8_900); return err }))
		f.reasoned(why.code, f.refused(pledgeway.ErrHeld, func() error { _, err := f.withdraw(bob, mkt, 1); return err }))
		_, err := f.msg.SettleLoss(f.ctx, &types.MsgSettleLoss{Signer: keep, Market: mkt, Trader: alice.Addr})
		f.reasoned(why.code, err)
		f.NoError(f.deposit(bob, mkt, 1))
	}
	got, err := f.withdraw(carol, mkt, 0)
	f.NoError(err, "margin without a position needs no price")
	f.EqualValues(500_000, got)

	// Closing half of the lots may use half of the margin, and no more.
	f.reasoned(market.ReasonPriceInvalid, f.refused(pledgeway.ErrHeld, func() error { return f.trade(bob, alice, mkt, 5, 8_000) }))
	f.NoError(f.trade(bob, alice, mkt, 5, 9_900))
	f.EqualValues(5, f.lots(alice, mkt))
	f.EqualValues(-5, f.lots(bob, mkt))
	f.NoError(f.trade(bob, alice, mkt, 5, 8_900))
	f.Zero(f.market(mkt).Market.LongLots)
	_, err = f.withdraw(bob, mkt, 0)
	f.NoError(err, "the profit is there, because it was paid")
	f.sound()
}

// TestProfitIsPaidOnlyFromLosses closes a winner against a third trader while
// the loser has realized nothing.
func TestProfitIsPaidOnlyFromLosses(t *testing.T) {
	f := setup(t)
	f.pair(alice, bob, mkt, 10, 200_000)
	f.NoError(f.deposit(carol, mkt, 500_000))
	f.quote(9_500)
	f.NoError(f.trade(bob, carol, mkt, 10, 9_500))
	p := f.position(bob, mkt)
	f.EqualValues(50_000, p.Position.Claim.Int64())
	margin := p.Position.Margin.Int64()
	f.Equal(margin, p.Withdrawable.Int64(), "the claim is no coin")
	f.refused(pledgeway.ErrInsufficient, func() error { _, err := f.withdraw(bob, mkt, margin+1); return err })
	before := f.position(alice, mkt)
	res, err := f.msg.SettleLoss(f.ctx, &types.MsgSettleLoss{Signer: keep, Market: mkt, Trader: alice.Addr})
	f.NoError(err)
	f.EqualValues(50_000, res.Amount.Int64())
	f.Equal(before.Equity, f.position(alice, mkt).Equity)
	f.refused(pledgeway.ErrState, func() error {
		_, err := f.msg.SettleLoss(f.ctx, &types.MsgSettleLoss{Signer: keep, Market: mkt, Trader: alice.Addr})
		return err
	})
	got, err := f.withdraw(bob, mkt, 0)
	f.NoError(err)
	f.Equal(margin+50_000, got)
	f.sound()
}

func TestLiquidation(t *testing.T) {
	f := setup(t)
	f.pair(alice, bob, mkt, 100, 1_100_000)
	f.NoError(f.deposit(carol, mkt, 3_000_000))
	f.refused(pledgeway.ErrState, func() error { _, err := f.liquidate(alice, carol, mkt, 1, 10_000); return err })
	// Alice has 1,090,000 for 100 lots. At 9,350 that leaves 440,000 of
	// 9,350,000, which is less than 5 percent and more than 2.5.
	f.quote(9_350)
	f.refused(pledgeway.ErrLimit, func() error { _, err := f.liquidate(alice, carol, mkt, 26, 9_350); return err })
	f.refused(pledgeway.ErrNotAllowed, func() error { _, err := f.liquidate(alice, carol, mkt, 25, 9_256); return err })
	f.refused(pledgeway.ErrInsufficient, func() error { _, err := f.liquidate(alice, dave, mkt, 25, 9_350); return err })
	before := f.balance(keep)
	l, err := f.liquidate(alice, carol, mkt, 25, 9_350)
	f.NoError(err)
	f.Zero(l.Shortfall.Int64())
	f.EqualValues(23_375, l.InsuranceFee.Add(l.LiquidatorFee).Int64(), "1 percent of 2,337,500")
	f.Equal(l.LiquidatorFee.Int64(), f.balance(keep)-before)
	f.EqualValues(75, f.lots(alice, mkt))
	// Below 2.5 percent all of it can go.
	f.quote(9_000)
	_, err = f.liquidate(alice, carol, mkt, 75, 9_000)
	f.NoError(err)
	f.Equal(types.Lifecycle_LIFECYCLE_ACTIVE, f.market(mkt).Market.Lifecycle)
	f.sound()

	// No more than the limit in one block, whatever the crash.
	params := types.DefaultParams()
	params.MaxBlockLiquidations = 2
	_, err = f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: params})
	f.NoError(err)
	f.advance(1)
	f.NoError(f.deposit(dave, mkt, 50_000_000))
	f.quote(6_300)
	for range 2 {
		_, err = f.liquidate(carol, dave, mkt, 1, 6_300)
		f.NoError(err)
	}
	err = f.refused(pledgeway.ErrLimit, func() error { _, err := f.liquidate(carol, dave, mkt, 1, 6_300); return err })
	f.Contains(pledgeway.Reasons(err), types.ReasonThroughput)
	f.advance(1)
	_, err = f.liquidate(carol, dave, mkt, 1, 6_300)
	f.NoError(err)
	f.sound()
}

// TestUnreliableMark has trades far from the index. The mark stays within its
// bound and nobody can open until a window is close again.
func TestUnreliableMark(t *testing.T) {
	f := setup(t)
	f.pair(alice, bob, mkt, 10, 900_000)
	f.NoError(f.deposit(carol, mkt, 900_000))
	for range 5 {
		f.quote(10_000)
		f.NoError(f.trade(alice, bob, mkt, 1, 10_900))
		f.advance(720)
	}
	f.quote(10_000)
	f.advance(0)
	m := f.market(mkt)
	f.EqualValues(10_500, m.Prices.Mark, "the bound is 5 percent")
	f.EqualValues(10_000, m.Prices.Index)
	f.EqualValues(10_900, m.Prices.Last)
	f.Contains(m.Prices.Problems, types.ReasonMarkUnreliable)
	f.reasoned(types.ReasonMarkUnreliable, f.refused(pledgeway.ErrHeld, func() error { return f.trade(carol, bob, mkt, 1, 10_000) }))
	f.reasoned(types.ReasonMarkUnreliable, f.refused(pledgeway.ErrHeld, func() error { _, err := f.withdraw(alice, mkt, 1); return err }))
	f.NoError(f.trade(bob, alice, mkt, 1, 10_000), "closing goes on")
	f.advance(3_600)
	f.quote(10_000)
	f.advance(0)
	m = f.market(mkt)
	f.Equal([]string{types.ReasonNoRecentTrade}, m.Prices.Problems, "no depth is not the same as no price")
	f.EqualValues(m.Prices.Index, m.Prices.Mark)
	f.NoError(f.trade(carol, bob, mkt, 1, 10_000))
	f.sound()
}

// TestFees takes exactly the governed 10 basis points of what an order trades,
// however it is split, and nothing at a rate that was not signed.
func TestFees(t *testing.T) {
	f := setup(t)
	f.EqualValues(10, f.market(mkt).Fee.Bps)
	f.NoError(f.deposit(alice, mkt, 200_000))
	f.NoError(f.deposit(bob, mkt, 200_000))
	buy, sell := f.order(alice, mkt, types.Side_SIDE_BUY, 7, 10_000), f.order(bob, mkt, types.Side_SIDE_SELL, 7, 9_900)
	before, value := f.balance(community), int64(0)
	for i := range uint64(7) {
		price := 9_901 + i
		_, err := f.settle(mkt, types.Match{FillId: f.op(), Lots: 1, Price: price, BuyOrder: buy, SellOrder: sell})
		f.NoError(err)
		value += int64(price) * tick
	}
	f.Equal(2*(value*feeBps/10_000), f.balance(community)-before)
	f.NotEqual(int64(0), value*feeBps%10_000)

	old := f.payload(mkt, types.Side_SIDE_BUY, 10_000)
	f.setFee(20)
	f.refused(pledgeway.ErrNotAllowed, func() error { _, err := f.submit(alice, f.doc(alice, old, 1)); return err })
	f.sound()

	// A trader without coins for the fee cannot make the market pay it.
	f.quote(10_000)
	f.NoError(f.deposit(carol, mkt, 100_199))
	f.refused(pledgeway.ErrInsufficient, func() error { return f.trade(carol, bob, mkt, 10, 10_000) })
}

func TestFeeChangeStopsSignedOrders(t *testing.T) {
	f := setup(t)
	f.NoError(f.deposit(alice, mkt, 200_000))
	f.NoError(f.deposit(bob, mkt, 200_000))
	buy, sell := f.order(alice, mkt, types.Side_SIDE_BUY, 2, 10_000), f.order(bob, mkt, types.Side_SIDE_SELL, 2, 10_000)
	fill := func(id string) func() error {
		return func() error {
			_, err := f.settle(mkt, types.Match{FillId: id, Lots: 1, Price: 10_000, BuyOrder: buy, SellOrder: sell})
			return err
		}
	}
	f.setFee(feeBps)
	f.NoError(fill("a")(), "a new schedule with the same rate")
	f.setFee(11)
	f.refused(pledgeway.ErrNotAllowed, fill("b"))
}

func TestRestrictions(t *testing.T) {
	f := setup(t)
	f.pair(alice, bob, mkt, 10, 200_000)
	f.policy.Refuse[mkt] = pledgeway.ErrNotAllowed
	f.refused(nil, func() error { return f.trade(alice, bob, mkt, 1, 10_000) })
	f.NoError(f.trade(bob, alice, mkt, 1, 10_000), "the owner's rules cannot stop a reduction")
	delete(f.policy.Refuse, mkt)
	f.risk.Trip(t, f.ctx, scopeOf(mkt), risktypes.State_STATE_RESTRICTED)
	f.refused(pledgeway.ErrHeld, func() error { return f.trade(alice, bob, mkt, 1, 10_000) })
	f.refused(pledgeway.ErrHeld, func() error { _, err := f.withdraw(alice, mkt, 1); return err })
	f.NoError(f.trade(bob, alice, mkt, 9, 10_000))
	f.risk.Trip(t, f.ctx, scopeOf(mkt), risktypes.State_STATE_EXIT_ONLY)
	_, err := f.withdraw(alice, mkt, 0)
	f.NoError(err)

	// Without a scope nothing could stop the market, so nobody opens in it.
	res, err := f.msg.CreateMarket(f.ctx, &types.MsgCreateMarket{Owner: owner, Id: mkt2, Terms: terms(idx2), Config: config()})
	f.NoError(err)
	f.quoteOf(idx2, 10_000)
	f.NoError(f.insure(mkt2, 1_000))
	f.NoError(f.activate(mkt2, res.Commitment))
	f.NoError(f.deposit(carol, mkt2, 200_000))
	f.NoError(f.deposit(dave, mkt2, 200_000))
	f.reasoned(market.ReasonScopeMissing, f.refused(pledgeway.ErrHeld, func() error { return f.trade(carol, dave, mkt2, 1, 10_000) }))
	f.sound()
}

func TestConfigChange(t *testing.T) {
	f := setup(t)
	f.pair(alice, bob, mkt, 1, 200_000)
	old := f.order(alice, mkt, types.Side_SIDE_BUY, 1, 10_000)
	next := config()
	next.MaintenanceMarginBps, next.InitialMarginBps = 1_000, 2_000
	propose := func(by string, c types.Config) (*types.MsgProposeConfigResponse, error) {
		return f.msg.ProposeConfig(f.ctx, &types.MsgProposeConfig{Owner: by, Market: mkt, Config: c})
	}
	f.refused(pledgeway.ErrUnauthorized, func() error { _, err := propose(alice.Addr, next); return err })
	bad := next
	bad.FullMarginBps = 150
	f.refused(nil, func() error { _, err := propose(owner, bad); return err })
	res, err := propose(owner, next)
	f.NoError(err)
	f.EqualValues(2, res.Version)
	approve := func(by string, commitment []byte, height int64) func() error {
		return func() error {
			_, err := f.msg.ApproveConfig(f.ctx, &types.MsgApproveConfig{RiskAuthority: by, Market: mkt, Commitment: commitment, EffectiveHeight: height})
			return err
		}
	}
	height := f.ctx.BlockHeight() + 5
	f.refused(pledgeway.ErrUnauthorized, approve(owner, res.Commitment, height))
	f.refused(pledgeway.ErrConflict, approve(riskAuth, []byte("x"), height))
	f.refused(pledgeway.ErrLimit, approve(riskAuth, res.Commitment, height-1))
	f.NoError(approve(riskAuth, res.Commitment, height)())
	f.restart()
	for range 4 {
		f.advance(1)
	}
	f.EqualValues(1, f.market(mkt).Market.Config.Version)
	f.advance(1)
	f.EqualValues(2, f.market(mkt).Market.Config.Version)
	f.refused(pledgeway.ErrNotAllowed, func() error {
		_, err := f.settle(mkt, types.Match{FillId: "x", Lots: 1, Price: 10_000, BuyOrder: old, SellOrder: f.order(bob, mkt, types.Side_SIDE_SELL, 1, 10_000)})
		return err
	})
	_, err = propose(owner, config())
	f.NoError(err)
	_, err = f.msg.CancelConfig(f.ctx, &types.MsgCancelConfig{Signer: riskAuth, Market: mkt})
	f.NoError(err)
	f.Nil(f.market(mkt).Pending)
	f.sound()
}

// TestFinalPriceFromAuthority uses the authority only when no price came.
func TestFinalPriceFromAuthority(t *testing.T) {
	f := setup(t)
	f.pair(alice, bob, mkt, 1, 200_000)
	set := func(by string) func() error {
		return func() error {
			_, err := f.msg.SetFinalPrice(f.ctx, &types.MsgSetFinalPrice{SettlementAuthority: by, Market: mkt, Price: 9_000})
			return err
		}
	}
	end := func(by string) func() error {
		return func() error {
			_, err := f.msg.EndMarket(f.ctx, &types.MsgEndMarket{Authority: by, Market: mkt})
			return err
		}
	}
	f.refused(pledgeway.ErrState, set(settleAuth))
	f.refused(pledgeway.ErrUnauthorized, end(owner))
	f.NoError(end(settleAuth)())
	f.advance(999)
	f.NoError(f.deposit(alice, mkt, 1))
	f.refused(pledgeway.ErrState, set(settleAuth))
	f.advance(1)
	f.refused(pledgeway.ErrUnauthorized, set(owner))
	f.NoError(set(settleAuth)())
	f.quote(5_000)
	f.advance(1)
	m := f.market(mkt).Market
	f.True(m.FinalPrice.ByAuthority)
	f.EqualValues(9_000, m.FinalPrice.Price)
	got, err := f.withdraw(bob, mkt, 0)
	f.NoError(err)
	f.EqualValues(200_000-100+10_000, got)
	f.sound()
}

// TestCrashIsBounded has far more positions under water than a block may look
// at. The start of each block does its share and no more.
func TestCrashIsBounded(t *testing.T) {
	const traders, closes = 200, 25
	f := empty(t)
	params := types.DefaultParams()
	params.MaxBlockCloses = closes
	_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: params})
	f.NoError(err)
	c := config()
	c.MinInsurance = n(0)
	f.open(mkt, idx, c, 1)
	f.NoError(f.deposit(bob, mkt, 100_000_000))
	var people []account
	for i := range traders {
		a := vaultstest.NewAccount(fmt.Sprint("t", i))
		people = append(people, a)
		f.NoError(f.bank.SendCoins(f.ctx, markettest.Addr(owner), markettest.Addr(a.Addr), sdkCoins(20_000)))
		f.NoError(f.deposit(a, mkt, 20_000))
		f.NoError(f.trade(a, bob, mkt, 1, 10_000))
	}
	begin := func(seconds int64) uint64 {
		f.ctx = f.ctx.WithGasMeter(newMeter())
		f.advance(seconds)
		return f.ctx.GasMeter().GasConsumed()
	}
	f.quote(10_000)
	idle := begin(1)
	f.quote(3_000)
	crash := begin(1)
	f.Equal(idle, crash, "a crash costs the start of a block nothing")
	outage := begin(400 * 3_600)
	f.Less(outage, 5*idle+200_000)
	f.quote(3_000)
	_, err = f.liquidate(people[0], bob, mkt, 1, 3_000)
	f.NoError(err)
	f.Equal(types.Lifecycle_LIFECYCLE_SETTLEMENT_ONLY, f.market(mkt).Market.Lifecycle)

	most, blocks := uint64(0), 0
	for f.market(mkt).Market.Lifecycle != types.Lifecycle_LIFECYCLE_SETTLED {
		f.ctx = f.ctx.WithGasMeter(newMeter())
		open := f.openCount()
		f.advanceWith(1, func() { f.quote(3_000) })
		most = max(most, f.ctx.GasMeter().GasConsumed())
		f.LessOrEqual(open-f.openCount(), closes)
		blocks++
		if blocks == 3 {
			f.restart()
		}
	}
	f.EqualValues(traders/closes, blocks)
	t.Logf("start of a block: %d gas idle, %d after 400 missed windows, at most %d with %d positions closed", idle, outage, most, closes)
	f.sound()
}

func (f *fixture) openCount() int {
	count := 0
	f.NoError(f.k.Open.Walk(f.ctx, nil, func(pairKey) (bool, error) { count++; return false, nil }))
	return count
}

// TestDueWorkIsBoundedAcrossMarkets has more markets due than a block looks at.
func TestDueWorkIsBoundedAcrossMarkets(t *testing.T) {
	f := empty(t)
	params := types.DefaultParams()
	params.MaxBlockMarkets = 2
	_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: params})
	f.NoError(err)
	ids := []string{"acme/a", "acme/b", "acme/c", "acme/d", "acme/e"}
	for _, id := range ids {
		f.open(id, idx, config(), 1_000)
	}
	epochs := func() (sum uint64) {
		for _, id := range ids {
			m, err := f.k.GetMarket(f.ctx, id)
			f.NoError(err)
			sum += m.Epoch
		}
		return sum
	}
	f.advanceWith(3_600, func() { f.quote(10_000) })
	f.EqualValues(2, epochs())
	f.advance(1)
	f.EqualValues(4, epochs())
	f.advance(1)
	f.EqualValues(5, epochs(), "every market has its turn")
}

func TestTransfersThatFail(t *testing.T) {
	f := setup(t)
	f.pair(alice, bob, mkt, 1, 200_000)
	f.bank.Fail[alice.Addr] = errors.New("refused")
	f.refused(f.bank.Fail[alice.Addr], func() error { _, err := f.withdraw(alice, mkt, 1); return err })
	f.bank.Fail[community] = errors.New("refused")
	f.refused(f.bank.Fail[community], func() error { return f.trade(alice, bob, mkt, 1, 10_000) })
	clear(f.bank.Fail)
	f.bank.Short = 1
	f.refused(pledgeway.ErrInsufficient, func() error { return f.deposit(alice, mkt, 10) })
	f.bank.Short = 0

	// A send hook cannot use the markets in the middle of a payment.
	var inside error
	f.bank.Hook = func(ctx sdk.Context) error {
		f.bank.Hook = nil
		_, inside = f.msg.Withdraw(ctx, &types.MsgWithdraw{Trader: bob.Addr, OperationId: "hook", Market: mkt, Amount: n(1)})
		return inside
	}
	f.refused(pledgeway.ErrState, func() error { _, err := f.withdraw(alice, mkt, 1); return err })
	f.ErrorIs(inside, pledgeway.ErrState)
	f.sound()
}

func TestRetries(t *testing.T) {
	f := setup(t)
	msg := &types.MsgDeposit{Payer: alice.Addr, OperationId: "once", Market: mkt, Trader: alice.Addr, Amount: n(1_000)}
	first, err := f.msg.Deposit(f.ctx, msg)
	f.NoError(err)
	f.restart()
	again, err := f.msg.Deposit(f.ctx, msg)
	f.NoError(err)
	f.Equal(first, again)
	f.EqualValues(1_000, f.position(alice, mkt).Position.Margin.Int64())
	other := *msg
	other.Amount = n(2)
	f.refused(pledgeway.ErrConflict, func() error { _, err := f.msg.Deposit(f.ctx, &other); return err })
	out := &types.MsgWithdraw{Trader: alice.Addr, OperationId: "out", Market: mkt, Amount: n(400)}
	for range 2 {
		_, err = f.msg.Withdraw(f.ctx, out)
		f.NoError(err)
	}
	f.EqualValues(600, f.position(alice, mkt).Position.Margin.Int64())
	f.sound()
}

// TestGenesisRefusesDisagreement changes one record of a good state at a time.
func TestGenesisRefusesDisagreement(t *testing.T) {
	f := empty(t)
	f.open(mkt, idx, config(), 10_000)
	f.pair(alice, bob, mkt, 10, 150_000)
	f.NoError(f.deposit(carol, mkt, 400_000))
	f.NoError(f.trade(alice, bob, mkt, 1, 10_100))
	f.advanceWith(3_600, func() { f.quote(8_000) })
	_, err := f.liquidate(alice, carol, mkt, 11, 8_000)
	f.NoError(err)
	f.NoError(f.export().Validate())
	one := n(1)
	for name, change := range map[string]func(*types.GenesisState){
		"margin":          func(g *types.GenesisState) { g.Positions[0].Margin = g.Positions[0].Margin.Add(one) },
		"claim":           func(g *types.GenesisState) { g.Positions[0].Claim = g.Positions[0].Claim.Add(one) },
		"cost":            func(g *types.GenesisState) { g.Positions[0].Cost = g.Positions[0].Cost.Add(one) },
		"lots":            func(g *types.GenesisState) { g.Positions[0].Lots++ },
		"funding index":   func(g *types.GenesisState) { g.Markets[0].FundingIndex = g.Markets[0].FundingIndex.Add(one) },
		"pool":            func(g *types.GenesisState) { g.Markets[0].Pool = g.Markets[0].Pool.Add(one) },
		"deficit":         func(g *types.GenesisState) { g.Markets[0].Deficit = g.Markets[0].Deficit.Sub(one) },
		"insurance drawn": func(g *types.GenesisState) { g.Markets[0].InsuranceDrawn = g.Markets[0].InsuranceDrawn.Sub(one) },
		"lifecycle":       func(g *types.GenesisState) { g.Markets[0].Lifecycle = types.Lifecycle_LIFECYCLE_ACTIVE },
		"no position":     func(g *types.GenesisState) { g.Positions = g.Positions[1:] },
		"position twice":  func(g *types.GenesisState) { g.Positions = append(g.Positions, g.Positions[0]) },
		"no epoch":        func(g *types.GenesisState) { g.Epochs = nil },
		"no liquidation":  func(g *types.GenesisState) { g.Liquidations = nil },
		"no fill":         func(g *types.GenesisState) { g.Fills = g.Fills[1:] },
		"no order":        func(g *types.GenesisState) { g.Orders = g.Orders[1:] },
		"no config":       func(g *types.GenesisState) { g.Configs = nil },
		"other config":    func(g *types.GenesisState) { g.Configs[0].Config.FillBandBps++ },
		"nil amount":      func(g *types.GenesisState) { g.Markets[0].Dust = nilInt },
	} {
		g := f.export()
		change(g)
		f.Error(g.Validate(), name)
	}

	// Custody without the coins, and orders that nobody signed.
	next := bare(t)
	f.ErrorIs(next.k.InitGenesis(next.ctx, *f.export()), pledgeway.ErrInsufficient)
	f.bank.CopyTo(f.ctx, next.bank, next.ctx)
	f.ErrorIs(next.k.InitGenesis(next.ctx, *f.export()), pledgeway.ErrNotFound)
	signed, err := f.intents.ExportGenesis(f.ctx)
	f.NoError(err)
	f.NoError(next.intents.InitGenesis(next.ctx, *signed))
	g := f.export()
	g.Orders[0].Terms.ReduceOnly = !g.Orders[0].Terms.ReduceOnly
	f.ErrorIs(next.k.InitGenesis(next.ctx, *g), pledgeway.ErrConflict)
	f.Empty(next.markets())
}

// TestCosts records what the largest declared message costs and stores.
func TestCosts(t *testing.T) {
	f := setup(t)
	f.NoError(f.deposit(alice, mkt, 500_000_000))
	f.NoError(f.deposit(bob, mkt, 500_000_000))
	params := types.DefaultParams()
	run := func(count int) (uint64, int) {
		var matches []types.Match
		for range count {
			matches = append(matches, types.Match{FillId: f.op(), Lots: 1, Price: 10_000, BuyOrder: f.order(alice, mkt, types.Side_SIDE_BUY, 1, 10_000), SellOrder: f.order(bob, mkt, types.Side_SIDE_SELL, 1, 10_000)})
		}
		size := f.stored()
		f.ctx = f.ctx.WithGasMeter(newMeter())
		_, err := f.settle(mkt, matches...)
		f.NoError(err)
		return f.ctx.GasMeter().GasConsumed(), f.stored() - size
	}
	one, oneBytes := run(1)
	all, allBytes := run(int(params.MaxFills))
	f.Less(all, one*uint64(params.MaxFills+1), "the cost is linear")
	t.Logf("1 fill: %d gas, %d bytes; %d fills: %d gas, %d bytes in this module", one, oneBytes, params.MaxFills, all, allBytes)
	f.refused(pledgeway.ErrLimit, func() error { _, err := f.settle(mkt, make([]types.Match, params.MaxFills+1)...); return err })
}
