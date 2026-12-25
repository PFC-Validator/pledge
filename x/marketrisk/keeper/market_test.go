package keeper_test

import (
	"errors"
	"testing"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	queuetypes "github.com/terra-money/core/v2/x/liquidationqueue/types"
	"github.com/terra-money/core/v2/x/marketrisk/types"
	risktypes "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
)

// MR1: without a usable price nothing adds risk and nothing is seized, while
// everything that lowers risk works.
func TestUnusablePriceStopsNewRiskOnly(t *testing.T) {
	for reason, spoil := range map[string]func(*fixture){
		market.ReasonPriceStale:    func(f *fixture) { f.advance(3_601) },
		market.ReasonPriceMissing:  func(f *fixture) { delete(f.prices.Quotes, gold+" "+usd) },
		market.ReasonPriceDisputed: func(f *fixture) { f.prices.Errors[gold+" "+usd] = pledgeway.ErrHeld.Wrap("disputed") },
		market.ReasonPriceInvalid:  func(f *fixture) { f.quote(0) },
	} {
		t.Run(reason, func(t *testing.T) {
			f := setup(t)
			f.loan(alice, mkt, 1_000, 60_000)
			f.NoError(f.deposit(bob, mkt, 500))
			f.NoError(f.withdraw(bob, mkt, 100))
			bid := f.bid("acme/q1", 0, 1_000)
			f.quote(70)
			spoil(f)
			held := func(err error) {
				t.Helper()
				f.ErrorIs(err, pledgeway.ErrHeld)
				f.Contains(pledgeway.Reasons(err), reason)
			}
			held(f.borrow(bob, mkt, 100))
			held(f.withdraw(alice, mkt, 1))
			_, err := f.liquidate(alice, mkt)
			held(err)
			r, err := f.qry.Market(f.ctx, &types.QueryMarketRequest{Id: mkt})
			f.NoError(err)
			f.Len(r.Restrictions, 4)
			f.Contains(r.Restrictions[0].Reasons, reason)
			p, err := f.qry.Position(f.ctx, &types.QueryPositionRequest{Market: mkt, Borrower: alice})
			f.NoError(err)
			f.Equal(reason, p.Health.Problem)

			f.NoError(f.deposit(alice, mkt, 10))
			f.NoError(f.repay(alice, mkt, 1_000))
			f.NoError(f.withdraw(bob, mkt, 400), "nothing is owed against it")
			_, err = f.qmsg.RetractBid(f.ctx, &queuetypes.MsgRetractBid{Bidder: bidder, OperationId: f.op(), Queue: "acme/q1", Bid: bid, Amount: n(0)})
			f.NoError(err)
			f.Equal([]int64{1_010, 59_000, 0}, f.position(alice, mkt))
			f.sound()
		})
	}
}

// MR1: a tripped scope stops its own market and no other one, and the markets
// cannot reach each other's funds or queues.
func TestPausedMarketIsIsolated(t *testing.T) {
	f := setup(t)
	f.open(mkt2, "acme/q2", silver, 0)
	f.prices.Set(f.ctx, silver, usd, 100, 0)
	f.loan(alice, mkt, 1_000, 60_000)
	f.loan(alice, mkt2, 1_000, 60_000)
	f.bid("acme/q1", 0, 100_000)
	f.bid("acme/q2", 0, 100_000)
	f.advance(delay)
	f.quote(75)
	f.prices.Set(f.ctx, silver, usd, 75, 0)
	f.risk.Trip(t, f.ctx, scopeOf(mkt), risktypes.State_STATE_RESTRICTED)

	before := f.market(mkt2)
	_, err := f.liquidate(alice, mkt)
	f.ErrorIs(err, pledgeway.ErrHeld)
	f.Equal(before, f.market(mkt2))
	f.EqualValues(1_000, f.of(before.Custody, silver))
	f.NoError(f.deposit(bob, mkt, 100))
	f.ErrorIs(f.borrow(bob, mkt, 100), pledgeway.ErrHeld)
	f.NoError(f.withdraw(bob, mkt, 100))
	f.NoError(f.repay(alice, mkt, 10_000))
	f.NoError(f.deposit(alice, mkt, 10))

	_, err = f.liquidate(alice, mkt2)
	f.NoError(err)
	f.EqualValues(1_010, f.of(f.market(mkt).Custody, gold))
	f.sound()

	// A market cannot name another one's queue.
	c := config("acme/q2")
	_, err = f.msg.ProposeConfig(f.ctx, &types.MsgProposeConfig{Owner: owner, Market: mkt, Config: c})
	f.ErrorIs(err, pledgeway.ErrNotAllowed)
}

