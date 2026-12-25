package keeper_test

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	risktypes "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
	"github.com/terra-money/core/v2/x/vaults/vaultstest"
)

// member is a new account with its own margin in a market.
func (f *fixture) member(name, id string, money, margin int64) account {
	f.t.Helper()
	a := vaultstest.NewAccount(name)
	f.NoError(f.bank.SendCoins(f.ctx, markettest.Addr(owner), markettest.Addr(a.Addr), sdkCoins(money)))
	f.NoError(f.deposit(a, id, margin))
	return a
}

// sellAny liquidates as much as is allowed of the lots a position had when the
// message was signed.
func (f *fixture) sellAny(who, taker account, id string, had int64, price uint64) (types.Liquidation, error) {
	f.t.Helper()
	side := types.Side_SIDE_BUY
	if had < 0 {
		side = types.Side_SIDE_SELL
	}
	lots := uint64(max(had, -had))
	res, err := f.msg.Liquidate(f.ctx, &types.MsgLiquidate{Liquidator: keep, OperationId: f.op(), Market: id, Trader: who.Addr,
		OrderId: f.order(taker, id, side, lots, price), Lots: lots, MinLots: 1, Price: price})
	if err != nil {
		return types.Liquidation{}, err
	}
	return res.Liquidation, nil
}

// TestSmallSalesDelayNoLargeOne liquidates many positions of one lot and many
// single lots of a large position first. The large one still goes in the same
// block, with a message that was signed before all that.
func TestSmallSalesDelayNoLargeOne(t *testing.T) {
	f := setup(t)
	f.NoError(f.deposit(bob, mkt, 200_000_000))
	f.NoError(f.deposit(carol, mkt, 200_000_000))
	large := f.member("large", mkt, 200_000_000, 101_100_000)
	f.NoError(f.trade(large, bob, mkt, 10_000, 10_000))
	var dust []account
	for i := range 250 {
		a := f.member(fmt.Sprint("dust", i), mkt, 11_000, 10_150)
		f.NoError(f.trade(a, bob, mkt, 1, 10_000))
		dust = append(dust, a)
	}
	f.advanceWith(5, func() { f.quote(9_440) })
	for _, a := range dust {
		_, err := f.liquidate(a, bob, mkt, 1, 9_440)
		f.NoError(err)
	}
	for range 50 {
		_, err := f.liquidate(large, bob, mkt, 1, 9_440)
		f.NoError(err)
	}
	f.refused(pledgeway.ErrLimit, func() error { _, err := f.liquidate(large, carol, mkt, 2_500, 9_440); return err })
	l, err := f.sellAny(large, carol, mkt, 10_000, 9_440)
	f.NoError(err)
	f.EqualValues(2_488, l.Lots, "a quarter of 9,950")
	f.False(f.position(large, mkt).Liquidatable)
	f.sound()

	// An order that others used is no obstacle either, and min_lots is kept.
	f.advanceWith(5, func() { f.quote(9_200) })
	order := f.order(carol, mkt, types.Side_SIDE_BUY, 1_000, 9_200)
	_, err = f.settle(mkt, types.Match{FillId: f.op(), Lots: 10, Price: 9_200, BuyOrder: order, SellOrder: f.order(bob, mkt, types.Side_SIDE_SELL, 10, 9_200)})
	f.NoError(err)
	msg := &types.MsgLiquidate{Liquidator: keep, OperationId: f.op(), Market: mkt, Trader: large.Addr, OrderId: order, Lots: 1_000, MinLots: 991, Price: 9_200}
	f.refused(pledgeway.ErrLimit, func() error { _, err := f.msg.Liquidate(f.ctx, msg); return err })
	msg.MinLots = 990
	res, err := f.msg.Liquidate(f.ctx, msg)
	f.NoError(err)
	f.EqualValues(990, res.Liquidation.Lots)
	f.restart()
	f.sound()
}

