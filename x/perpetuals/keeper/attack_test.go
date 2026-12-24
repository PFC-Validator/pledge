package keeper_test

import (
	"fmt"
	"math/rand"
	"testing"

	"cosmossdk.io/collections"

	feeskeeper "github.com/terra-money/core/v2/x/fees/keeper"
	fees "github.com/terra-money/core/v2/x/fees/types"
	"github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
	"github.com/terra-money/core/v2/x/vaults/vaultstest"
)

// TestWashTradesCannotLiquidate has someone trade one lot, and then as much as
// a whole side, with themselves far below the index. A position that is safe at
// the index stays.
func TestWashTradesCannotLiquidate(t *testing.T) {
	for _, lots := range []uint64{1, 95} {
		f := setup(t)
		f.NoError(f.deposit(alice, mkt, 100_000_000))
		f.NoError(f.deposit(bob, mkt, 100_000_000))
		f.NoError(f.deposit(carol, mkt, 1_000_000))
		f.NoError(f.trade(carol, bob, mkt, 95, 10_000))
		f.advance(1)
		for range 5 {
			f.quote(9_800)
			f.NoError(f.trade(alice, bob, mkt, lots, 9_310))
			f.advanceWith(1_200, func() { f.quote(9_800) })
		}
		f.False(f.position(carol, mkt).Liquidatable)
		f.refused(pledgeway.ErrState, func() error { _, err := f.liquidate(carol, alice, mkt, 24, 9_800); return err })

		// At 9,400 carol fails at the index and at the mark. The mark says less,
		// and the sale is bounded by the index anyway.
		f.quote(9_400)
		p := f.position(carol, mkt)
		f.True(p.Liquidatable)
		f.Less(p.Mark, uint64(9_401))
		f.refused(pledgeway.ErrNotAllowed, func() error { _, err := f.liquidate(carol, alice, mkt, 24, 9_300); return err })
		f.sound()
	}
}

// TestAThinWindowPaysNothing trades less than the floor, and then more.
func TestAThinWindowPaysNothing(t *testing.T) {
	f := setup(t)
	f.pair(alice, bob, mkt, 100, 5_000_000)
	f.NoError(f.deposit(carol, mkt, 5_000_000))
	f.NoError(f.deposit(dave, mkt, 5_000_000))
	hour := func() types.Market {
		f.advanceWith(3_600, func() { f.quote(10_000) })
		return f.market(mkt).Market
	}
	f.Zero(hour().FundingIndex.Int64())
	for range 9 {
		f.NoError(f.trade(carol, dave, mkt, 1, 10_400))
	}
	f.restart()
	m := hour()
	f.Zero(m.FundingIndex.Int64(), "9 lots are less than a tenth of 109")
	f.True(m.Basis.IsZero())
	e, err := f.k.Epochs.Get(f.ctx, collections.Join(mkt, m.Epoch))
	f.NoError(err)
	f.Equal(types.ReasonVolumeLow, e.Reason)
	f.NoError(f.trade(carol, dave, mkt, 100, 10_400))
	f.restart()
	m = hour()
	f.True(m.FundingIndex.IsPositive())
	f.Less(m.FundingIndex.Int64(), int64(26), "a quarter of the fee of 104 for a lot")
	f.sound()
}

// TestLiquidationsOfOneMarketLeaveTheOthers uses up everything that dust can
// use in one position and in one market.
func TestLiquidationsOfOneMarketLeaveTheOthers(t *testing.T) {
	f := setup(t)
	f.open(mkt2, idx2, config(), 1_000_000)
	params := types.DefaultParams()
	params.MaxBlockLiquidations, params.MaxPositionLiquidations = 12, 4
	_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: params})
	f.NoError(err)
	var weak []account
	for i := range 5 {
		a := vaultstest.NewAccount(fmt.Sprint("weak", i))
		f.NoError(f.bank.SendCoins(f.ctx, markettest.Addr(owner), markettest.Addr(a.Addr), sdkCoins(4_000_000)))
		weak = append(weak, a)
	}
	for _, id := range []string{mkt, mkt2} {
		f.NoError(f.deposit(bob, id, 100_000_000))
		f.NoError(f.deposit(carol, id, 100_000_000))
		for _, a := range weak {
			f.NoError(f.deposit(a, id, 1_100_000))
			f.NoError(f.trade(a, bob, id, 100, 10_000))
		}
	}
	f.quote(9_250)
	f.quoteOf(idx2, 9_250)
	sell := func(a account, id string, lots uint64) error {
		_, err := f.liquidate(a, carol, id, lots, 9_250)
		return err
	}
	full := func(do func() error) {
		f.Contains(pledgeway.Reasons(f.refused(pledgeway.ErrLimit, do)), types.ReasonThroughput)
	}
	for _, a := range weak[:3] {
		for range 2 {
			f.NoError(sell(a, mkt, 1))
		}
	}
	full(func() error { return sell(weak[0], mkt, 1) })
	full(func() error { return sell(weak[3], mkt, 1) })
	for _, a := range weak {
		f.NoError(sell(a, mkt, 20), "a real sale has its place")
	}
	f.NoError(sell(weak[3], mkt, 20))
	full(func() error { return sell(weak[4], mkt, 20) })
	for _, a := range weak {
		f.NoError(sell(a, mkt2, 25), "the other market has its own")
	}
	f.advance(1)
	f.NoError(sell(weak[4], mkt, 20))
	f.sound()
}