// A budget that other failing loans have used up, or that is smaller than one
// sale, delays no liquidation. The state of the scope still stops all of them.
func TestABudgetDelaysNoLiquidation(t *testing.T) {
	f := setup(t)
	f.throughput = 1_000
	f.open(mkt2, "acme/q2", silver, 0)
	f.prices.Set(f.ctx, silver, usd, 100, 0)
	f.loan(bob, mkt2, 1_000, 60_000)
	f.loan(alice, mkt2, 5_000, 300_000)
	f.bid("acme/q2", 0, 1_000_000)
	f.advance(delay)
	f.prices.Set(f.ctx, silver, usd, 60, 0)

	r, err := f.liquidate(bob, mkt2)
	f.NoError(err)
	f.Equal(n(1_000), r.Seized)
	used, err := f.risk.K.Usages.Get(f.ctx, collections.Join(scopeOf(mkt2), "throughput"))
	f.NoError(err)
	f.Equal(n(1_000), used.Taken(), "the budget still records what is sold")

	live := f.ctx
	f.ctx, _ = live.CacheContext()
	f.risk.Trip(t, f.ctx, scopeOf(mkt2), risktypes.State_STATE_RESTRICTED)
	_, err = f.liquidate(alice, mkt2)
	f.ErrorIs(err, pledgeway.ErrHeld)
	f.Equal([]int64{5_000, 300_000, 0}, f.position(alice, mkt2))

	f.ctx = live
	r, err = f.liquidate(alice, mkt2)
	f.NoError(err)
	f.Equal(n(5_000), r.Seized)
	f.sound()
}

// The budget records all that is sold, whether it fits or not, so a trigger on
// it sees the largest sales. It trips new loans here and leaves sales alone.
func TestTheBudgetRecordsEverySaleInFull(t *testing.T) {
	for _, budget := range []int64{1, 1_000, 5_999, 6_000, 1_000_000} {
		f := setup(t)
		f.throughput, f.breaker = budget, 5_500
		f.open(mkt2, "acme/q2", silver, 0)
		f.prices.Set(f.ctx, silver, usd, 100, 0)
		f.loan(bob, mkt2, 1_000, 60_000)
		f.loan(alice, mkt2, 5_000, 300_000)
		f.bid("acme/q2", 0, 1_000_000)
		f.advance(delay)
		f.prices.Set(f.ctx, silver, usd, 60, 0)
		state := func() risktypes.State {
			d, err := f.risk.K.Check(f.ctx, risktypes.Request{Scope: scopeOf(mkt2), Action: types.ActionWithdrawMargin, Operation: "x"})
			f.NoError(err)
			return d.State
		}
		for i, who := range []string{bob, alice} {
			f.Equal(risktypes.State_STATE_NORMAL, state())
			_, err := f.liquidate(who, mkt2)
			f.NoError(err)
			used, err := f.risk.K.Usages.Get(f.ctx, collections.Join(scopeOf(mkt2), "throughput"))
			f.NoError(err)
			f.Equal([]sdkmath.Int{n(1_000), n(6_000)}[i], used.Taken(), "a budget of %d", budget)
		}
		f.Equal(risktypes.State_STATE_RESTRICTED, state(), "a budget of %d", budget)
		f.sound()
	}
}