// TestSmallestPosition keeps trades from leaving less than a position may have.
func TestSmallestPosition(t *testing.T) {
	f := setup(t)
	c := config()
	c.MinPositionLots = 10
	f.open(mkt2, idx2, c, 1_000_000)
	for _, a := range []account{alice, bob, carol, dave} {
		f.NoError(f.deposit(a, mkt2, 10_000_000))
	}
	f.refused(pledgeway.ErrLimit, func() error { return f.trade(alice, bob, mkt2, 9, 10_000) })
	f.NoError(f.trade(alice, bob, mkt2, 100, 10_000))
	f.refused(pledgeway.ErrLimit, func() error { return f.trade(carol, bob, mkt2, 9, 10_000) })
	f.refused(pledgeway.ErrLimit, func() error { return f.trade(bob, alice, mkt2, 91, 10_000) })
	f.refused(pledgeway.ErrLimit, func() error { return f.trade(bob, alice, mkt2, 109, 10_000) })
	f.NoError(f.trade(bob, alice, mkt2, 90, 10_000))
	f.NoError(f.trade(bob, alice, mkt2, 10, 10_000))
	f.Zero(f.lots(alice, mkt2))

	// A part that would leave less than 10 of 12 lots is all of them.
	weak := f.member("weak", mkt2, 1_000_000, 121_300)
	f.NoError(f.trade(weak, bob, mkt2, 12, 10_000))
	f.quoteOf(idx2, 9_300)
	l, err := f.sellAny(weak, carol, mkt2, 12, 9_300)
	f.NoError(err)
	f.EqualValues(12, l.Lots)
	f.Zero(l.Shortfall.Int64())

	// Nor may a sale leave less, even when all may be sold.
	f.quoteOf(idx2, 10_000)
	weak = f.member("weaker", mkt2, 1_000_000, 121_300)
	f.NoError(f.trade(weak, bob, mkt2, 12, 10_000))
	f.quoteOf(idx2, 9_100)
	f.refused(pledgeway.ErrLimit, func() error { _, err := f.liquidate(weak, carol, mkt2, 11, 9_100); return err })
	f.refused(pledgeway.ErrLimit, func() error { _, err := f.liquidate(weak, carol, mkt2, 3, 9_100); return err })
	l, err = f.sellAny(weak, carol, mkt2, 11, 9_100)
	f.NoError(err)
	f.EqualValues(2, l.Lots, "all that leaves 10")
	_, err = f.sellAny(weak, carol, mkt2, 10, 9_100)
	f.NoError(err)
	f.Zero(f.lots(weak, mkt2))
	f.restart()
	f.sound()
}

