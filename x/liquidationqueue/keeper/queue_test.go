package keeper_test

import (
	"errors"
	"strconv"
	"testing"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/liquidationqueue/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
)

// LQ1, with the numbers of the specification.
func TestSlotPriorityAndSharing(t *testing.T) {
	f := setup(t, terms(0, 1_000))
	a, b, c := f.bid(alice, 0, 100), f.bid(bob, 0, 300), f.bid(carol, 1, 180)
	late := f.bid(carol, 0, 5_000)
	// Three bids are activated and the fourth is made to wait.
	_, err := f.msg.RepriceBid(f.ctx, &types.MsgRepriceBid{Bidder: carol, OperationId: f.op(), Queue: queue, Bid: late, Slot: 1})
	f.NoError(err)
	_, err = f.sell(request("early", 100, 5, 500))
	f.ErrorIs(err, pledgeway.ErrInsufficient)
	f.advance(delay - 1)
	_, err = f.sell(request("early", 100, 5, 500))
	f.ErrorIs(err, pledgeway.ErrInsufficient, "pending bids are not eligible")
	_, err = f.msg.RepriceBid(f.ctx, &types.MsgRepriceBid{Bidder: carol, OperationId: f.op(), Queue: queue, Bid: late, Slot: 0})
	f.NoError(err)
	f.advance(1)

	fill, err := f.sell(request("l1", 100, 5, 500))
	f.NoError(err)
	f.Equal(n(5), fill.Collateral)
	f.Equal(n(490), fill.Proceeds)
	f.EqualValues(490, f.of(seller, usd))
	for _, want := range []struct {
		bid             uint64
		unspent, earned int64
	}{{a, 0, 1}, {b, 0, 3}, {c, 90, 1}, {late, 5_000, 0}} {
		unspent, earned := f.see(want.bid)
		f.Equal(want.unspent, unspent)
		f.Equal(want.earned, earned)
	}
	q, err := f.qry.Queue(f.ctx, &types.QueryQueueRequest{Id: queue})
	f.NoError(err)
	f.Equal(n(5_000), q.Queue.Waiting)
	f.Equal(n(90), q.Depth[1].Active)
	f.NoError(f.k.CheckInvariant(f.ctx))
}

// LQ2: only the registered module and market can fill, and a failure leaves
// nothing behind.
func TestOnlyTheMarketFillsAndFailuresRollBack(t *testing.T) {
	f := setup(t, terms(0))
	a := f.bid(alice, 0, 1_000)
	f.advance(delay)
	before, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	untouched := func() {
		t.Helper()
		now, err := f.k.ExportGenesis(f.ctx)
		f.NoError(err)
		f.Equal(before, now)
		f.EqualValues(1_000_000, f.of(seller, gold))
		f.EqualValues(0, f.of(seller, usd))
	}

	_, err = f.k.For("other").Fill(f.ctx, request("x", 100, 5, 500), f.deliver)
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	wrong := request("x", 100, 5, 500)
	wrong.Market = "acme/silver"
	_, err = f.sell(wrong)
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	untouched()

	f.bank.Fail[seller] = errors.New("repayment failed")
	_, err = f.sell(request("x", 100, 5, 500))
	f.ErrorContains(err, "repayment failed")
	untouched()
	delete(f.bank.Fail, seller)

	_, err = f.sale.Fill(f.ctx, request("x", 100, 5, 500), func(ctx sdk.Context, to sdk.AccAddress, c sdk.Coin) error {
		return f.deliver(ctx, to, c.SubAmount(n(1)))
	})
	f.ErrorIs(err, pledgeway.ErrInsufficient, "less collateral than was sold")
	untouched()

	// A retraction before the fill lowers what can be bought.
	_, err = f.msg.RetractBid(f.ctx, &types.MsgRetractBid{Bidder: bob, OperationId: f.op(), Queue: queue, Bid: a, Amount: n(700)})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	r, err := f.msg.RetractBid(f.ctx, &types.MsgRetractBid{Bidder: alice, OperationId: "back", Queue: queue, Bid: a, Amount: n(700)})
	f.NoError(err)
	f.Equal(n(700), r.Returned)
	fill, err := f.sell(request("x", 100, 5, 500))
	f.NoError(err)
	f.Equal(n(3), fill.Collateral)

	// Neither the sale nor the retraction can be repeated.
	_, err = f.sell(request("x", 100, 5, 500))
	f.ErrorIs(err, pledgeway.ErrConflict)
	have := f.of(alice, usd)
	r, err = f.msg.RetractBid(f.ctx, &types.MsgRetractBid{Bidder: alice, OperationId: "back", Queue: queue, Bid: a, Amount: n(700)})
	f.NoError(err)
	f.Equal(n(700), r.Returned)
	f.Equal(have, f.of(alice, usd))
	_, err = f.msg.RetractBid(f.ctx, &types.MsgRetractBid{Bidder: alice, OperationId: "back", Queue: queue, Bid: a, Amount: n(1)})
	f.ErrorIs(err, pledgeway.ErrConflict)
	f.NoError(f.k.CheckInvariant(f.ctx))
}