func TestNoLoanWithoutAScope(t *testing.T) {
	f := setup(t)
	_, err := f.qmsg.CreateQueue(f.ctx, &queuetypes.MsgCreateQueue{Owner: owner, Id: "acme/q3", Terms: queuetypes.Terms{
		Market: "acme/new", Handler: types.ModuleName, CollateralDenom: gold, SettlementDenom: usd, DiscountsBps: []uint32{0}, ActivationDelaySeconds: delay, MinBid: n(1), MaxSlotsPerFill: 1,
	}})
	f.NoError(err)
	_, err = f.msg.CreateMarket(f.ctx, &types.MsgCreateMarket{Owner: owner, RiskAuthority: riskAuth, Id: "acme/new", Terms: terms(gold), Config: config("acme/q3")})
	f.NoError(err)
	_, err = f.msg.Supply(f.ctx, &types.MsgSupply{Lender: lender, OperationId: f.op(), Market: "acme/new", Amount: n(1_000)})
	f.NoError(err)
	f.NoError(f.deposit(alice, "acme/new", 100))
	err = f.borrow(alice, "acme/new", 500)
	f.ErrorIs(err, pledgeway.ErrHeld)
	f.Equal([]string{market.ReasonScopeMissing}, pledgeway.Reasons(err))
	f.NoError(f.withdraw(alice, "acme/new", 100))
}

// MR2: a partial fill repays what the bids paid, once.
func TestPartialLiquidationRepaysOnce(t *testing.T) {
	f := setup(t)
	f.loan(alice, mkt, 1_000, 60_000)
	f.bid("acme/q1", 0, 7_600)
	f.advance(delay)
	_, err := f.liquidate(alice, mkt)
	f.ErrorIs(err, pledgeway.ErrState, "60 % is healthy")
	f.quote(76)

	msg := &types.MsgLiquidate{Liquidator: keep, OperationId: "liq", Market: mkt, Borrower: alice, MinRepay: n(0), MaxCollateral: n(0)}
	r, err := f.msg.Liquidate(f.ctx, msg)
	f.NoError(err)
	// 7,600 buy 100 units. 76 go to the caller and 38 to the reserve.
	f.Equal([]string{"100", "7486", "76", "0"}, []string{r.Seized.String(), r.Repaid.String(), r.Fee.String(), r.Deficit.String()})
	f.Equal([]int64{900, 52_514, 0}, f.position(alice, mkt))
	f.EqualValues(76, f.of(keep, usd))
	m := f.market(mkt)
	f.Equal(n(38), m.Reserve)
	f.Equal(n(1_000_000-60_000+7_486), m.Cash)

	again, err := f.msg.Liquidate(f.ctx, msg)
	f.NoError(err)
	f.Equal(r, again)
	f.Equal([]int64{900, 52_514, 0}, f.position(alice, mkt))
	_, err = f.liquidate(alice, mkt)
	f.ErrorIs(err, pledgeway.ErrInsufficient, "no bid is left")
	f.Equal([]int64{900, 52_514, 0}, f.position(alice, mkt))
	f.EqualValues(1, f.market(mkt).LastLiquidation)
	f.sound()
}

// MR2: the close factor bounds one liquidation, and it improves the position.
func TestCloseFactor(t *testing.T) {
	f := setup(t)
	f.loan(alice, mkt, 1_000, 60_000)
	f.bid("acme/q1", 1, 1_000_000)
	f.advance(delay)
	f.quote(75)
	r, err := f.liquidate(alice, mkt)
	f.NoError(err)
	f.True(r.Repaid.GTE(n(30_000)) && r.Repaid.LT(n(30_075)), r.Repaid)
	p, err := f.qry.Position(f.ctx, &types.QueryPositionRequest{Market: mkt, Borrower: alice})
	f.NoError(err)
	f.Less(p.Health.LtvBps, uint32(8_000))

	// Sold in parts, so that each one fits into a small budget.
	f.blocks(1)
	f.quote(60)
	small := &types.MsgLiquidate{Liquidator: keep, OperationId: f.op(), Market: mkt, Borrower: alice, MinRepay: n(0), MaxCollateral: n(10)}
	r, err = f.msg.Liquidate(f.ctx, small)
	f.NoError(err)
	f.Equal(n(10), r.Seized)
	small.OperationId, small.MinRepay = f.op(), n(10_000)
	_, err = f.msg.Liquidate(f.ctx, small)
	f.ErrorIs(err, pledgeway.ErrInsufficient, "less than the caller's bound")
	f.sound()
}