// TestTheMinimumKeepsNobodyIn closes positions whose parts do not add up to the
// minimum, in every state of the scope and for every state up to which it
// permits a reduction. While nobody can open, only the scope decides whether
// they can. While somebody can, the minimum holds, and a whole position closes.
func TestTheMinimumKeepsNobodyIn(t *testing.T) {
	states := []risktypes.State{risktypes.State_STATE_NORMAL, risktypes.State_STATE_RESTRICTED, risktypes.State_STATE_EXIT_ONLY, risktypes.State_STATE_HALTED}
	for upTo, last := range states {
		for now, state := range states {
			for _, priced := range []bool{true, false} {
				f := empty(t)
				c := config()
				c.MinPositionLots = 10
				res, err := f.msg.CreateMarket(f.ctx, &types.MsgCreateMarket{Owner: owner, Id: mkt, Terms: terms(idx), Config: c})
				f.NoError(err)
				v := scopeVersion()
				for i := range v.Actions {
					if v.Actions[i].Name == types.ActionReduce {
						v.Actions[i] = markettest.Permit(types.ActionReduce, last)
					}
				}
				f.scope(mkt, v)
				f.quote(10_000)
				f.NoError(f.insure(mkt, 1_000_000))
				f.NoError(f.activate(mkt, res.Commitment))
				erin := f.member("erin", mkt, 2_000_000, 1_000_000)
				for _, a := range []account{alice, bob, carol, dave} {
					f.NoError(f.deposit(a, mkt, 1_000_000))
				}
				// Two are long 15 lots and three are short 10, by way of eve.
				eve := f.member("eve", mkt, 2_000_000, 1_000_000)
				for _, a := range []account{alice, bob} {
					f.NoError(f.trade(a, eve, mkt, 15, 10_000))
				}
				for _, a := range []account{carol, dave, erin} {
					f.NoError(f.trade(eve, a, mkt, 10, 10_000))
				}
				if state != risktypes.State_STATE_NORMAL {
					f.risk.Trip(t, f.ctx, scopeOf(mkt), state)
				}
				if !priced {
					f.ctx = f.ctx.WithBlockTime(f.ctx.BlockTime().Add(61 * time.Second))
				}
				leave := func() error {
					var matches []types.Match
					for _, x := range []struct {
						buyer, seller account
						lots          uint64
					}{{carol, alice, 10}, {dave, alice, 5}, {dave, bob, 5}, {erin, bob, 10}} {
						matches = append(matches, types.Match{FillId: f.op(), Lots: x.lots, Price: 10_000,
							BuyOrder: f.reduceOnly(x.buyer, mkt, types.Side_SIDE_BUY, x.lots, 10_000), SellOrder: f.reduceOnly(x.seller, mkt, types.Side_SIDE_SELL, x.lots, 10_000)})
					}
					_, err := f.settle(mkt, matches...)
					return err
				}
				if now > upTo {
					f.refused(pledgeway.ErrHeld, leave)
					continue
				}
				if state == risktypes.State_STATE_NORMAL && priced {
					f.refused(pledgeway.ErrLimit, leave)
					f.NoError(f.withLowInsurance(leave))
					f.NoError(f.trade(eve, alice, mkt, 15, 10_000), "a whole position")
					continue
				}
				f.NoError(leave(), "%s, permitted up to %s, with a price: %t", state, last, priced)
				f.Zero(f.market(mkt).Market.LongLots)
				f.sound()
			}
		}
	}
}

// withLowInsurance tries something in a market that has too little insurance to
// open anything, and drops it.
func (f *fixture) withLowInsurance(do func() error) error {
	f.t.Helper()
	saved := f.ctx
	defer func() { f.ctx = saved }()
	f.ctx, _ = saved.CacheContext()
	m, err := f.k.Markets.Get(f.ctx, mkt)
	f.NoError(err)
	m.Config.MinInsurance = m.Insurance.AddRaw(1)
	f.NoError(f.k.Markets.Set(f.ctx, mkt, m))
	return do()
}

// TestAUsedUpBudgetIsNoRestriction has a budget for new positions that others
// used up. That does not suspend the minimum.
func TestAUsedUpBudgetIsNoRestriction(t *testing.T) {
	f := empty(t)
	c := config()
	c.MinPositionLots = 10
	res, err := f.msg.CreateMarket(f.ctx, &types.MsgCreateMarket{Owner: owner, Id: mkt, Terms: terms(idx), Config: c})
	f.NoError(err)
	v := scopeVersion()
	for i := range v.Actions {
		if v.Actions[i].Name == types.ActionOpen {
			v.Actions[i].Budgets = []string{"new"}
		}
	}
	v.Budgets = []risktypes.Budget{markettest.Rolling("new", usd, 1_000_000, 5)}
	f.scope(mkt, v)
	f.quote(10_000)
	f.NoError(f.insure(mkt, 1_000_000))
	f.NoError(f.activate(mkt, res.Commitment))
	f.pair(alice, bob, mkt, 10, 1_000_000)
	f.NoError(f.deposit(carol, mkt, 1_000_000))
	f.refused(pledgeway.ErrHeld, func() error { return f.trade(carol, bob, mkt, 10, 10_000) })
	f.refused(pledgeway.ErrLimit, func() error { return f.trade(bob, alice, mkt, 9, 10_000) })
	f.risk.Trip(t, f.ctx, scopeOf(mkt), risktypes.State_STATE_RESTRICTED)
	f.NoError(f.trade(bob, alice, mkt, 9, 10_000), "with the budget used up and the market closed")
	f.sound()
}

