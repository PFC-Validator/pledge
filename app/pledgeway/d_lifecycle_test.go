package pledgeway_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	queue "github.com/terra-money/core/v2/x/liquidationqueue/types"
	lend "github.com/terra-money/core/v2/x/marketrisk/types"
	perps "github.com/terra-money/core/v2/x/perpetuals/types"
	vaults "github.com/terra-money/core/v2/x/vaults/types"
)

// LQ1 with real loans: the sale of five units at 100 pays the fixture's shares.
func TestDLQ1SlotsAndShares(t *testing.T) {
	w := dNew(t)
	w.lending("owner", "acme/loans", dGold, 1_000_000, func(c *lend.Config, q *queue.Terms) {
		q.LiquidatorFeeBps, q.ReserveFeeBps, q.DiscountsBps, q.MaxSlotsPerFill = 0, 0, []uint32{0, 1_000}, 2
	})
	var bids []uint64
	for _, b := range []struct {
		who    string
		slot   uint32
		amount int64
	}{{"alice", 0, 100}, {"bob", 0, 300}, {"carol", 1, 180}} {
		id, err := w.bid(b.who, "acme/loans-queue", b.slot, b.amount)
		require.NoError(t, err)
		bids = append(bids, id)
	}
	w.quote(dGold, 200_000)
	w.loan("dave", "acme/loans", 5, 500)
	w.quote(dGold, 100_000)
	_, err := w.seize("dave", "acme/loans")
	require.Error(t, err, "bids that wait cannot buy")
	w.next(5)
	res, err := w.seize("dave", "acme/loans")
	require.NoError(t, err)
	require.EqualValues(t, 490, res.Repaid.Int64())
	require.EqualValues(t, 5, res.Seized.Int64())
	require.EqualValues(t, 10, res.Deficit.Int64())
	w.reborn()
	for i, want := range []int64{1, 3, 1} {
		name := []string{"alice", "bob", "carol"}[i]
		before := w.has(w.who(name), dGold)
		claim := &queue.MsgClaimCollateral{Signer: w.who("eve"), Queue: "acme/loans-queue", Bid: bids[i]}
		w.do(claim, nil)
		_ = w.send(claim, nil)
		require.Equal(t, want, w.has(w.who(name), dGold)-before, name)
	}
	before := w.has(w.who("carol"), Denom)
	w.do(&queue.MsgRetractBid{Bidder: w.who("carol"), OperationId: w.op(), Queue: "acme/loans-queue", Bid: bids[2], Amount: dn(0)}, nil)
	require.EqualValues(t, 90, w.has(w.who("carol"), Denom)-before)
	w.sound()
}