// MR2: a gap through the collateral's value draws the reserve up to its limit
// and records the rest as the lender's loss, which stops new loans.
func TestShortfallFollowsTheWaterfall(t *testing.T) {
	f := setup(t)
	f.loan(alice, mkt, 1_000, 60_000)
	f.NoError(f.deposit(bob, mkt, 1_000))
	_, err := f.msg.FundReserve(f.ctx, &types.MsgFundReserve{Payer: owner, OperationId: f.op(), Market: mkt, Amount: n(5_000)})
	f.NoError(err)
	f.quote(50)
	f.EqualValues(10_000, f.mark(alice, mkt), "no bid is there, and the expected loss is on record")
	err = f.borrow(bob, mkt, 100)
	f.ErrorIs(err, pledgeway.ErrHeld)
	f.Equal([]string{types.ReasonImpaired}, pledgeway.Reasons(err))

	f.bid("acme/q1", 2, 1_000_000)
	f.advance(delay)
	r, err := f.liquidate(alice, mkt)
	f.NoError(err)
	// 45,000 less 450 and 225 repay 44,325. Of 15,675 the reserve pays 300.
	f.Equal([]string{"1000", "44325", "15375"}, []string{r.Seized.String(), r.Repaid.String(), r.Deficit.String()})
	l := f.last(mkt)
	f.Equal(n(15_675), l.Shortfall)
	f.Equal(n(300), l.ReserveDraw)
	f.Equal([]int64{0, 0, 0}, f.position(alice, mkt))
	m := f.market(mkt)
	f.Equal(n(5_000+225-300), m.Reserve)
	f.Equal(n(15_375), m.Deficit)
	f.True(m.Impaired.IsZero())
	f.sound()

	f.quote(100)
	err = f.borrow(bob, mkt, 100)
	f.Equal([]string{types.ReasonDeficit}, pledgeway.Reasons(err))
	_, err = f.msg.CoverDeficit(f.ctx, &types.MsgCoverDeficit{Payer: owner, OperationId: f.op(), Market: mkt, Amount: n(15_376)})
	f.ErrorIs(err, pledgeway.ErrInsufficient)
	_, err = f.msg.CoverDeficit(f.ctx, &types.MsgCoverDeficit{Payer: owner, OperationId: f.op(), Market: mkt, Amount: n(15_375)})
	f.NoError(err)
	f.NoError(f.borrow(bob, mkt, 100))
	f.Equal(n(15_375), f.market(mkt).DeficitTotal)
	f.restart()
	f.sound()
}

// MR2: whatever fails in the middle of a liquidation leaves nothing behind.
func TestFailedFillLeavesNothing(t *testing.T) {
	f := setup(t)
	f.loan(alice, mkt, 1_000, 60_000)
	f.bid("acme/q1", 0, 1_000_000)
	f.advance(delay)
	f.quote(70)
	market, queue := f.state()
	fails := func(want error) {
		t.Helper()
		_, err := f.liquidate(alice, mkt)
		f.ErrorIs(err, want)
		m, q := f.state()
		f.Equal(market, m)
		f.Equal(queue, q)
	}
	broken := errors.New("the transfer failed")
	for _, account := range []string{f.market(mkt).Custody, queue.Queues[0].Custody, keep} {
		f.bank.Fail[account] = broken
		fails(broken)
		delete(f.bank.Fail, account)
	}
	f.bank.Short = 1
	fails(pledgeway.ErrInsufficient)
	f.bank.Short = 0
	// A denom's send hook that uses the market in the middle of a sale cannot
	// move anything, and what it broke is undone.
	f.bank.Hook = func(ctx sdk.Context) error {
		f.bank.Hook = nil
		_, err := f.msg.Liquidate(ctx, &types.MsgLiquidate{Liquidator: keep, OperationId: "nested", Market: mkt, Borrower: alice, MinRepay: n(0), MaxCollateral: n(0)})
		return err
	}
	fails(pledgeway.ErrInsufficient)
	f.policy.Refuse[pledgeway.ChainScope] = pledgeway.ErrDenied
	fails(pledgeway.ErrDenied)
	delete(f.policy.Refuse, pledgeway.ChainScope)
	_, err := f.liquidate(alice, mkt)
	f.NoError(err)
	f.sound()
}