// TestDustOfARestrictionDelaysNothing has a group with many positions close all
// but one lot of each while nothing can be opened. When the market is open
// again it can make no more of them, and they stop no liquidation: each one
// goes whole, to somebody without a position too, and the large one after them
// in the same block.
func TestDustOfARestrictionDelaysNothing(t *testing.T) {
	const count = 120
	f := setup(t)
	c := config()
	c.MinPositionLots = 10
	f.open(mkt2, idx2, c, 1_000_000)
	for _, a := range []account{bob, carol, dave} {
		f.NoError(f.deposit(a, mkt2, 200_000_000))
	}
	large := f.member("large", mkt2, 200_000_000, 50_550_000)
	f.NoError(f.trade(large, bob, mkt2, 5_000, 10_000))
	var longs, shorts []account
	for i := range count {
		a, b := f.member(fmt.Sprint("long", i), mkt2, 200_000, 101_500), f.member(fmt.Sprint("short", i), mkt2, 200_000, 101_500)
		f.NoError(f.trade(a, b, mkt2, 10, 10_000))
		longs, shorts = append(longs, a), append(shorts, b)
	}
	f.ctx = f.ctx.WithBlockTime(f.ctx.BlockTime().Add(61 * time.Second))
	for i, a := range longs {
		f.NoError(f.trade(shorts[i], a, mkt2, 9, 10_000))
	}
	f.advanceWith(5, func() { f.quoteOf(idx2, 10_000) })
	fresh := f.member("fresh", mkt2, 200_000_000, 100_000_000)
	for i, a := range longs[:3] {
		f.refused(pledgeway.ErrLimit, func() error { return f.trade(a, bob, mkt2, 1, 10_000) })
		f.refused(pledgeway.ErrLimit, func() error { return f.trade(fresh, a, mkt2, 1, 10_000) })
		f.refused(pledgeway.ErrLimit, func() error { return f.trade(shorts[i], fresh, mkt2, 1, 10_000) })
	}
	for _, a := range append(longs, shorts...) {
		_, err := f.withdraw(a, mkt2, 0)
		f.NoError(err)
	}
	f.advanceWith(5, func() { f.quoteOf(idx2, 9_440) })
	gas, before := f.ctx.GasMeter().GasConsumed(), f.balance(keep)
	for i, a := range longs {
		taker := carol
		if i < 5 {
			taker = f.member(fmt.Sprint("taker", i), mkt2, 200_000, 100_000)
		}
		l, err := f.sellAny(a, taker, mkt2, 1, 9_440)
		f.NoError(err)
		f.Zero(l.Shortfall.Int64())
		f.Zero(f.lots(a, mkt2))
	}
	gas = (f.ctx.GasMeter().GasConsumed() - gas) / count
	t.Logf("%d positions of one lot, sold for %d gas each. The keeper gets %d for all", count, gas, f.balance(keep)-before)
	for f.position(large, mkt2).Liquidatable {
		_, err := f.sellAny(large, carol, mkt2, 5_000, 9_440)
		f.NoError(err)
	}
	f.Zero(f.market(mkt2).Market.InsuranceDrawn.Int64())
	f.sound()
}

// TestANewTakerGetsWhatMayBeSold has takers without a position. They can take
// all that may be sold of a small position, and no smaller part.
func TestANewTakerGetsWhatMayBeSold(t *testing.T) {
	for _, had := range []uint64{10, 14, 20, 30, 60} {
		f := setup(t)
		c := config()
		c.MinPositionLots = 10
		f.open(mkt2, idx2, c, 1_000_000)
		f.NoError(f.deposit(bob, mkt2, 10_000_000))
		f.NoError(f.deposit(carol, mkt2, 10_000_000))
		weak := f.member("weak", mkt2, 10_000_000, int64(had)*10_150)
		f.NoError(f.trade(weak, bob, mkt2, had, 10_000))
		f.quoteOf(idx2, 9_300)
		part := (had + 3) / 4
		if had-part < 10 {
			part = had
		}
		if part > 1 && part <= 10 {
			f.refused(pledgeway.ErrLimit, func() error { _, err := f.liquidate(weak, carol, mkt2, part-1, 9_300); return err })
		}
		_, err := f.liquidate(weak, carol, mkt2, part, 9_300)
		f.NoError(err, "%d of %d lots", part, had)
		f.EqualValues(part, f.lots(carol, mkt2))
		if part < 10 {
			f.refused(pledgeway.ErrLimit, func() error { return f.trade(carol, bob, mkt2, 1, 9_300) })
		}
		f.NoError(f.trade(bob, carol, mkt2, part, 9_300))

		// Somebody with a position on the other side cannot be left with less.
		if part < 10 {
			f.NoError(f.deposit(dave, mkt2, 10_000_000))
			f.NoError(f.trade(dave, carol, mkt2, 10, 9_300))
			f.quoteOf(idx2, 9_250)
			f.refused(pledgeway.ErrLimit, func() error { _, err := f.liquidate(weak, carol, mkt2, (had-part+3)/4, 9_250); return err })
		}
		f.sound()
	}
}