// noPrice schedules a fee on trades that cannot be paid in the market's money.
func (f *fixture) noPrice() {
	f.t.Helper()
	active, err := feeskeeper.NewQueryServerImpl(f.fees).Schedule(f.ctx, &fees.QueryScheduleRequest{})
	f.NoError(err)
	_, err = feeskeeper.NewMsgServerImpl(f.fees).SetSchedule(f.ctx, &fees.MsgSetSchedule{Authority: gov, Schedule: fees.Schedule{
		Predecessor: active.Active.Revision, EffectiveHeight: f.ctx.BlockHeight() + 1, Reference: "proposal/2",
		Rules: []fees.Rule{{Module: "marketexecution", Action: "trade", Formula: fees.Formula_FORMULA_SHARE, RateBps: feeBps, Denoms: []string{"uother"}}},
	}})
	f.NoError(err)
	f.advance(0)
}

// TestAMissingFeePriceStopsNoReduction liquidates and closes while x/fees has
// no price for the market's money. Only new risk waits for one.
func TestAMissingFeePriceStopsNoReduction(t *testing.T) {
	f := setup(t)
	f.pair(alice, bob, mkt, 100, 1_100_000)
	f.NoError(f.deposit(carol, mkt, 50_000_000))
	f.noPrice()
	f.quote(9_250)
	f.refused(nil, func() error { return f.trade(carol, bob, mkt, 1, 9_250) })
	had := f.balance(community)
	margin := f.position(carol, mkt).Position.Margin
	_, err := f.liquidate(alice, carol, mkt, 25, 9_250)
	f.NoError(err)
	f.Equal(margin, f.position(carol, mkt).Position.Margin)
	f.NoError(f.trade(bob, alice, mkt, 10, 9_250), "both close")
	f.NoError(f.trade(bob, carol, mkt, 10, 9_250), "one closes, one opens the other way")
	order := f.order(bob, mkt, types.Side_SIDE_BUY, 10, 9_250)
	fill := func(lots uint64) types.Fill {
		res, err := f.settle(mkt, types.Match{FillId: f.op(), Lots: lots, Price: 9_250, BuyOrder: order, SellOrder: f.order(carol, mkt, types.Side_SIDE_SELL, lots, 9_250)})
		f.NoError(err)
		return res.Fills[0]
	}
	f.Zero(fill(4).Buy.Fee.Int64())
	f.Equal(had, f.balance(community))
	f.True(f.market(mkt).Market.WindowPremium.IsZero())
	f.restart()
	f.sound()

	// With a price again the same rate is taken, and not for what was waived.
	f.setFee(feeBps)
	signed := f.order(carol, mkt, types.Side_SIDE_SELL, 6, 9_250)
	_, err = f.settle(mkt, types.Match{FillId: "later", Lots: 6, Price: 9_250, BuyOrder: f.order(bob, mkt, types.Side_SIDE_BUY, 6, 9_250), SellOrder: signed})
	f.NoError(err)
	f.Equal(had+2*555, f.balance(community))
	f.sound()
}

// plan is what an attacker does and what surrounds it.
type plan struct {
	config  types.Config
	fee     uint32
	margins [2]int64 // of the victims, in basis points of their value
	sides   [2]int64 // lots of the victims
	own     int64    // the attacker's lots
	thin    int64    // the attacker's own margin in basis points, or zero for plenty
	others  []play   // trades between others
	wash    []play
	path    []int64 // the index of each block, as a move in basis points
}

// play is a trade in one block.
type play struct {
	block, lots, away int64 // away is the distance from the index in basis points
	stranger, sells   bool
}