// MR3: a split and a delisting, each applied once, across restarts.
func TestCorporateActionAndDelisting(t *testing.T) {
	f := setup(t)
	f.loan(alice, mkt, 1_000, 60_000)
	f.loan(bob, mkt, 1_000, 40_000)
	now := f.ctx.BlockTime().Unix()
	propose := func(kind types.EventKind, num, den uint64, at int64) (*types.MsgProposeEventResponse, error) {
		return f.msg.ProposeEvent(f.ctx, &types.MsgProposeEvent{Owner: owner, Market: mkt, Kind: kind, Num: num, Den: den, EffectiveUnixTime: at, Reference: "notice-1"})
	}
	e, err := propose(types.EventKind_EVENT_KIND_ADJUST, 2, 1, now+100)
	f.NoError(err)
	_, err = propose(types.EventKind_EVENT_KIND_DELIST, 0, 0, now+100)
	f.ErrorIs(err, pledgeway.ErrState, "one event at a time")
	approve := func(signer string, event uint64, commitment []byte) error {
		_, err := f.msg.ApproveEvent(f.ctx, &types.MsgApproveEvent{SettlementAuthority: signer, Market: mkt, Event: event, Commitment: commitment})
		return err
	}
	f.ErrorIs(approve(owner, e.Event, e.Commitment), pledgeway.ErrUnauthorized)
	f.ErrorIs(approve(settleAuth, e.Event, []byte("another")), pledgeway.ErrConflict)
	f.NoError(approve(settleAuth, e.Event, e.Commitment))
	_, err = f.msg.CancelEvent(f.ctx, &types.MsgCancelEvent{Signer: owner, Market: mkt, Event: e.Event})
	f.ErrorIs(err, pledgeway.ErrUnauthorized, "the owner cannot take back what was approved")
	f.restart()

	// The split halves the price of a unit, and a price from before it is not
	// used for the units after it.
	f.advance(100)
	f.Equal([]string{"2", "1"}, []string{f.market(mkt).UnitNum.String(), f.market(mkt).UnitDen.String()})
	_, err = f.liquidate(alice, mkt)
	f.Equal([]string{market.ReasonPriceStale}, pledgeway.Reasons(err))
	f.quote(50)
	_, err = f.liquidate(alice, mkt)
	f.ErrorIs(err, pledgeway.ErrState, "nobody's position changed")
	f.restart()
	f.advance(1)
	f.Equal("2", f.market(mkt).UnitNum.String(), "applied once")
	f.ErrorIs(approve(settleAuth, e.Event, e.Commitment), pledgeway.ErrState)

	d, err := propose(types.EventKind_EVENT_KIND_DELIST, 0, 0, f.ctx.BlockTime().Unix()+100)
	f.NoError(err)
	f.NoError(approve(settleAuth, d.Event, d.Commitment))
	f.advance(100)
	f.Equal(types.Lifecycle_LIFECYCLE_SETTLEMENT_ONLY, f.market(mkt).Lifecycle)
	err = f.borrow(bob, mkt, 100)
	f.ErrorIs(err, pledgeway.ErrState)
	f.Equal([]string{types.ReasonLifecycle}, pledgeway.Reasons(err))
	_, err = f.msg.SetFinalPrice(f.ctx, &types.MsgSetFinalPrice{SettlementAuthority: settleAuth, Market: mkt, Mantissa: n(1), Scale: 0})
	f.ErrorIs(err, pledgeway.ErrState, "the algorithm goes first")
	f.restart()

	f.advance(1)
	f.quote(25)
	f.advance(1)
	m := f.market(mkt)
	f.Equal(types.Lifecycle_LIFECYCLE_SETTLED, m.Lifecycle)
	f.Equal(n(25), m.FinalPrice.Mantissa)
	f.quote(500)
	f.advance(1)
	f.Equal(n(25), f.market(mkt).FinalPrice.Mantissa, "the final price is pinned")

	settle := func(signer, borrower string) error {
		_, err := f.msg.SettlePosition(f.ctx, &types.MsgSettlePosition{Signer: signer, Market: mkt, Borrower: borrower})
		return err
	}
	f.ErrorIs(settle(keep, alice), pledgeway.ErrUnauthorized)
	f.ErrorIs(f.withdraw(bob, mkt, 1), pledgeway.ErrState, "a debt is still open")
	f.NoError(settle(bob, bob))
	// 40,000 at 50 a unit are 800 units.
	f.Equal([]int64{200, 0, 0}, f.position(bob, mkt))
	f.restart()
	f.NoError(f.withdraw(bob, mkt, 200))
	f.advance(500)
	f.NoError(settle(keep, alice))
	f.ErrorIs(settle(keep, alice), pledgeway.ErrState, "settled once")
	// 60,000 against 50,000.
	f.Equal(n(10_000), f.last(mkt).Shortfall)
	m = f.market(mkt)
	f.Equal([]string{"1800", "90000", "10000", "0"}, []string{m.Inventory.String(), m.InventoryValue.String(), m.Deficit.String(), m.Debt.String()})
	f.sound()

	f.restart()
	_, err = f.msg.Redeem(f.ctx, &types.MsgRedeem{Lender: lender, OperationId: f.op(), Market: mkt, Amount: m.Cash, Inventory: true})
	f.NoError(err)
	m = f.market(mkt)
	f.Equal(m.Deficit, m.Supplied, "only the loss is left")
	f.EqualValues(1_800, f.of(lender, gold))
	f.Zero(f.of(m.Custody, usd))
	f.Zero(f.of(m.Custody, gold))
	f.sound()
}