// TestActivationNeedsLiquidations refuses a market whose smallest positions or
// largest losses nobody could liquidate, and says what is missing.
func TestActivationNeedsLiquidations(t *testing.T) {
	f := setup(t)
	c := config()
	c.MinPositionLots, c.LiquidationCost = 0, n(400)
	res := f.create(mkt2, idx2, c)
	f.NoError(f.insure(mkt2, 1_000_000))
	f.quoteOf(idx2, 10_000)
	// Half a percent of a lot at half the index is 250. A sale of 2 lots pays,
	// and the smallest position of which a quarter is 2 lots has 5.
	err := f.refused(pledgeway.ErrNotAllowed, func() error { return f.activate(mkt2, res.Commitment) })
	f.ErrorContains(err, "must be at least 5")

	next := func(change func(*types.Config)) error {
		c := config()
		c.MinPositionLots, c.LiquidationCost = 5, n(400)
		change(&c)
		p, err := f.msg.ProposeConfig(f.ctx, &types.MsgProposeConfig{Owner: owner, Market: mkt, Config: c})
		f.NoError(err)
		_, err = f.msg.ApproveConfig(f.ctx, &types.MsgApproveConfig{RiskAuthority: riskAuth, Market: mkt, Commitment: p.Commitment, EffectiveHeight: f.ctx.BlockHeight() + 5})
		_, cancel := f.msg.CancelConfig(f.ctx, &types.MsgCancelConfig{Signer: owner, Market: mkt})
		f.NoError(cancel)
		return err
	}
	f.NoError(next(func(*types.Config) {}))
	f.ErrorContains(next(func(c *types.Config) { c.MinPositionLots = 4 }), "must be at least 5")
	f.ErrorContains(next(func(c *types.Config) { c.LiquidatorShareBps = 0 }), "no fee")
	f.ErrorContains(next(func(c *types.Config) { c.LiquidationCost = n(0) }), "liquidation_cost")
}

// limited registers a market's scope with a budget for liquidations.
func (f *fixture) limited(id string, capacity int64) {
	f.t.Helper()
	v := scopeVersion()
	for i := range v.Actions {
		if v.Actions[i].Name == types.ActionLiquidate {
			v.Actions[i].Budgets = []string{"throughput"}
		}
	}
	v.Budgets = []risktypes.Budget{markettest.Rolling("throughput", usd, capacity, 5)}
	f.scope(id, v)
}

