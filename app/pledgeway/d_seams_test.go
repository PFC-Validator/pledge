package pledgeway_test

import (
	"strconv"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	queue "github.com/terra-money/core/v2/x/liquidationqueue/types"
	spot "github.com/terra-money/core/v2/x/marketexecution/types"
	lend "github.com/terra-money/core/v2/x/marketrisk/types"
	perps "github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
	poolguard "github.com/terra-money/core/v2/x/poolguard/types"
	vaults "github.com/terra-money/core/v2/x/vaults/types"
)

// A holder who leaves in kind takes nothing from an exit that is due: the exit
// is paid first with the cash that came in, at the price of now.
func TestDInKindRedemptionPaysDueExitsFirst(t *testing.T) {
	w := dNew(t)
	w.pool("acme/fund")
	w.invest("alice", "acme/fund", 100_000)
	w.invest("bob", "acme/fund", 100_000)
	trade := func(pay, receive sdk.Coin) {
		w.do(&vaults.MsgTrade{Manager: w.who("owner"), Counterparty: w.who("carol"), OperationId: w.op(), Pool: "acme/fund", Pay: pay, Receive: receive}, nil)
	}
	trade(dusd(170_000), sdk.NewInt64Coin(dGold, 1_700))
	w.do(&vaults.MsgRedeem{Owner: w.who("alice"), OperationId: w.op(), Pool: "acme/fund", Shares: w.shares("alice", "acme/fund"), MinAmount: dn(1)}, nil)
	w.next(6)
	require.Zero(t, w.fundState("acme/fund").Cash.Int64(), "all the cash went to the exit that is due")
	trade(sdk.NewInt64Coin(dGold, 600), dusd(60_000))
	alice, bob := w.has(w.who("alice"), Denom), w.has(w.who("bob"), Denom)
	var res vaults.MsgRedeemInKindResponse
	w.do(&vaults.MsgRedeemInKind{Owner: w.who("bob"), OperationId: w.op(), Pool: "acme/fund", Shares: w.shares("bob", "acme/fund")}, &res)
	w.sound()
	require.EqualValues(t, 60_000, w.has(w.who("alice"), Denom)-alice, "alice waited for this cash")
	require.Equal(t, bob, w.has(w.who("bob"), Denom))
	require.InDelta(t, 1_000, res.Amounts[0].Amount.Int64(), 1, "bob is owed 100,000 and the rest of alice's exit 10,000")
	require.InDelta(t, 100, w.fundState("acme/fund").Holdings[0].Amount.Int64(), 1)
}

// One market's liquidations, here of a single position in a stranger's market,
// may not keep another market from its own. Neither may they keep the market
// itself from a position that really fails.
func TestDOneLoanMarketCannotStopAnother(t *testing.T) {
	w := dNew(t)
	w.do(&policy.MsgCreateNamespace{Owner: w.who("eve"), Name: "eve"}, nil)
	w.lending("eve", "eve/loans", dSilver, 50_000_000, func(c *lend.Config, q *queue.Terms) {
		c.CloseFactorBps, c.MinPartialRepay, c.LiquidationLtvBps, q.LiquidatorFeeBps, q.ReserveFeeBps, q.ActivationDelaySeconds = 1_000, dn(10), 6_100, 0, 0, 1
	})
	w.lending("owner", "acme/loans", dGold, 50_000_000)
	w.loan("eve", "eve/loans", 100_000, 6_000_000)
	w.loan("bob", "eve/loans", 10_000, 600_000)
	w.loan("alice", "acme/loans", 10_000, 600_000)
	_, err := w.bid("eve", "eve/loans-queue", 0, 10_000_000)
	require.NoError(t, err)
	_, err = w.bid("bidder", "acme/loans-queue", 0, 10_000_000)
	require.NoError(t, err)
	w.next(5)
	w.quote(dSilver, 95_000)
	w.quote(dGold, 75_000)
	spent := 0
	for ; spent < 200; spent++ {
		// As small as the market takes them, and larger only when it must be.
		done := false
		for most := int64(1); most < 100_000 && !done; most *= 2 {
			done = w.send(&lend.MsgLiquidate{Liquidator: w.who("keeper"), OperationId: w.op(), Market: "eve/loans", Borrower: w.who("eve"), MinRepay: dn(0), MaxCollateral: dn(most)}, nil) == nil
		}
		if !done {
			break
		}
	}
	t.Logf("eve's position was liquidated %d times in the block", spent)
	require.Less(t, spent, 30)
	_, err = w.seize("bob", "eve/loans")
	require.NoError(t, err, "eve's position used up the liquidations of its market")
	_, err = w.seize("alice", "acme/loans")
	w.sound()
	require.NoError(t, err, "eve's market used up the liquidations of the block")
}