func TestFinalPriceFromTheAuthorityAfterTheDeadline(t *testing.T) {
	f := setup(t)
	f.loan(alice, mkt, 1_000, 60_000)
	r, err := f.msg.ProposeEvent(f.ctx, &types.MsgProposeEvent{Owner: owner, Market: mkt, Kind: types.EventKind_EVENT_KIND_DELIST, EffectiveUnixTime: f.ctx.BlockTime().Unix() + 10, Reference: "x"})
	f.NoError(err)
	_, err = f.msg.ApproveEvent(f.ctx, &types.MsgApproveEvent{SettlementAuthority: settleAuth, Market: mkt, Event: r.Event, Commitment: r.Commitment})
	f.NoError(err)
	f.advance(1_009)
	set := func(signer string) error {
		_, err := f.msg.SetFinalPrice(f.ctx, &types.MsgSetFinalPrice{SettlementAuthority: signer, Market: mkt, Mantissa: n(80), Scale: 0})
		return err
	}
	f.ErrorIs(set(settleAuth), pledgeway.ErrState)
	f.advance(1)
	f.quote(100)
	f.advance(1)
	f.Equal(types.Lifecycle_LIFECYCLE_SETTLEMENT_ONLY, f.market(mkt).Lifecycle, "a price after the deadline does not count")
	f.ErrorIs(set(owner), pledgeway.ErrUnauthorized)
	f.NoError(set(settleAuth))
	f.ErrorIs(set(settleAuth), pledgeway.ErrState)
	f.NoError(f.repay(alice, mkt, 60_000))
	f.NoError(f.withdraw(alice, mkt, 1_000))
	f.sound()
}

// An event that nobody approved in time never happens.
func TestUnapprovedEventLapses(t *testing.T) {
	f := setup(t)
	_, err := f.msg.ProposeEvent(f.ctx, &types.MsgProposeEvent{Owner: owner, Market: mkt, Kind: types.EventKind_EVENT_KIND_ADJUST, Num: 3, Den: 1, EffectiveUnixTime: f.ctx.BlockTime().Unix() + 10, Reference: "x"})
	f.NoError(err)
	f.advance(10)
	r, err := f.qry.Events(f.ctx, &types.QueryEventsRequest{Market: mkt})
	f.NoError(err)
	f.Equal(types.EventState_EVENT_STATE_CANCELLED, r.Events[0].State)
	f.Equal(n(1), f.market(mkt).UnitNum)
	f.sound()
}