// LQ3: a slot is drained and filled again, and each bidder is paid once from
// the round it was in, also after a restart.
func TestDrainRefillAndClaimAfterRestart(t *testing.T) {
	f := setup(t, terms(0))
	a, b := f.bid(alice, 0, 100), f.bid(bob, 0, 300)
	f.advance(delay)
	_, err := f.sell(request("l1", 100, 4, 400))
	f.NoError(err)
	c, late := f.bid(carol, 0, 200), f.bid(alice, 0, 200)
	f.advance(delay)
	f.restart()
	_, err = f.sell(request("l2", 100, 2, 200))
	f.NoError(err)

	for _, want := range []struct {
		bid    uint64
		who    string
		earned int64
	}{{a, alice, 1}, {b, bob, 3}, {c, carol, 1}} {
		before := f.of(want.who, gold)
		got, returned, err := f.claim(want.bid)
		f.NoError(err)
		f.Equal(want.earned, got)
		f.Zero(returned)
		f.Equal(before+want.earned, f.of(want.who, gold))
		f.restart()
		got, returned, err = f.claim(want.bid)
		if err == nil {
			f.Zero(got+returned, "a repeated claim pays nothing")
		}
		f.Equal(before+want.earned, f.of(want.who, gold))
	}
	unspent, earned := f.see(late)
	f.EqualValues(100, unspent)
	f.EqualValues(1, earned)
	f.NoError(f.k.CheckInvariant(f.ctx))
}

// A round that is almost used up ends, and its bids get their rest back.
func TestNearlyDrainedRoundReturnsTheRest(t *testing.T) {
	f := setup(t, terms(0))
	f.bank.Add(f.ctx, markettest.Addr(alice), usd, n(1<<60))
	f.bank.Add(f.ctx, markettest.Addr(seller), gold, n(1<<60))
	a := f.bid(alice, 0, 1<<60)
	f.advance(delay)
	_, err := f.sell(request("l1", 1, 1<<60-3, 1<<60))
	f.NoError(err)
	b := f.bid(bob, 0, 500)
	f.advance(delay)
	unspent, _ := f.see(b)
	f.EqualValues(500, unspent)
	got, returned, err := f.claim(a)
	f.NoError(err)
	f.EqualValues(1<<60-3, got)
	f.EqualValues(3, returned)
	f.NoError(f.k.CheckInvariant(f.ctx))
}

func TestFeesComeOutOfTheProceeds(t *testing.T) {
	tr := terms(500)
	tr.LiquidatorFeeBps, tr.ReserveFeeBps = 100, 200
	f := setup(t, tr)
	f.bid(alice, 0, 100_000)
	f.advance(delay)
	fill, err := f.sell(request("l1", 100, 1_000, 9_700))
	f.NoError(err)
	// 9,700 remain of 10,000. At 95 a unit that is 106 units for 10,070.
	f.Equal([]string{"106", "10070", "100", "201"}, []string{fill.Collateral.String(), fill.Proceeds.String(), fill.LiquidatorFee.String(), fill.ReserveFee.String()})
	f.EqualValues(100, f.of(keep, usd))
	f.EqualValues(9_970, f.of(seller, usd))
}