// Eve has hundreds of failing loans of the smallest size and has them sold
// before a large one, in every block. The large one is sold in the first block
// all the same, and a small sale costs about as much gas as a large one.
func TestDSmallLoansDelayNobody(t *testing.T) {
	const small = 400
	w := dNew(t)
	w.lending("owner", "acme/loans", dGold, 50_000_000)
	for i := range small {
		name := "small" + strconv.Itoa(i)
		w.fund(name, sdk.NewInt64Coin(dGold, 10))
		w.loan(name, "acme/loans", 2, 120)
	}
	w.loan("alice", "acme/loans", 10_000, 600_000)
	_, err := w.bid("bidder", "acme/loans-queue", 0, 10_000_000)
	require.NoError(t, err)
	w.next(5)
	w.quote(dGold, 70_000)
	gas := func(name string) uint64 {
		before := w.Ctx.GasMeter().GasConsumed()
		_, err := w.seize(name, "acme/loans")
		require.NoError(t, err, name)
		return w.Ctx.GasMeter().GasConsumed() - before
	}
	least, most := gas("small0"), uint64(0)
	for i := 1; i < small; i++ {
		used := gas("small" + strconv.Itoa(i))
		least, most = min(least, used), max(most, used)
	}
	large := gas("alice")
	t.Logf("a small sale uses %d to %d gas and the large one %d", least, most, large)
	require.Less(t, large, least*2)
	w.sound()
}

// A small sale in front of a large one, in the same block and of the same
// loan, changes nothing for the large one. Crumbs in a row are refused.
func TestDASmallSaleDoesNotStopTheWholeOne(t *testing.T) {
	w := dNew(t)
	w.lending("owner", "acme/loans", dGold, 50_000_000)
	w.loan("alice", "acme/loans", 10_000, 600_000)
	_, err := w.bid("bidder", "acme/loans-queue", 0, 10_000_000)
	require.NoError(t, err)
	w.next(5)
	w.quote(dGold, 75_000)
	sell := func(most int64) error {
		return w.send(&lend.MsgLiquidate{Liquidator: w.who("keeper"), OperationId: w.op(), Market: "acme/loans", Borrower: w.who("alice"), MinRepay: dn(0), MaxCollateral: dn(most)}, nil)
	}
	require.NoError(t, sell(1))
	require.ErrorIs(t, sell(1), pledgeway.ErrLimit)
	require.NoError(t, sell(2))
	require.ErrorIs(t, sell(2), pledgeway.ErrLimit)
	before := w.lendPosition("alice", "acme/loans").Debt
	require.NoError(t, sell(0))
	after := w.lendPosition("alice", "acme/loans").Debt
	require.True(t, after.MulRaw(2).LTE(before.AddRaw(1)), "%s of %s is left", after, before)
	w.sound()
}