// PP3, across restarts at every step: a gap through a position's equity ends one
// market and pays what there is. Another market and a vault keep all they have.
func TestDPP3GapAndSettlement(t *testing.T) {
	w := dNew(t)
	w.perp("acme/gold", dGold, 1_000)
	w.perp("acme/silver", dSilver, 5_000)
	w.pool("acme/fund")
	w.invest("dave", "acme/fund", 777_777)
	for _, name := range []string{"alice", "bob", "carol", "erin"} {
		w.margin(name, "acme/gold", 1_200_000)
		w.margin(name, "acme/silver", 1_200_000)
	}
	require.NoError(t, w.trade("alice", "bob", "acme/gold", 100, 10_000))
	require.NoError(t, w.trade("carol", "bob", "acme/gold", 10, 10_000))
	require.NoError(t, w.trade("alice", "bob", "acme/silver", 30, 10_000))
	quiet, fund := w.has(w.perpMarket("acme/silver").Custody, Denom), w.fundState("acme/fund").Cash
	total := func() (sum int64) {
		sum = w.has(w.perpMarket("acme/gold").Custody, Denom)
		for _, name := range []string{"alice", "bob", "carol", "erin", "keeper", "owner"} {
			sum += w.has(w.who(name), Denom)
		}
		return sum
	}
	w.next(1)
	before := total()
	w.quote(dGold, 80_000)
	l, err := w.closeOut("alice", "erin", "acme/gold", 100, 8_000)
	require.NoError(t, err)
	t.Logf("shortfall %s, insurance %s, deficit %s", l.Shortfall, l.InsuranceDraw, l.Deficit)
	require.True(t, l.Deficit.IsPositive())
	require.Equal(t, l.Shortfall, l.InsuranceDraw.Add(l.Deficit))
	require.Equal(t, perps.Lifecycle_LIFECYCLE_SETTLEMENT_ONLY, w.perpMarket("acme/gold").Lifecycle)
	fee := before - total()
	require.EqualValues(t, 8_000, fee, "only erin's community fee left the market")
	w.reborn()
	params, err := w.App.Keepers.PerpetualsKeeper.Params.Get(w.Ctx)
	require.NoError(t, err)
	params.MaxBlockCloses = 1
	require.NoError(t, w.App.Keepers.PerpetualsKeeper.Params.Set(w.Ctx, params))
	for range 8 {
		w.next(1)
		t.Logf("%s", w.perpMarket("acme/gold").Lifecycle)
		w.reborn()
	}
	require.Equal(t, perps.Lifecycle_LIFECYCLE_SETTLED, w.perpMarket("acme/gold").Lifecycle)
	for _, name := range []string{"alice", "bob", "carol", "erin", "bob"} {
		var res perps.MsgWithdrawResponse
		err := w.send(&perps.MsgWithdraw{Trader: w.who(name), OperationId: w.op(), Market: "acme/gold", Amount: dn(0)}, &res)
		t.Logf("%s gets %s (%v)", name, res.Amount, err)
	}
	_ = w.send(&perps.MsgWithdrawInsurance{Owner: w.who("owner"), OperationId: w.op(), Market: "acme/gold"}, nil)
	require.Zero(t, w.has(w.perpMarket("acme/gold").Custody, Denom), "nothing is stuck")
	require.Equal(t, before-fee, total())
	require.Equal(t, quiet, w.has(w.perpMarket("acme/silver").Custody, Denom))
	require.Equal(t, fund, w.fundState("acme/fund").Cash)
	require.NoError(t, w.trade("bob", "alice", "acme/silver", 30, 10_000), "the other market trades on")
}

// PP2: a funding window is paid once, also when the chain starts again in it,
// and a long outage pays nothing.
func TestDPP2Funding(t *testing.T) {
	w := dNew(t)
	w.perp("acme/gold", dGold, 100_000)
	for _, name := range []string{"alice", "bob"} {
		w.margin(name, "acme/gold", 100_000_000)
	}
	require.NoError(t, w.trade("alice", "bob", "acme/gold", 300, 10_100))
	w.SkipTime(59 * time.Minute)
	w.next(1)
	w.reborn()
	w.SkipTime(2 * time.Minute)
	w.next(2)
	m := w.perpMarket("acme/gold")
	require.EqualValues(t, 1, m.Epoch)
	paid := m.FundingIndex
	require.True(t, paid.IsPositive())
	for range 3 {
		w.do(&perps.MsgAccrueFunding{Signer: w.who("eve"), Market: "acme/gold"}, nil)
	}
	w.reborn()
	require.Equal(t, paid, w.perpMarket("acme/gold").FundingIndex)
	// The oracle is silent for five hours. Margin still comes in, and nothing is
	// paid for the time.
	w.SkipTime(5 * time.Hour)
	w.NextBlock(1)
	w.margin("alice", "acme/gold", 5)
	order := w.perpOrder("alice", "acme/gold", perps.Side_SIDE_BUY, 1, 10_000, false)
	w.do(&perps.MsgCancelOrder{Trader: w.who("alice"), OrderId: order}, nil)
	w.next(2)
	require.Equal(t, paid, w.perpMarket("acme/gold").FundingIndex)
	require.EqualValues(t, 6, w.perpMarket("acme/gold").Epoch)
	m = w.perpMarket("acme/gold")
	for name, lots := range map[string]int64{"alice": 300, "bob": -300} {
		before := w.perpPosition(name, "acme/gold")
		w.do(&perps.MsgWithdraw{Trader: w.who(name), OperationId: w.op(), Market: "acme/gold", Amount: dn(1)}, nil)
		after := w.perpPosition(name, "acme/gold")
		require.Equal(t, paid.MulRaw(-lots), after.Risk(m.Terms, 10_000).Equity.Sub(before.Risk(m.Terms, 10_000).Equity).AddRaw(1), name)
	}
	w.sound()
}