// Neither a pause nor a missing price is asked about when a bidder leaves, and
// the namespace's owner cannot hold funds back. The chain's own rules can.
func TestLeavingDependsOnTheChainsRulesOnly(t *testing.T) {
	f := setup(t, terms(0))
	a, b := f.bid(alice, 0, 100), f.bid(alice, 0, 100)
	f.policy.Refuse["acme"], f.policy.Refuse[queue] = pledgeway.ErrDenied, pledgeway.ErrDenied
	_, err := f.msg.PlaceBid(f.ctx, &types.MsgPlaceBid{Bidder: alice, OperationId: f.op(), Queue: queue, Amount: sdk.NewInt64Coin(usd, 100)})
	f.ErrorIs(err, pledgeway.ErrDenied)
	retract := func(bid uint64) error {
		_, err := f.msg.RetractBid(f.ctx, &types.MsgRetractBid{Bidder: alice, OperationId: f.op(), Queue: queue, Bid: bid, Amount: n(0)})
		return err
	}
	f.NoError(retract(a))
	f.policy.Refuse[pledgeway.ChainScope] = pledgeway.ErrHeld
	f.ErrorIs(retract(b), pledgeway.ErrHeld)
	f.NoError(f.k.CheckInvariant(f.ctx))
}

// The work of a sale depends on the slots and not on the bidders, and the
// start of a block activates a bounded number of bids.
func TestWorkIsBounded(t *testing.T) {
	cost := func(bids int) uint64 {
		f := setup(t, terms(0, 100, 200))
		g, err := f.k.ExportGenesis(f.ctx)
		f.NoError(err)
		p := g.Params
		for i := range bids {
			who := markettest.Account("b" + strconv.Itoa(i))
			f.bank.Add(f.ctx, markettest.Addr(who), usd, n(1_000_000))
			f.bid(who, uint32(i%3), 3_000_000/int64(bids))
		}
		f.advance(delay)
		f.Equal(min(bids, int(p.MaxBlockActivations)), markettest.Events(t, f.ctx, "BidActivated"))
		for range bids/int(p.MaxBlockActivations) + 1 {
			f.advance(1)
		}
		ctx := f.ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
		fill, err := f.sale.Fill(ctx, request("l1", 100, 25_000, 2_500_000), f.deliver)
		f.NoError(err)
		f.Len(fill.Parts, 3)
		return ctx.GasMeter().GasConsumed()
	}
	few, many := cost(30), cost(3_000)
	t.Logf("gas of a sale over 3 slots: %d with 30 bids, %d with 3000", few, many)
	if many > few+few/20 {
		t.Fatalf("a sale costs %d gas with 30 bids and %d with 3000", few, many)
	}
}

// The bids that a block activates by itself are counted over all queues. A
// flood in one queue still holds up no other, because anyone can activate a
// bid that is due and no limit applies to that.
func TestFloodedQueueDoesNotHoldUpAnother(t *testing.T) {
	f := setup(t, terms(0))
	other := terms(0)
	other.Market = "acme/other"
	_, err := f.msg.CreateQueue(f.ctx, &types.MsgCreateQueue{Owner: owner, Id: "acme/flood", Terms: other})
	f.NoError(err)
	g, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	for i := range int(g.Params.MaxBlockActivations) {
		who := markettest.Account("b" + strconv.Itoa(i))
		f.bank.Add(f.ctx, markettest.Addr(who), usd, n(1))
		_, err := f.msg.PlaceBid(f.ctx, &types.MsgPlaceBid{Bidder: who, OperationId: "flood", Queue: "acme/flood", Amount: sdk.NewInt64Coin(usd, 1)})
		f.NoError(err)
	}
	bid := f.bid(alice, 0, 500)
	f.advance(delay)
	_, err = f.sell(request("l1", 100, 5, 500))
	f.ErrorIs(err, pledgeway.ErrInsufficient)
	_, err = f.msg.ActivateBid(f.ctx, &types.MsgActivateBid{Signer: bob, Queue: queue, Bid: bid})
	f.NoError(err)
	_, err = f.sell(request("l1", 100, 5, 500))
	f.NoError(err)
	f.NoError(f.k.CheckInvariant(f.ctx))
}