// The optional limit by value: eve's failing loans are as large as what a
// market may sell in five blocks, and go first each time. The limit only
// counts sales, so it costs the lender nothing, however small it is.
func TestDAValueLimitDelaysFailingLoans(t *testing.T) {
	for _, limit := range []int64{10_000, 60_000} {
		t.Run(strconv.FormatInt(limit, 10), func(t *testing.T) {
			run := func(flood bool) (waited int, lost int64) {
				w := dNew(t)
				w.throughput = limit
				w.lending("owner", "acme/loans", dGold, 50_000_000)
				for _, name := range []string{"alice", "bob", "carol", "dave"} {
					w.loan(name, "acme/loans", 10_000, 600_000)
				}
				_, err := w.bid("eve", "acme/loans-queue", 0, 100_000_000)
				require.NoError(t, err)
				w.next(5)
				others := []string{"bob", "carol", "dave"}
				for _, price := range []int64{67_000, 66_000, 65_000, 64_000, 63_000, 62_000, 61_000, 60_000, 59_000, 58_000, 57_000, 56_000, 55_000, 54_000, 53_000, 52_000} {
					w.price[dGold] = price
					w.next(1)
					for flood && len(others) > 0 {
						if _, err := w.seize(others[0], "acme/loans"); err != nil {
							require.ErrorIs(t, err, pledgeway.ErrHeld)
							break
						}
						others = others[1:]
					}
					if _, err := w.seize("alice", "acme/loans"); err == nil {
						break
					}
					waited++
				}
				m, err := w.App.Keepers.MarketRiskKeeper.Markets.Get(w.Ctx, "acme/loans")
				require.NoError(t, err)
				w.sound()
				return waited, m.DeficitTotal.Add(m.ReserveDrawn).Int64()
			}
			waited, lost := run(false)
			waitedNow, lostNow := run(true)
			t.Logf("alice's loan waits %d blocks and costs %d, and after eve's loans %d blocks and %d", waited, lost, waitedNow, lostNow)
			require.Zero(t, waitedNow)
			require.Equal(t, lost, lostNow)
		})
	}
}

// The same for perpetual markets. Whoever wants to keep a failing position
// closes it a lot at a time.
func TestDOnePerpetualMarketCannotStopAnother(t *testing.T) {
	w := dNew(t)
	w.perp("acme/gold", dGold, 100_000_000)
	w.perp("acme/silver", dSilver, 100_000_000)
	for _, name := range []string{"alice", "bob", "eve", "carol"} {
		w.margin(name, "acme/gold", 1_000_000_000)
		w.margin(name, "acme/silver", 1_000_000_000)
	}
	require.NoError(t, w.trade("eve", "bob", "acme/silver", 90_000, 10_000))
	require.NoError(t, w.trade("alice", "bob", "acme/gold", 90_000, 10_000))
	w.next(1)
	w.quote(dSilver, 91_000)
	w.quote(dGold, 91_000)
	for i := range 101 {
		if _, err := w.closeOut("eve", "carol", "acme/silver", 1, 9_100); err != nil {
			t.Logf("%d liquidations of one lot, then: %v", i, err)
			break
		}
	}
	_, err := w.closeOut("alice", "carol", "acme/gold", 20_000, 9_100)
	w.sound()
	require.NoError(t, err, "one position used up the liquidations of the block")
}

// Orders that arrive in the block of a batch take no part in it, so they may
// not take the places of those that do.
func TestDFreshOrdersCannotCrowdOutABatch(t *testing.T) {
	w := dNew(t)
	for _, name := range []string{"alice", "bob", "eve"} {
		w.trader(name)
	}
	w.do(&spot.MsgCreateMarket{Owner: w.who("owner"), Id: "acme/spot", BaseDenom: dGold, QuoteDenom: Denom, Lot: dn(10), Tick: dn(10), MinLots: 1, BatchBlocks: 1}, nil)
	order := func(name string, side spot.Side, lots, price uint64) {
		_, err := w.spotOrder(name, "acme/spot", side, lots, price)
		require.NoError(t, err)
	}
	order("alice", spot.Side_SIDE_BUY, 100, 100)
	order("bob", spot.Side_SIDE_SELL, 100, 100)
	w.next(1)
	for range 100 {
		order("eve", spot.Side_SIDE_BUY, 1, 101)
	}
	res, err := w.settleSpot("acme/spot")
	require.NoError(t, err, "a hundred new orders of one lot hide the book")
	require.EqualValues(t, 100, res.Batch.Lots)
}