// MR3: a split and a delisting on a market with a loan, a bid and restarts.
func TestDMR3SplitAndDelisting(t *testing.T) {
	w := dNew(t)
	w.lending("owner", "acme/loans", dGold, 1_000_000)
	w.loan("alice", "acme/loans", 100, 5_000)
	w.loan("bob", "acme/loans", 100, 4_000)
	event := func(kind lend.EventKind, num, den uint64, in int64) {
		var res lend.MsgProposeEventResponse
		w.do(&lend.MsgProposeEvent{Owner: w.who("owner"), Market: "acme/loans", Kind: kind, Num: num, Den: den, EffectiveUnixTime: w.Unix() + in, Reference: "notice/1"}, &res)
		w.do(&lend.MsgApproveEvent{SettlementAuthority: w.who("settleauth"), Market: "acme/loans", Event: res.Event, Commitment: res.Commitment}, nil)
	}
	event(lend.EventKind_EVENT_KIND_ADJUST, 2, 1, 200)
	w.reborn()
	w.SkipTime(200 * time.Second)
	w.NextBlock(1)
	require.Error(t, w.send(&lend.MsgBorrow{Borrower: w.who("alice"), OperationId: w.op(), Market: "acme/loans", Amount: dn(100)}, nil), "the price from before the split does not value what is held after it")
	w.reborn()
	w.price[dGold] = 50_000
	w.next(1)
	_, err := w.seize("alice", "acme/loans")
	require.Error(t, err, "the split changes nobody's health")
	w.do(&lend.MsgBorrow{Borrower: w.who("alice"), OperationId: w.op(), Market: "acme/loans", Amount: dn(900)}, nil)
	event(lend.EventKind_EVENT_KIND_DELIST, 0, 0, 200)
	w.SkipTime(200 * time.Second)
	w.next(3)
	w.reborn()
	require.Error(t, w.send(&lend.MsgBorrow{Borrower: w.who("bob"), OperationId: w.op(), Market: "acme/loans", Amount: dn(100)}, nil))
	w.do(&lend.MsgRepay{Payer: w.who("bob"), OperationId: w.op(), Market: "acme/loans", Borrower: w.who("bob"), Amount: dn(4_000)}, nil)
	w.do(&lend.MsgWithdrawCollateral{Borrower: w.who("bob"), OperationId: w.op(), Market: "acme/loans", Amount: dn(100)}, nil)
	w.SkipTime(500 * time.Second)
	w.next(1)
	settle := &lend.MsgSettlePosition{Signer: w.who("eve"), Market: "acme/loans", Borrower: w.who("alice")}
	w.do(settle, nil)
	require.Error(t, w.send(settle, nil))
	w.reborn()
	left := w.lendPosition("alice", "acme/loans")
	t.Logf("alice has %s left", left.Collateral)
	require.InDelta(t, 100-59, left.Collateral.Int64(), 1)
	w.do(&lend.MsgWithdrawCollateral{Borrower: w.who("alice"), OperationId: w.op(), Market: "acme/loans", Amount: left.Collateral}, nil)
	m, err := w.App.Keepers.MarketRiskKeeper.Markets.Get(w.Ctx, "acme/loans")
	require.NoError(t, err)
	w.do(&lend.MsgRedeem{Lender: w.who("lender"), OperationId: w.op(), Market: "acme/loans", Amount: m.Cash, Inventory: true}, nil)
	require.Zero(t, w.has(m.Custody, Denom)+w.has(m.Custody, dGold))
	w.sound()
}