func TestQuoteMatchesTheSaleAndChangesNothing(t *testing.T) {
	f := setup(t, terms(0, 1_000))
	f.bid(alice, 0, 1_050)
	f.bid(bob, 1, 5_000)
	f.advance(delay)
	before, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	quote, err := f.sale.Quote(f.ctx, request("l1", 100, 40, 2_000))
	f.NoError(err)
	after, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	f.Equal(before, after)
	fill, err := f.sell(request("l1", 100, 40, 2_000))
	f.NoError(err)
	f.Equal(quote, fill)

	shallow := request("l2", 100, 40, 2_000)
	shallow.MaxDiscountBps = 999
	_, err = f.sell(shallow)
	f.ErrorIs(err, pledgeway.ErrInsufficient, "the deeper slot is outside of the bound")
}

func TestCreateQueueIsChecked(t *testing.T) {
	f := setup(t, terms(0))
	create := func(change func(*types.MsgCreateQueue)) error {
		m := &types.MsgCreateQueue{Owner: owner, Id: "acme/q2", Terms: terms(0, 100)}
		change(m)
		_, err := f.msg.CreateQueue(f.ctx, m)
		return err
	}
	f.ErrorIs(create(func(m *types.MsgCreateQueue) { m.Owner = alice }), pledgeway.ErrUnauthorized)
	f.ErrorIs(create(func(m *types.MsgCreateQueue) { m.Id = queue }), pledgeway.ErrConflict)
	for name, change := range map[string]func(*types.MsgCreateQueue){
		"no delay":            func(m *types.MsgCreateQueue) { m.Terms.ActivationDelaySeconds = 0 },
		"unsorted discounts":  func(m *types.MsgCreateQueue) { m.Terms.DiscountsBps = []uint32{100, 100} },
		"whole discount":      func(m *types.MsgCreateQueue) { m.Terms.DiscountsBps = []uint32{10_000} },
		"one asset":           func(m *types.MsgCreateQueue) { m.Terms.CollateralDenom = usd },
		"fees take it all":    func(m *types.MsgCreateQueue) { m.Terms.LiquidatorFeeBps, m.Terms.ReserveFeeBps = 5_000, 5_000 },
		"fee overflows":       func(m *types.MsgCreateQueue) { m.Terms.LiquidatorFeeBps, m.Terms.ReserveFeeBps = 1<<31, 1<<31 },
		"market of another":   func(m *types.MsgCreateQueue) { m.Terms.Market = "other/gold" },
		"no slot in one fill": func(m *types.MsgCreateQueue) { m.Terms.MaxSlotsPerFill = 0 },
	} {
		f.Error(create(change), name)
	}
	f.NoError(create(func(*types.MsgCreateQueue) {}))
}

func TestGenesisRefusesWhatDoesNotAddUp(t *testing.T) {
	f := setup(t, terms(0))
	f.bid(alice, 0, 100)
	f.bid(bob, 0, 300)
	f.advance(delay)
	f.bid(carol, 0, 50)
	_, err := f.sell(request("l1", 100, 2, 200))
	f.NoError(err)
	for name, change := range map[string]func(*types.GenesisState){
		"a richer bid":      func(g *types.GenesisState) { g.Bids[0].Shares = g.Bids[0].Shares.AddRaw(1) },
		"an invented claim": func(g *types.GenesisState) { g.Bids[0].Claimable = n(1) },
		"a lost bid":        func(g *types.GenesisState) { g.Bids = g.Bids[1:] },
		"a lost fill":       func(g *types.GenesisState) { g.Fills = nil },
		"a bigger round":    func(g *types.GenesisState) { g.Rounds[0].Funds = n(1_000) },
		"an earlier index":  func(g *types.GenesisState) { g.Rounds[0].Index = g.Rounds[0].Index.MulRaw(2) },
	} {
		g, err := f.k.ExportGenesis(f.ctx)
		f.NoError(err)
		change(g)
		f.Error(g.Validate(), name)
	}
	g, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	empty := bare(t)
	f.ErrorIs(empty.k.InitGenesis(empty.ctx, *g), pledgeway.ErrInsufficient, "the coins are not in custody")
}