// Neither can orders of one lot that do trade. New ones at a better price come
// in every block, each block's batch is full of them, and the large order
// behind them never gets its turn.
func TestDDustCannotTakeEveryBatch(t *testing.T) {
	w := dNew(t)
	for _, name := range []string{"alice", "bob", "eve"} {
		w.trader(name)
	}
	w.do(&spot.MsgCreateMarket{Owner: w.who("owner"), Id: "acme/spot", BaseDenom: dGold, QuoteDenom: Denom, Lot: dn(1_000), Tick: dn(1_000), MinLots: 1, BatchBlocks: 1}, nil)
	const blocks = 5
	alice, err := w.spotOrder("alice", "acme/spot", spot.Side_SIDE_BUY, 10_000, 3)
	require.NoError(t, err)
	// There is enough for everybody, so that every block has something to trade.
	_, err = w.spotOrder("bob", "acme/spot", spot.Side_SIDE_SELL, 10_000+100*blocks, 2)
	require.NoError(t, err)
	filled := func() uint64 {
		o, err := w.App.Keepers.MarketExecutionKeeper.Orders.Get(w.Ctx, alice)
		require.NoError(t, err)
		return o.Filled
	}
	for i := range blocks {
		for range 100 {
			_, err := w.spotOrder("eve", "acme/spot", spot.Side_SIDE_BUY, 1, 4)
			require.NoError(t, err)
		}
		w.next(1)
		_, err := w.settleSpot("acme/spot")
		require.NoError(t, err)
		t.Logf("alice has %d of 10,000 lots after batch %d", filled(), i+1)
	}
	require.EqualValues(t, 10_000, filled(), "%d lots kept 10,000 from trading", 100*blocks)
}

// Eve floods one market in every block. It uses up that market's batches of a
// block and nothing of another market's, and delays alice only by the orders
// that were there first, also across a restart.
func TestDAFloodStaysInItsMarket(t *testing.T) {
	w := dNew(t)
	for _, name := range []string{"alice", "bob", "carol", "dave", "eve"} {
		w.trader(name)
	}
	k := w.App.Keepers.MarketExecutionKeeper
	p, err := k.Params.Get(w.Ctx)
	require.NoError(t, err)
	p.MaxBatchOrders = 10
	w.do(&spot.MsgUpdateParams{Authority: w.Gov(), Params: p}, nil)
	pace := map[string]uint64{"acme/spot": 50, "acme/other": 1}
	for id, blocks := range pace {
		w.do(&spot.MsgCreateMarket{Owner: w.who("owner"), Id: id, BaseDenom: dGold, QuoteDenom: Denom, Lot: dn(1_000), Tick: dn(1_000), MinLots: 1, BatchBlocks: blocks}, nil)
	}
	place := func(name, id string, side spot.Side, lots, price uint64) string {
		order, err := w.spotOrder(name, id, side, lots, price)
		require.NoError(t, err)
		return order
	}
	filled := func(id string) uint64 {
		o, err := w.App.Keepers.MarketExecutionKeeper.Orders.Get(w.Ctx, id)
		require.NoError(t, err)
		return o.Filled
	}
	batches := func(id string) (n int) {
		for {
			if _, err := w.settleSpot(id); err != nil {
				return n
			}
			n++
		}
	}
	place("bob", "acme/spot", spot.Side_SIDE_SELL, 100_000, 2)
	dust := func(n int) {
		for range n {
			place("eve", "acme/spot", spot.Side_SIDE_BUY, 1, 4)
		}
	}
	dust(150)
	alice := place("alice", "acme/spot", spot.Side_SIDE_BUY, 10_000, 3)
	var bought string
	for block := 1; block <= 3; block++ {
		bought = place("carol", "acme/other", spot.Side_SIDE_BUY, 10, 3)
		place("dave", "acme/other", spot.Side_SIDE_SELL, 10, 2)
		w.next(1)
		dust(60)
		n := batches("acme/spot")
		t.Logf("block %d: %d batches of the flooded market, alice has %d of 10,000 lots", block, n, filled(alice))
		require.LessOrEqual(t, n, spot.MaxBlockBatches)
		if block == 1 {
			require.Equal(t, spot.MaxBlockBatches, n)
		}
		if block == 2 {
			require.EqualValues(t, 10_000, filled(alice), "150 orders of 10 a batch take two blocks")
		}
		if block == 3 {
			require.Zero(t, n, "the run is over, and the market's own pace holds again")
		}
		_, err := w.settleSpot("acme/other")
		require.NoError(t, err)
		require.EqualValues(t, 10, filled(bought), "the other market's batch")
		w.reborn()
	}
	w.sound()
}