// TestABudgetMakesNoLossWait has a budget for liquidations that is too small.
// No market goes live with it. One that gets it later sells what is about to
// cost the insurance all the same, and nothing else beyond it.
func TestABudgetMakesNoLossWait(t *testing.T) {
	f := setup(t)
	c := config()
	c.MaxOpenLots, c.MaxPositionLots = 1_000, 500
	create := func(id, index string) []byte {
		res, err := f.msg.CreateMarket(f.ctx, &types.MsgCreateMarket{Owner: owner, Id: id, Terms: terms(index), Config: c})
		f.NoError(err)
		f.NoError(f.insure(id, 1_000_000))
		f.quoteOf(index, 10_000)
		return res.Commitment
	}
	commitment := create("acme/tight", idx2)
	f.limited("acme/tight", 2*1_000*100_000-1)
	f.Contains(pledgeway.Reasons(f.refused(pledgeway.ErrNotAllowed, func() error { return f.activate("acme/tight", commitment) })), risktypes.ReasonCapacity)
	commitment = create("acme/wide", idx2)
	f.limited("acme/wide", 2*1_000*100_000)
	f.NoError(f.activate("acme/wide", commitment))

	commitment = create(mkt2, idx2)
	f.NoError(f.activate(mkt2, commitment))
	f.limited(mkt2, 1_000_000)
	f.NoError(f.deposit(bob, mkt2, 50_000_000))
	f.NoError(f.deposit(carol, mkt2, 50_000_000))
	weak := f.member("weak", mkt2, 2_000_000, 1_015_000)
	f.NoError(f.trade(weak, bob, mkt2, 100, 10_000))
	f.quoteOf(idx2, 9_300)
	f.reasoned(risktypes.ReasonCapacity+":throughput", f.refused(pledgeway.ErrHeld, func() error { _, err := f.liquidate(weak, carol, mkt2, 25, 9_300); return err }))
	f.quoteOf(idx2, 9_100)
	l, err := f.liquidate(weak, carol, mkt2, 100, 9_100)
	f.NoError(err)
	f.Zero(l.Shortfall.Int64())
	f.sound()

	// It is no way around a halt.
	f.quoteOf(idx2, 10_000)
	other := f.member("other", mkt2, 2_000_000, 1_015_000)
	f.NoError(f.trade(other, bob, mkt2, 100, 10_000))
	f.quoteOf(idx2, 9_100)
	f.risk.Trip(t, f.ctx, scopeOf(mkt2), risktypes.State_STATE_HALTED)
	f.refused(pledgeway.ErrHeld, func() error { _, err := f.liquidate(other, carol, mkt2, 100, 9_100); return err })
}

// raid is a group on both sides of the market. Its members keep the least
// margin, and act in every block before the one keeper does.
type raid struct {
	config  types.Config
	fee     uint32
	lots    []int64
	margins []int64
	path    []int64 // the index of each block, as a move in basis points
	seed    int64
	idle    bool // the group does nothing before the keeper
}

// loss is what a raid made the insurance pay, and what of it the members owed
// at the index at the moment it moved.
type loss struct {
	drawn, gap    int64
	largest       int64 // the largest payment, in basis points of all lots
	least         int64 // the least move that cost anything, in basis points of the maintenance margin
	actions, late int   // late counts positions the keeper could not save or close
}