func TestConfigNeedsApprovalAndNotice(t *testing.T) {
	f := setup(t)
	f.loan(alice, mkt, 1_000, 60_000)
	c := config("acme/q1")
	c.Version, c.BorrowLtvBps, c.LiquidationLtvBps = 77, 4_000, 5_000
	p, err := f.msg.ProposeConfig(f.ctx, &types.MsgProposeConfig{Owner: owner, Market: mkt, Config: c})
	f.NoError(err)
	f.EqualValues(2, p.Version, "the version is assigned")
	approve := func(signer string, commitment []byte, height int64) error {
		_, err := f.msg.ApproveConfig(f.ctx, &types.MsgApproveConfig{RiskAuthority: signer, Market: mkt, Commitment: commitment, EffectiveHeight: height})
		return err
	}
	h := f.ctx.BlockHeight() + 10
	f.ErrorIs(approve(owner, p.Commitment, h), pledgeway.ErrUnauthorized)
	f.ErrorIs(approve(riskAuth, []byte("another"), h), pledgeway.ErrConflict)
	f.ErrorIs(approve(riskAuth, p.Commitment, h-1), pledgeway.ErrLimit)
	f.NoError(approve(riskAuth, p.Commitment, h))
	f.restart()
	f.blocks(9)
	f.EqualValues(1, f.market(mkt).Config.Version)
	_, err = f.liquidate(alice, mkt)
	f.ErrorIs(err, pledgeway.ErrState)
	f.blocks(1)
	f.EqualValues(2, f.market(mkt).Config.Version)
	_, err = f.liquidate(alice, mkt)
	f.ErrorIs(err, pledgeway.ErrInsufficient, "open risk is under the new rules, and no bid is there")

	c.MaxDiscountBps = 1_500
	_, err = f.msg.ProposeConfig(f.ctx, &types.MsgProposeConfig{Owner: owner, Market: mkt, Config: c})
	f.ErrorIs(err, pledgeway.ErrNotAllowed, "a sale could make a position worse")
	f.sound()
}

// The scope hears of a loss, stops the market, and lets it go on only after
// the records were compared with custody.
func TestObservationsTripAndRecover(t *testing.T) {
	f := setup(t)
	f.loan(alice, mkt, 1_000, 60_000)
	f.NoError(f.deposit(bob, mkt, 1_000))
	f.bid("acme/q1", 0, 1_000_000)
	f.advance(delay)
	f.quote(50)
	f.advance(1)
	_, err := f.liquidate(alice, mkt)
	f.NoError(err)
	r, err := f.msg.Observe(f.ctx, &types.MsgObserve{Signer: keep, Market: mkt})
	f.NoError(err)
	f.Equal([]string{types.SignalCustodyGap, types.SignalDeficit}, r.Signals, "the scope has no price signal")
	_, err = f.msg.Observe(f.ctx, &types.MsgObserve{Signer: keep, Market: mkt})
	f.ErrorIs(err, pledgeway.ErrState)
	m := f.market(mkt)
	_, err = f.msg.CoverDeficit(f.ctx, &types.MsgCoverDeficit{Payer: owner, OperationId: f.op(), Market: mkt, Amount: m.Deficit})
	f.NoError(err)
	f.ErrorIs(f.borrow(bob, mkt, 100), pledgeway.ErrHeld)
	f.NoError(f.withdraw(bob, mkt, 10), "exits go on")

	f.advance(1)
	_, err = f.msg.Observe(f.ctx, &types.MsgObserve{Signer: keep, Market: mkt})
	f.NoError(err)
	s, err := f.msg.Reconcile(f.ctx, &types.MsgReconcile{Signer: keep, Market: mkt})
	f.NoError(err)
	id, err := f.risk.Recover(t, f.ctx, scopeOf(mkt), s.Commitment, 1)
	f.NoError(err)
	f.blocks(2)
	f.NoError(f.risk.Finalize(f.ctx, id))
	f.NoError(f.borrow(bob, mkt, 100))

	// Coins that vanish from custody stop payments and the reconciliation.
	f.bank.Add(f.ctx, markettest.Addr(m.Custody), gold, n(-1))
	f.ErrorIs(f.withdraw(bob, mkt, 10), pledgeway.ErrInsufficient)
	_, err = f.msg.Reconcile(f.ctx, &types.MsgReconcile{Signer: keep, Market: mkt})
	f.ErrorIs(err, pledgeway.ErrInsufficient)
	_, err = f.msg.Observe(f.ctx, &types.MsgObserve{Signer: keep, Market: mkt})
	f.NoError(err)
	f.Error(f.k.CheckInvariant(f.ctx))
}