// Orders at the best price that nobody can fill, because they want more lots
// than there are, cannot hide the book for good either. Every call that
// trades nothing takes some of them out.
func TestDOrdersThatNeverFillCannotHideABook(t *testing.T) {
	w := dNew(t)
	for _, name := range []string{"alice", "bob", "eve"} {
		w.trader(name)
	}
	w.do(&spot.MsgCreateMarket{Owner: w.who("owner"), Id: "acme/spot", BaseDenom: dGold, QuoteDenom: Denom, Lot: dn(10), Tick: dn(10), MinLots: 1, BatchBlocks: 1}, nil)
	for range 620 {
		_, err := w.spotOrder("eve", "acme/spot", spot.Side_SIDE_BUY, 1_000, 101, func(o *spot.OrderPayload) { o.MinLots = 1_000 })
		require.NoError(t, err)
	}
	for name, side := range map[string]spot.Side{"alice": spot.Side_SIDE_BUY, "bob": spot.Side_SIDE_SELL} {
		_, err := w.spotOrder(name, "acme/spot", side, 100, 100)
		require.NoError(t, err)
	}
	w.next(1)
	calls, lots := 0, uint64(0)
	for ; lots == 0 && calls < 10; calls++ {
		res, err := w.settleSpot("acme/spot")
		require.NoError(t, err)
		lots = res.Batch.Lots
	}
	t.Logf("alice's order traded with call %d", calls)
	require.EqualValues(t, 100, lots)
}

// A trade that somebody makes with themselves moves the mark, and the mark
// decides over the positions of others.
func TestDAWashTradeCannotLiquidateOthers(t *testing.T) {
	w := dNew(t)
	w.perp("acme/gold", dGold, 100_000_000)
	for _, name := range []string{"alice", "bob", "eve", "erin"} {
		w.margin(name, "acme/gold", 1_000_000_000)
	}
	w.margin("carol", "acme/gold", 0+1_000_000)
	// Carol is long with twice the maintenance margin.
	require.NoError(t, w.trade("carol", "bob", "acme/gold", 95, 10_000))
	w.next(1)
	healthy := func() (equity, value int64) {
		p := w.perpPosition("carol", "acme/gold")
		index := w.price[dGold] / 10
		value = p.Lots * index * 10
		m := w.perpMarket("acme/gold")
		p.SettleFunding(m)
		r := p.Risk(m.Terms, uint64(index))
		return r.Equity.Int64(), value
	}
	w.quote(dGold, 98_000)
	eve := w.perpPosition("eve", "acme/gold").Margin.Int64() + w.perpPosition("erin", "acme/gold").Margin.Int64()
	for range 5 {
		require.NoError(t, w.trade("eve", "erin", "acme/gold", 1, 9_310))
		w.SkipTime(20 * time.Minute)
		w.next(1)
	}
	m := w.perpMarket("acme/gold")
	mark, reliable := m.Mark(uint64(w.price[dGold] / 10))
	equity, value := healthy()
	t.Logf("index 9800, mark %d (reliable %v), basis %d; carol has %d for a value of %d at the index (%d bps)", mark, reliable, m.Basis, equity, value, equity*10_000/value)
	require.Greater(t, equity*10_000/value, int64(700), "at the index carol is far from the maintenance margin of 500")
	_, err := w.closeOut("carol", "eve", "acme/gold", 24, mark*99/100+1)
	w.sound()
	t.Logf("eve and erin had %d and paid %d for their trades", eve, eve-w.perpPosition("eve", "acme/gold").Margin.Int64()-w.perpPosition("erin", "acme/gold").Margin.Int64())
	require.Error(t, err, "five trades of one lot between two accounts of eve liquidated carol below the index")
}