func (l raid) run(t testing.TB) (out loss) {
	f := empty(t)
	f.setFee(l.fee)
	f.open(mkt, idx, l.config, 300_000_000)
	r := rand.New(rand.NewSource(l.seed))
	eve, erin := f.member("eve", mkt, 250_000_000, 200_000_000), f.member("erin", mkt, 150_000_000, 100_000_000)
	f.NoError(f.deposit(carol, mkt, 900_000_000))
	price := int64(10_000)
	// A position without lots and money is no longer there.
	at := func(a account) *types.QueryPositionResponse {
		p, err := f.qry.Position(f.ctx, &types.QueryPositionRequest{Market: mkt, Trader: a.Addr})
		if err != nil {
			return &types.QueryPositionResponse{Equity: n(0), Withdrawable: n(0)}
		}
		return p
	}
	value := func(lots int64) int64 { return max(lots, -lots) * price * tick }
	deal := func(a account, lots, price int64) error {
		if lots > 0 {
			return f.trade(a, eve, mkt, uint64(lots), uint64(price))
		}
		return f.trade(eve, a, mkt, uint64(-lots), uint64(price))
	}
	var group []account
	for i, lots := range l.lots {
		margin := value(lots)*l.margins[i]/10_000 + value(lots)*int64(l.fee)/10_000 + 1
		a := f.member(fmt.Sprint("member", i), mkt, margin+value(lots)/50, margin)
		// Two counterparties, so that neither is left with too few lots.
		if lots > 0 {
			f.NoError(f.trade(a, eve, mkt, uint64(lots), uint64(price)))
		} else {
			f.NoError(f.trade(erin, a, mkt, uint64(-lots), uint64(price)))
		}
		group = append(group, a)
	}
	allowed := func(a account) int64 {
		p := at(a)
		if !p.Liquidatable {
			return 0
		}
		lots := max(p.Position.Lots, -p.Position.Lots)
		if p.Equity.Int64()*10_000 > value(lots)*int64(l.config.FullMarginBps) {
			lots = (lots*int64(l.config.CloseFactorBps) + 9_999) / 10_000
		}
		return lots
	}
	act := func() {
		i := r.Intn(len(group))
		a, slip := group[i], price*r.Int63n(int64(l.config.LiquidationBandBps)+1)/10_000
		held := at(a).Position.Lots
		var err error
		switch r.Intn(7) {
		case 0, 1, 2:
			most := allowed(a)
			if most == 0 {
				return
			}
			lots, limit := []int64{1, 1 + r.Int63n(most), most}[r.Intn(3)], price-slip
			if held < 0 {
				limit = price + slip
			}
			_, err = f.liquidate(a, eve, mkt, uint64(lots), uint64(max(1, limit)))
		case 3:
			if held == 0 {
				return
			}
			_, err = f.msg.Deposit(f.ctx, &types.MsgDeposit{Payer: eve.Addr, OperationId: f.op(), Market: mkt, Trader: a.Addr, Amount: n(1 + r.Int63n(1+value(held)/200))})
		case 4:
			_, err = f.withdraw(a, mkt, at(a).Withdrawable.Int64())
		case 5:
			away := price * (r.Int63n(int64(2*l.config.FillBandBps)+1) - int64(l.config.FillBandBps)) / 10_000
			lots := 1 + r.Int63n(1+max(held, -held))
			if r.Intn(2) == 0 {
				lots = -lots
			}
			err = deal(a, lots, max(1, price+away))
		default:
			// This moves the mark to where the first position does not fail.
			away := price * r.Int63n(int64(l.config.FillBandBps)+1) / 10_000
			if l.lots[0] < 0 {
				away = -away
			}
			err = deal(erin, []int64{1, -1}[r.Intn(2)]*(1+r.Int63n(1_000)), max(1, price+away))
		}
		if err == nil {
			out.actions++
		}
	}
	paid := func() int64 {
		m := f.market(mkt).Market
		f.Equal(types.Lifecycle_LIFECYCLE_ACTIVE, m.Lifecycle)
		return m.InsuranceDrawn.Int64()
	}
	for block, move := range l.path {
		next, before := max(100, price+price*move/10_000), paid()
		f.advanceWith(700, func() { f.quote(next) })
		price = next
		held, gap, gift, all := make([]int64, len(group)), int64(0), int64(0), int64(0)
		for i, a := range group {
			p := at(a)
			held[i], all = p.Position.Lots, all+value(p.Position.Lots)
			if owes := -p.Equity.Int64(); owes > 0 {
				gap, gift = gap+owes, gift+value(held[i])*int64(l.config.LiquidationBandBps)/10_000+1
			}
		}
		for range 30 {
			if !l.idle {
				act()
			}
		}
		// The keeper signed for what the positions had before the group acted.
		for i, a := range group {
			for range 100 {
				if held[i] == 0 {
					break
				}
				if _, err := f.sellAny(a, carol, mkt, held[i], uint64(price)); err != nil {
					break
				}
			}
			if p := at(a); p.Liquidatable && p.Position.Lots*held[i] > 0 {
				out.late++
			}
		}
		drawn := paid() - before
		if drawn > gap+gift {
			t.Fatalf("block %d: the insurance paid %d, and at the index %d was missing: %+v", block, drawn, gap, l)
		}
		out.drawn, out.gap = out.drawn+drawn, out.gap+gap
		if drawn > 0 {
			out.largest = max(out.largest, drawn*10_000/all)
			part := max(move, -move) * 10_000 / int64(l.config.MaintenanceMarginBps)
			if out.least == 0 || part < out.least {
				out.least = part
			}
		}
	}
	f.sound()
	return out
}