// way is how an attacker spends the money: on trades that move the premium, or
// as margin for the positions that these trades would have helped. Anyone may pay
// margin in for anyone, so what that achieves is no gain from moving a price.
type way struct {
	wash bool
	gift int64 // the part of the fees in hundredths
}

// outcome is what a run was worth to the attacker without what the index did to
// the lots they held, which is no result of what they did.
type outcome struct {
	gain, fees  int64
	harm        int64 // the victims' equity
	liquidation int
}

// playOut runs a plan. The attacker, or for the attacker's own thin position
// someone else, liquidates at the worst price that is allowed.
func playOut(t testing.TB, p plan, how way) (out outcome) {
	f := empty(t)
	f.setFee(p.fee)
	f.open(mkt, idx, p.config, 100_000_000)
	var accounts []account
	for _, name := range []string{"eve", "erin", "thin", "victim0", "victim1", "maker", "taker"} {
		a := vaultstest.NewAccount(name)
		f.NoError(f.bank.SendCoins(f.ctx, markettest.Addr(owner), markettest.Addr(a.Addr), sdkCoins(100_000_000)))
		f.NoError(f.bank.SendCoins(f.ctx, markettest.Addr(alice.Addr), markettest.Addr(a.Addr), sdkCoins(100_000_000)))
		accounts = append(accounts, a)
	}
	eve, erin, thin, maker, taker := accounts[0], accounts[1], accounts[2], accounts[5], accounts[6]
	attackers, victims := accounts[:3], accounts[3:5]
	for _, a := range []account{eve, erin, maker, taker} {
		f.NoError(f.deposit(a, mkt, 150_000_000))
	}
	price := int64(10_000)
	take := func(a account, lots int64, other account) {
		if lots > 0 {
			f.NoError(f.trade(a, other, mkt, uint64(lots), uint64(price)))
		} else if lots < 0 {
			f.NoError(f.trade(other, a, mkt, uint64(-lots), uint64(price)))
		}
	}
	value := func(lots int64) int64 { return max(lots, -lots) * price * tick }
	for i, v := range victims {
		f.NoError(f.deposit(v, mkt, value(p.sides[i])*p.margins[i]/10_000+value(p.sides[i])*int64(p.fee)/10_000+1))
		take(v, p.sides[i], maker)
	}
	if p.thin > 0 && p.own != 0 {
		f.NoError(f.deposit(thin, mkt, value(p.own)*p.thin/10_000+value(p.own)*int64(p.fee)/10_000+1))
		take(thin, p.own, maker)
	} else {
		take(eve, p.own, maker)
	}
	wealth := func(list []account, wallets bool) (sum, lots int64) {
		for _, a := range list {
			if wallets {
				sum += f.balance(a.Addr)
			}
			if res, err := f.qry.Position(f.ctx, &types.QueryPositionRequest{Market: mkt, Trader: a.Addr}); err == nil {
				// Nobody owes more than their margin.
				sum, lots = sum+max(0, res.Equity.Int64()), lots+res.Position.Lots
			}
		}
		return sum, lots
	}
	started, _ := wealth(attackers, true)
	victimsHad, _ := wealth(victims, false)
	drift, victimDrift := int64(0), int64(0)
	sell := func(who, to account) {
		for range 40 {
			q, err := f.qry.Position(f.ctx, &types.QueryPositionRequest{Market: mkt, Trader: who.Addr})
			if err != nil || !q.Liquidatable {
				return
			}
			size := q.Position.Lots
			lots, sold := max(size, -size), false
			for _, n := range []int64{lots, (lots*int64(p.config.CloseFactorBps) + 9_999) / 10_000} {
				most := price * int64(p.config.LiquidationBandBps) / 10_000
				for _, slip := range []int64{most, most / 2, most / 4, most / 8, most / 16, 1, 0} {
					at := price - slip
					if size < 0 {
						at = price + slip
					}
					if _, err := f.liquidate(who, to, mkt, uint64(n), uint64(at)); err == nil {
						sold = true
						break
					}
				}
				if sold {
					out.liquidation++
					break
				}
			}
			if !sold {
				return
			}
		}
	}
	act := func(w play) int64 {
		at := max(1, price+price*w.away/10_000)
		a, b := eve, erin
		if w.stranger {
			b = maker
			// A stranger gives nothing away.
			if at = max(at, price); w.sells {
				at = min(price, max(1, price+price*w.away/10_000))
			}
		}
		if w.sells {
			a, b = b, a
		}
		before := f.balance(community)
		if f.trade(a, b, mkt, uint64(w.lots), uint64(at)) != nil {
			return 0
		}
		paid := f.balance(community) - before
		if w.stranger {
			paid = paid/2 + w.lots*max(at-price, price-at)*tick
		}
		return paid
	}
	for block, move := range p.path {
		_, held := wealth(attackers, false)
		_, victimsHold := wealth(victims, false)
		next := max(100, price+price*move/10_000)
		f.advanceWith(1_200, func() { f.quote(next) })
		drift, victimDrift = drift+held*(next-price)*tick, victimDrift+victimsHold*(next-price)*tick
		price = next
		if p.thin > 0 {
			sell(thin, taker)
		}
		for _, v := range victims {
			sell(v, eve)
		}
		for _, o := range p.others {
			if o.block == int64(block) {
				at := max(1, price+price*o.away/10_000)
				_ = f.trade(maker, taker, mkt, uint64(o.lots), uint64(at))
			}
		}
		for _, w := range p.wash {
			if w.block != int64(block) {
				continue
			}
			if how.wash {
				out.fees += act(w)
				continue
			}
			to, lots := victims, max(p.sides[0], -p.sides[0])+max(p.sides[1], -p.sides[1])
			if p.thin > 0 {
				to, lots = []account{thin}, max(p.own, -p.own)
			}
			money := 2 * w.lots * price * tick * int64(p.fee) / 10_000 * how.gift / 100
			for i, a := range to {
				part := money
				if p.thin == 0 {
					part = money * max(p.sides[i], -p.sides[i]) / lots
				}
				if part > 0 {
					_, err := f.msg.Deposit(f.ctx, &types.MsgDeposit{Payer: eve.Addr, OperationId: f.op(), Market: mkt, Trader: a.Addr, Amount: n(part)})
					f.NoError(err)
				}
			}
		}
	}
	f.sound()
	ended, _ := wealth(attackers, true)
	// The liquidator's share is the attacker's too.
	if p.thin == 0 {
		ended += f.balance(keep)
	}
	victimsHave, _ := wealth(victims, false)
	out.gain, out.harm = ended-started-drift, victimsHad-victimsHave+victimDrift
	return out
}