// The last trade's price sets the funding that everybody pays, however small
// the trade was.
func TestDAWashTradeCannotSetFunding(t *testing.T) {
	w := dNew(t)
	w.perp("acme/gold", dGold, 100_000_000)
	for _, name := range []string{"bob", "eve", "erin"} {
		w.margin(name, "acme/gold", 10_000_000_000)
	}
	require.NoError(t, w.trade("bob", "eve", "acme/gold", 10_000, 10_000))
	fee := w.perpPosition("eve", "acme/gold").Fees
	w.next(1)
	for range 7 {
		require.NoError(t, w.trade("eve", "erin", "acme/gold", 1, 10_400))
		w.SkipTime(20 * time.Minute)
		w.next(1)
	}
	m := w.perpMarket("acme/gold")
	p := w.perpPosition("bob", "acme/gold")
	before := p.Risk(m.Terms, 10_000).Equity
	p.SettleFunding(m)
	lost := before.Sub(p.Risk(m.Terms, 10_000).Equity)
	paid := w.perpPosition("eve", "acme/gold").Fees.Sub(fee).Add(w.perpPosition("erin", "acme/gold").Fees)
	t.Logf("bob, with a position of 1,000,000,000, paid %s of funding after %d windows. eve's trades cost %s in fees", lost, m.Epoch, paid)
	require.True(t, lost.LT(paid), "eve earned %s of funding for %s in fees", lost, paid)
}

// Dust in one queue may not delay the bids of another one.
func TestDOneQueueCannotDelayAnother(t *testing.T) {
	w := dNew(t)
	w.do(&policy.MsgCreateNamespace{Owner: w.who("eve"), Name: "eve"}, nil)
	w.lending("eve", "eve/loans", dSilver, 50_000_000)
	w.lending("owner", "acme/loans", dGold, 50_000_000)
	for i := range 8 {
		name := "sybil" + string(rune('a'+i))
		w.fund(name, dusd(1_000))
		for range 50 {
			_, err := w.bid(name, "eve/loans-queue", 0, 1)
			require.NoError(t, err)
		}
	}
	id, err := w.bid("bidder", "acme/loans-queue", 0, 1_000_000)
	require.NoError(t, err)
	w.loan("alice", "acme/loans", 10_000, 600_000)
	w.next(4)
	w.quote(dGold, 75_000)
	_, err = w.seize("alice", "acme/loans")
	if err != nil {
		t.Logf("not activated by itself in its block: %v", err)
		w.do(&queue.MsgActivateBid{Signer: w.who("keeper"), Queue: "acme/loans-queue", Bid: id}, nil)
		_, err = w.seize("alice", "acme/loans")
	}
	require.NoError(t, err)
	w.sound()
}