func randomRaid(r *rand.Rand) raid {
	c := config()
	c.MaintenanceMarginBps = uint32(100 + r.Intn(1+r.Intn(1_000)))
	c.InitialMarginBps = c.MaintenanceMarginBps + uint32(1+r.Intn(500))
	c.LiquidationBandBps = uint32(1 + r.Intn(int(c.MaintenanceMarginBps)/2))
	c.LiquidationFeeBps = uint32(1 + r.Intn(int(c.MaintenanceMarginBps)/2-1))
	c.FullMarginBps = c.LiquidationBandBps + c.LiquidationFeeBps
	c.CloseFactorBps = uint32(types.MinCloseFactorBps + r.Intn(types.BasisPoints-types.MinCloseFactorBps+1))
	c.MaxBasisBps, c.MaxFundingBps = c.MaintenanceMarginBps/4, c.MaintenanceMarginBps/4
	c.MinVolumeBps, c.FillBandBps = 1, uint32(1+r.Intn(3_000))
	c.MinPositionLots = uint64(1 + r.Intn(1+r.Intn(20)))
	l := raid{config: c, fee: uint32(1 + r.Intn(100)), seed: r.Int63()}
	side := []int64{1, -1}[r.Intn(2)]
	add := func(count int, most int64) {
		for range count {
			lots := side * (int64(c.MinPositionLots) + r.Int63n(most))
			if r.Intn(5) == 0 {
				lots = -lots
			}
			l.lots, l.margins = append(l.lots, lots), append(l.margins, int64(c.InitialMarginBps)+r.Int63n(20))
		}
	}
	add(1+r.Intn(2), 2_000)
	add(r.Intn(4), 200)
	add(r.Intn(12), 1)
	for range 8 {
		move := r.Int63n(int64(c.MaintenanceMarginBps)) - int64(c.MaintenanceMarginBps)/8
		if r.Intn(6) == 0 {
			move += int64(c.InitialMarginBps)
		}
		l.path = append(l.path, -side*move)
	}
	if r.Intn(2) == 0 {
		// The index stays for a funding window, goes to where the first position
		// fails without the help of the mark, and then jumps by about the margin
		// that is left.
		if l.lots[0]*side < 0 {
			side = -side
		}
		l.path = make([]int64, 8)
		l.path[6] = -side * (l.margins[0] - int64(c.MaintenanceMarginBps) + r.Int63n(1+int64(c.MaxBasisBps)))
		l.path[7] = -side * int64(c.MaintenanceMarginBps) * (40 + r.Int63n(80)) / 100
	}
	return l
}

// TestDelayCostsTheInsuranceNothing searches for a group that makes the
// insurance pay more than the jump of the index in one block took from them,
// and the band that a taker may get. Whatever they do first in every block, no
// position is left failing at its end. So the insurance pays for a move within
// one block and never for several.
func TestDelayCostsTheInsuranceNothing(t *testing.T) {
	r, count := rand.New(rand.NewSource(11)), 60*runs(1)
	var sum loss
	paying, more := 0, 0.0
	for range count {
		l := randomRaid(r)
		busy := l.run(t)
		l.idle = true
		quiet := l.run(t)
		if busy.late+quiet.late > 0 {
			t.Fatalf("%d positions still failed at the end of a block: %+v", busy.late+quiet.late, l)
		}
		sum.drawn, sum.gap, sum.actions, sum.largest = sum.drawn+busy.drawn, sum.gap+busy.gap, sum.actions+busy.actions, max(sum.largest, busy.largest)
		if busy.drawn > 0 {
			paying++
			if sum.least == 0 || busy.least < sum.least {
				sum.least = busy.least
			}
			more = max(more, float64(busy.drawn-busy.gap)/float64(busy.gap))
		}
	}
	t.Logf("%d raids with %d actions, %d cost the insurance something, together %d, of which the index took %d. The most in one block is %d bps of the lots, and at most %.3f is added. The least move that cost anything is %d bps of the maintenance margin",
		count, sum.actions, paying, sum.drawn, sum.gap, sum.largest, more, sum.least)
	if paying == 0 || sum.actions == 0 {
		t.Error("the search never reached the insurance")
	}
	if sum.least < 5_000 {
		t.Errorf("a move of %d bps of the maintenance margin cost the insurance", sum.least)
	}
}