// A vault's money goes through a loan into a perpetual, a queue and a lending
// market, and comes back or is written off, with a restart after each step.
func TestDOneVaultFundsEverything(t *testing.T) {
	w := dNew(t)
	w.pool("acme/fund", func(t *vaults.Terms) { t.RateBps, t.ExitDelaySeconds = 10_000, 10 })
	w.perp("acme/gold", dGold, 100_000)
	w.lending("owner", "acme/loans", dGold, 10_000_000)
	w.invest("alice", "acme/fund", 600_000)
	w.invest("bob", "acme/fund", 400_000)
	w.do(&vaults.MsgSetLine{Manager: w.who("owner"), Pool: "acme/fund", Borrower: w.who("carol"), Ceiling: dn(800_000), RepayByUnixTime: w.Unix() + 1_000}, nil)
	w.next(3)
	w.do(&vaults.MsgDraw{Borrower: w.who("carol"), OperationId: w.op(), Pool: "acme/fund", Amount: dn(800_000)}, nil)
	w.margin("carol", "acme/gold", 400_000)
	w.margin("dave", "acme/gold", 10_000_000)
	require.NoError(t, w.trade("carol", "dave", "acme/gold", 35, 10_000))
	_, err := w.bid("carol", "acme/loans-queue", 0, 400_000)
	require.NoError(t, err)
	w.loan("erin", "acme/loans", 5_000, 300_000)
	w.reborn()
	w.next(5)
	redeem := &vaults.MsgRedeem{Owner: w.who("alice"), OperationId: w.op(), Pool: "acme/fund", Shares: w.shares("alice", "acme/fund"), MinAmount: dn(0)}
	alice := w.has(w.who("alice"), Denom)
	// One block: the exit, the sale of a loan's collateral to the vault's
	// borrower, and the end of that borrower's position.
	w.quote(dGold, 75_000)
	w.do(redeem, nil)
	res, err := w.seize("erin", "acme/loans")
	require.NoError(t, err)
	l, err := w.closeOut("carol", "eve0", "acme/gold", 35, 7_500)
	require.Error(t, err, "eve0 has no margin")
	w.margin("bidder", "acme/gold", 10_000_000)
	l, err = w.closeOut("carol", "bidder", "acme/gold", 35, 7_500)
	require.NoError(t, err)
	t.Logf("sold %s gold for a debt of %s; carol's shortfall %s, insurance %s", res.Seized, res.Repaid, l.Shortfall, l.InsuranceDraw)
	require.NoError(t, w.send(redeem, nil), "the same exit again")
	w.sound()
	w.reborn()
	w.next(3)
	first := w.has(w.who("alice"), Denom) - alice
	require.EqualValues(t, 200_000, first, "all the cash there is")
	p := w.fundState("acme/fund")
	require.Zero(t, p.Cash.Int64())
	w.SkipTime(1_200 * time.Second)
	w.next(1)
	var loss vaults.MsgWriteOffResponse
	w.do(&vaults.MsgWriteOff{Signer: w.who("eve"), Pool: "acme/fund", Borrower: w.who("carol")}, &loss)
	t.Logf("written off: %s", loss.Loss)
	w.reborn()
	w.do(&vaults.MsgRepay{Payer: w.who("carol"), OperationId: w.op(), Pool: "acme/fund", Borrower: w.who("carol"), Amount: dn(400_000)}, nil)
	w.SkipTime(50 * time.Second)
	w.next(1)
	w.reborn()
	w.SkipTime(50 * time.Second)
	w.next(4)
	bob := w.has(w.who("bob"), Denom)
	// Alice's exit ended when its shares were worth nothing. They are hers again.
	for _, name := range []string{"alice", "bob"} {
		w.do(&vaults.MsgRedeem{Owner: w.who(name), OperationId: w.op(), Pool: "acme/fund", Shares: w.shares(name, "acme/fund"), MinAmount: dn(0)}, nil)
	}
	w.next(4)
	a, b := w.has(w.who("alice"), Denom)-alice, w.has(w.who("bob"), Denom)-bob
	t.Logf("alice got %d of 600000 and bob %d of 400000, and %s cash is left", a, b, w.fundState("acme/fund").Cash)
	require.LessOrEqual(t, a+b, int64(600_000))
	require.Greater(t, a+b, int64(599_990))
	w.sound()
}