// No use of money accepts an old price, and what protects a user needs none.
func TestDStalePrices(t *testing.T) {
	w := dNew(t)
	w.perp("acme/gold", dGold, 100_000_000)
	w.lending("owner", "acme/loans", dGold, 50_000_000)
	w.pool("acme/fund")
	w.guarded("acme/pool", poolguard.Curve{Kind: poolguard.CurveKind_CURVE_KIND_CONSTANT_PRODUCT, FeeBps: 30}, 1_000_000)
	w.invest("alice", "acme/fund", 100_000)
	w.do(&vaults.MsgTrade{Manager: w.who("owner"), Counterparty: w.who("carol"), OperationId: w.op(), Pool: "acme/fund", Pay: dusd(50_000), Receive: sdk.NewInt64Coin(dGold, 500)}, nil)
	for _, name := range []string{"alice", "bob"} {
		w.margin(name, "acme/gold", 100_000_000)
	}
	require.NoError(t, w.trade("alice", "bob", "acme/gold", 100, 10_000))
	w.loan("alice", "acme/loans", 10_000, 500_000)
	_, err := w.bid("bidder", "acme/loans-queue", 0, 10_000_000)
	require.NoError(t, err)
	w.next(5)
	w.SkipTime(2 * time.Hour)
	w.NextBlock(1)

	require.ErrorIs(t, w.trade("alice", "bob", "acme/gold", 1, 10_000), pledgeway.ErrHeld)
	require.ErrorIs(t, w.send(&perps.MsgWithdraw{Trader: w.who("alice"), OperationId: w.op(), Market: "acme/gold", Amount: dn(1)}, nil), pledgeway.ErrHeld)
	require.ErrorIs(t, w.send(&lend.MsgBorrow{Borrower: w.who("alice"), OperationId: w.op(), Market: "acme/loans", Amount: dn(1_000)}, nil), pledgeway.ErrHeld)
	require.ErrorIs(t, w.send(&lend.MsgWithdrawCollateral{Borrower: w.who("alice"), OperationId: w.op(), Market: "acme/loans", Amount: dn(1)}, nil), pledgeway.ErrHeld)
	_, err = w.seize("alice", "acme/loans")
	require.ErrorIs(t, err, pledgeway.ErrHeld)
	swap := &poolguard.MsgSwap{Trader: w.who("bob"), OperationId: w.op(), Pool: "acme/pool", GuardVersion: 1, Amount: dusd(100_000), MinReceived: dn(0)}
	require.ErrorIs(t, w.send(swap, nil), pledgeway.ErrHeld)
	require.Error(t, w.send(&vaults.MsgTrade{Manager: w.who("owner"), Counterparty: w.who("carol"), OperationId: w.op(), Pool: "acme/fund", Pay: dusd(100), Receive: sdk.NewInt64Coin(dGold, 1)}, nil))
	require.True(t, w.invest("bob", "acme/fund", 1_000).Shares.IsZero(), "a deposit waits for a price")
	w.NextBlock(2)
	require.True(t, w.shares("bob", "acme/fund").IsZero())

	w.margin("alice", "acme/gold", 1)
	w.do(&lend.MsgDepositCollateral{Payer: w.who("alice"), OperationId: w.op(), Market: "acme/loans", Borrower: w.who("alice"), Amount: dn(1)}, nil)
	w.do(&lend.MsgRepay{Payer: w.who("alice"), OperationId: w.op(), Market: "acme/loans", Borrower: w.who("alice"), Amount: dn(500_000)}, nil)
	w.do(&lend.MsgWithdrawCollateral{Borrower: w.who("alice"), OperationId: w.op(), Market: "acme/loans", Amount: dn(10_001)}, nil)
	w.do(&poolguard.MsgExit{Owner: w.who("owner"), OperationId: w.op(), Pool: "acme/pool", Shares: dn(1_000), MinAmounts: []sdkmath.Int{dn(0), dn(0)}}, nil)
	w.sound()
	w.next(3)
	require.True(t, w.shares("bob", "acme/fund").IsPositive(), "the deposit settles at the first price after it")
}