func TestOnlyGovernanceSetsTheLimits(t *testing.T) {
	f := setup(t)
	p := types.DefaultParams()
	p.MaxPageSize = 7
	_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: owner, Params: p})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	_, err = f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: p})
	f.NoError(err)
}

// Small sales of a position have to grow, and never keep away one as large as
// the market sells at once.
func TestSmallSalesDoNotShieldAPosition(t *testing.T) {
	f := setup(t)
	f.loan(alice, mkt, 1_000, 60_000)
	f.bid("acme/q1", 0, 10_000_000)
	f.advance(delay)
	f.quote(75)
	sell := func(most int64) error {
		_, err := f.msg.Liquidate(f.ctx, &types.MsgLiquidate{Liquidator: alice, OperationId: f.op(), Market: mkt, Borrower: alice, MinRepay: n(0), MaxCollateral: n(most)})
		return err
	}
	f.NoError(sell(1))
	for range 200 {
		err := sell(1)
		f.ErrorIs(err, pledgeway.ErrLimit)
		f.Equal([]string{types.ReasonRepeated}, pledgeway.Reasons(err))
	}
	_, err := f.liquidate(alice, mkt)
	f.NoError(err)
	f.Greater(f.last(mkt).Repaid.Int64(), int64(29_000))
	// It is still too much at a lower price, in the same block.
	f.quote(65)
	f.restart()
	f.ErrorIs(sell(1), pledgeway.ErrLimit)
	_, err = f.liquidate(alice, mkt)
	f.NoError(err)
	f.sound()
}

func TestConfigsThatOnlySellCrumbsAreRefused(t *testing.T) {
	f := setup(t)
	for name, edit := range map[string]func(c *types.Config){
		"close factor": func(c *types.Config) { c.CloseFactorBps = types.MinCloseFactorBps - 1 },
		"partial":      func(c *types.Config) { c.MinPartialRepay = n(9) },
	} {
		c := config("acme/q1")
		edit(&c)
		f.Error(c.Validate(types.DefaultParams()), name)
	}
	c := config("acme/q1")
	c.CloseFactorBps, c.MinPartialRepay = types.MinCloseFactorBps, n(10)
	f.NoError(c.Validate(types.DefaultParams()))
}

func TestGenesisRefusesWhatDoesNotAddUp(t *testing.T) {
	f := setup(t)
	f.loan(alice, mkt, 1_000, 60_000)
	f.loan(bob, mkt, 1_000, 50_000)
	f.bid("acme/q1", 0, 10_000_000)
	f.advance(delay)
	f.quote(50)
	_, err := f.liquidate(alice, mkt)
	f.NoError(err)
	f.EqualValues(0, f.mark(bob, mkt))
	for name, change := range map[string]func(*types.GenesisState){
		"a hidden loss":        func(g *types.GenesisState) { g.Markets[0].Deficit = n(0) },
		"a smaller loss":       func(g *types.GenesisState) { g.Markets[0].Deficit, g.Markets[0].DeficitTotal = n(1), n(1) },
		"a smaller debt":       func(g *types.GenesisState) { g.Positions[0].Debt = n(1) },
		"more collateral":      func(g *types.GenesisState) { g.Positions[0].Collateral = n(100_000) },
		"a lost position":      func(g *types.GenesisState) { g.Positions = nil },
		"a lost liquidation":   func(g *types.GenesisState) { g.Liquidations = nil },
		"an unknown config":    func(g *types.GenesisState) { g.Markets[0].Config.BorrowLtvBps++ },
		"a settlement at once": func(g *types.GenesisState) { g.Markets[0].Lifecycle = types.Lifecycle_LIFECYCLE_SETTLED },
	} {
		g, _ := f.state()
		change(g)
		f.Error(g.Validate(), name)
	}
}