func randomPlan(r *rand.Rand) plan {
	pick := func(most int64) int64 { return 1 + r.Int63n(1+r.Int63n(1+r.Int63n(most))) }
	c := config()
	c.MaintenanceMarginBps = uint32(200 + r.Intn(800))
	c.InitialMarginBps = c.MaintenanceMarginBps + uint32(1+r.Intn(500))
	c.LiquidationBandBps = uint32(1 + r.Intn(int(c.MaintenanceMarginBps)/2))
	c.LiquidationFeeBps = uint32(1 + r.Intn(int(c.MaintenanceMarginBps)/2-1))
	c.FullMarginBps = c.LiquidationBandBps + c.LiquidationFeeBps
	c.CloseFactorBps = uint32(1_000 + r.Intn(9_001))
	c.LiquidatorShareBps, c.FundingShareBps = 10_000, uint32(r.Intn(10_001))
	c.MaxBasisBps, c.MaxFundingBps = uint32(r.Intn(int(c.MaintenanceMarginBps)/4+1)), uint32(r.Intn(int(c.MaintenanceMarginBps)/4+1))
	c.MinVolumeBps, c.FillBandBps = uint32(1+r.Intn(types.MaxVolumeBps)), uint32(1+r.Intn(5_000))
	p := plan{config: c, fee: uint32(1 + r.Intn(100))}
	for i := range 2 {
		if p.sides[i] = pick(1_000); r.Intn(2) == 0 {
			p.sides[i] = -p.sides[i]
		}
		p.margins[i] = int64(c.InitialMarginBps) + r.Int63n(100)
	}
	if p.own = pick(500); r.Intn(2) == 0 {
		p.own = -p.own
	}
	if r.Intn(3) == 0 {
		p.thin = int64(c.InitialMarginBps) + r.Int63n(100)
	}
	for range r.Intn(4) {
		p.others = append(p.others, play{block: r.Int63n(12), lots: pick(1_000), away: r.Int63n(401) - 200})
	}
	for range 1 + r.Intn(5) {
		p.wash = append(p.wash, play{block: r.Int63n(12), lots: pick(1_000), away: r.Int63n(int64(2*c.FillBandBps)+1) - int64(c.FillBandBps),
			stranger: p.thin == 0 && r.Intn(4) == 0, sells: r.Intn(2) == 0})
	}
	if r.Intn(2) == 0 {
		// The attacker holds the other side of the victims, and puts everything
		// into one window, in the direction that pays.
		p.sides[1] = max(p.sides[1], -p.sides[1])
		if p.sides[0] < 0 {
			p.sides[1] = -p.sides[1]
		}
		p.thin, p.own = 0, -p.sides[0]-p.sides[1]
		for i := range p.wash {
			w := &p.wash[i]
			w.block, w.lots, w.away = r.Int63n(2), 1+max(p.own, -p.own)*(5+r.Int63n(150))/100/int64(len(p.wash)), int64(p.fee)/4+1+r.Int63n(int64(c.FillBandBps))
			if p.own > 0 {
				w.away = -w.away
			}
		}
	}
	// The index often goes just to where one of the positions starts to fail.
	margin, side := p.margins[0], p.sides[0]
	if p.thin > 0 {
		margin, side = p.thin, p.own
	}
	to := margin - int64(c.MaintenanceMarginBps) + r.Int63n(31) - 25
	if side > 0 {
		to = -to
	}
	p.path = make([]int64, 14)
	p.path[r.Intn(4)] = to
	for i := range p.path {
		if r.Intn(4) == 0 {
			p.path[i] += r.Int63n(21) - 10
		}
	}
	return p
}