// A fee is taken once, whatever is sent again, and is the same however an
// order is filled.
func TestDFeesAreTakenOnce(t *testing.T) {
	w := dNew(t)
	w.perp("acme/gold", dGold, 100_000_000)
	for _, name := range []string{"alice", "bob"} {
		w.margin(name, "acme/gold", 1_000_000_000)
		w.trader(name)
	}
	w.do(&spot.MsgCreateMarket{Owner: w.who("owner"), Id: "acme/spot", BaseDenom: dGold, QuoteDenom: Denom, Lot: dn(10), Tick: dn(10), MinLots: 1, BatchBlocks: 1}, nil)
	paid := w.community(Denom)
	buy, sell := w.perpOrder("alice", "acme/gold", perps.Side_SIDE_BUY, 7, 10_003, false), w.perpOrder("bob", "acme/gold", perps.Side_SIDE_SELL, 7, 10_003, false)
	msg := &perps.MsgSettleFills{Executor: w.who("keeper"), Market: "acme/gold"}
	for i, lots := range []uint64{1, 2, 4} {
		msg.Matches = append(msg.Matches, perps.Match{FillId: string(rune('a' + i)), Lots: lots, Price: 10_003, BuyOrder: buy, SellOrder: sell})
	}
	w.do(msg, nil)
	w.do(msg, nil)
	require.EqualValues(t, 2*(7*10_003*10/1_000), w.community(Denom)-paid, "10 basis points of the total on each side, and only once")

	for _, lots := range [][]uint64{{100}, {40, 60}} {
		paid, gold := w.community(Denom), w.community(dGold)
		_, err := w.spotOrder("alice", "acme/spot", spot.Side_SIDE_BUY, 100, 100)
		require.NoError(t, err)
		for _, n := range lots {
			_, err := w.spotOrder("bob", "acme/spot", spot.Side_SIDE_SELL, n, 100)
			require.NoError(t, err)
			w.next(1)
			res, err := w.settleSpot("acme/spot")
			require.NoError(t, err)
			require.EqualValues(t, n, res.Batch.Lots)
			w.do(&spot.MsgSettleBatch{Executor: w.who("eve"), Market: "acme/spot", Number: res.Batch.Number}, nil)
		}
		t.Logf("fills of %v lots paid %d dollars and %d gold", lots, w.community(Denom)-paid, w.community(dGold)-gold)
		require.EqualValues(t, 100, w.community(Denom)-paid)
	}
	require.Zero(t, w.has(spot.ClearingAddress().String(), Denom)+w.has(spot.ClearingAddress().String(), dGold))

	// An order signed for 10 basis points does not trade at 20.
	buy, sell = w.perpOrder("alice", "acme/gold", perps.Side_SIDE_BUY, 1, 10_000, false), w.perpOrder("bob", "acme/gold", perps.Side_SIDE_SELL, 1, 10_000, false)
	w.setFee(20)
	w.next(2)
	before := w.State("perpetuals", "fees")
	require.Error(t, w.send(&perps.MsgSettleFills{Executor: w.who("keeper"), Market: "acme/gold", Matches: []perps.Match{{FillId: "late", Lots: 1, Price: 10_000, BuyOrder: buy, SellOrder: sell}}}, nil))
	require.Equal(t, before, w.State("perpetuals", "fees"))
	w.sound()
}

// The first depositor cannot take the second one's money with a gift, and a
// pool's custody cannot be spent through the user vaults of x/collateral.
func TestDVaultSharesCannotBeInflated(t *testing.T) {
	w := dNew(t)
	w.pool("acme/fund")
	w.invest("eve", "acme/fund", 1)
	p := w.fundState("acme/fund")
	gift := &collateral.MsgDeposit{Depositor: w.who("eve"), OperationId: w.op(), Vault: p.Custody, Amount: dusd(1_000_000)}
	require.ErrorIs(t, w.send(gift, nil), pledgeway.ErrUnauthorized)
	for _, to := range []string{vaults.CustodyAddress().String(), w.Escrow().String()} {
		_ = w.send(&banktypes.MsgSend{FromAddress: w.who("eve"), ToAddress: to, Amount: sdk.NewCoins(dusd(500_000))}, nil)
	}
	require.Equal(t, p, w.fundState("acme/fund"))
	eve := w.has(w.who("eve"), Denom) + 1
	w.invest("alice", "acme/fund", 1_000_000)
	for _, name := range []string{"alice", "eve"} {
		w.do(&vaults.MsgRedeem{Owner: w.who(name), OperationId: w.op(), Pool: "acme/fund", Shares: w.shares(name, "acme/fund"), MinAmount: dn(0)}, nil)
	}
	alice := w.has(w.who("alice"), Denom)
	w.next(6)
	require.InDelta(t, 1_000_000, w.has(w.who("alice"), Denom)-alice, 1)
	require.LessOrEqual(t, w.has(w.who("eve"), Denom), eve)
	w.sound()
}