// change moves one thing of a plan a little, to climb from the best one found.
func (p plan) change(r *rand.Rand) plan {
	p.wash = append([]play(nil), p.wash...)
	p.path = append([]int64(nil), p.path...)
	w := &p.wash[r.Intn(len(p.wash))]
	switch r.Intn(6) {
	case 0:
		w.lots = max(1, w.lots*(50+r.Int63n(100))/100)
	case 1:
		w.away = -w.away
	case 2:
		w.block = r.Int63n(12)
	case 3:
		p.path[r.Intn(len(p.path))] += r.Int63n(7) - 3
	case 4:
		p.margins[0] = max(int64(p.config.InitialMarginBps), p.margins[0]+r.Int63n(7)-3)
	default:
		if len(p.wash) == 12 {
			p.wash = p.wash[1:]
		}
		p.wash = append(p.wash, play{block: r.Int63n(12), lots: 1 + r.Int63n(50), away: w.away, sells: w.sells})
	}
	return p
}

// TestAttackersNeverGain searches for trades with oneself, or with strangers at
// a worse price than the index, that pay. A plan runs with them and without
// them. The attacker knows the path of the index in advance, and can gain by
// keeping a position alive until it falls further. A gain only counts when the
// same money, or a part of it, paid in as margin would not have done that too.
func TestAttackersNeverGain(t *testing.T) {
	r, count := rand.New(rand.NewSource(7)), 60*runs(1)
	best, harmed, liquidated, gains, gifts, most := -1.0, 0.0, 0, 0, 0, int64(0)
	var bestPlan, worstPlan plan
	for i := range count {
		p := randomPlan(r)
		if from := []plan{{}, bestPlan, worstPlan}[i%3]; len(from.wash) > 0 {
			p = from.change(r)
		}
		with, without := playOut(t, p, way{wash: true}), playOut(t, p, way{})
		if with.fees == 0 {
			continue
		}
		liquidated += with.liquidation
		open := int64(0)
		for _, s := range append(p.sides[:], p.own) {
			open += max(s, -s)
		}
		// Funding is paid in whole units for a lot, and a price is in ticks. That
		// is all that may be left.
		rounding := open * (1 + tick)
		gain := with.gain - without.gain
		for _, part := range []int64{100, 50, 25, 12, 6, 3, 1} {
			if gain <= rounding {
				break
			}
			if part == 100 {
				gifts++
			}
			gain = min(gain, with.gain-playOut(t, p, way{gift: part}).gain)
		}
		if gain > rounding {
			t.Fatalf("a gain of %d for %d in fees: %+v", gain, with.fees, p)
		}
		if gain > 0 {
			gains, most = gains+1, max(most, gain)
		}
		if rate := float64(gain) / float64(with.fees); rate > best {
			best, bestPlan = rate, p
		}
		if rate := float64(with.harm-without.harm-rounding) / float64(with.fees); rate > harmed {
			harmed, worstPlan = rate, p
		}
	}
	t.Logf("%d plans, %d liquidations, %d gains from rounding, at most %d units, and %d that the same money as margin gets too. The best plan ends at %.3f of what it paid. The most harm is %.3f for each unit paid",
		count, liquidated, gains, most, gifts, best, harmed)
	t.Logf("best %+v\nmost harm %+v", bestPlan, worstPlan)
	if liquidated == 0 {
		t.Error("no plan reached a liquidation")
	}
}
