package pledgeway_test

import (
	"flag"
	"fmt"
	"math/rand"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	perps "github.com/terra-money/core/v2/x/perpetuals/types"
)

var dPlans = flag.Int("d.plans", 60, "how many plans of attackers on perpetual markets")

const (
	dGoldPerp   = "acme/gold"
	dSilverPerp = "acme/silver"
	dTick       = 10
)

func (w *dWorld) index(id string) int64 {
	return w.price[map[string]string{dGoldPerp: dGold, dSilverPerp: dSilver}[id]] / 10
}

// accrue ends the windows that are over, which needs a fresh price.
func (w *dWorld) accrue() {
	w.t.Helper()
	for _, id := range []string{dGoldPerp, dSilverPerp} {
		_ = w.send(&perps.MsgAccrueFunding{Signer: w.who("keeper"), Market: id}, nil)
	}
}

// sellOut liquidates a position as far as it goes, at the worst price for its
// owner that the market allows.
func (w *dWorld) sellOut(trader, taker, liquidator, id string) (sales int) {
	w.t.Helper()
	for range 40 {
		m, p, index := w.perpMarket(id), w.perpPosition(trader, id), w.index(id)
		if p.Lots == 0 || m.Lifecycle != perps.Lifecycle_LIFECYCLE_ACTIVE {
			return sales
		}
		p.SettleFunding(m)
		missing, backed := p.Lacking(m, uint64(index))
		if !missing.IsPositive() {
			return sales
		}
		lots, side := p.AbsLots(), perps.Side_SIDE_BUY
		if r := p.Risk(m.Terms, uint64(index)); r.Equity.GT(r.Required(m.Config.FullMarginBps)) {
			if part := (lots*uint64(m.Config.CloseFactorBps) + perps.BasisPoints - 1) / perps.BasisPoints; lots-part >= m.Config.MinPositionLots {
				lots = part
			}
		}
		worth := m.Terms.Value(lots, uint64(index))
		cost := worth.Mul(missing).Quo(backed)
		cost = cost.Sub(sdkmath.MinInt(cost, perps.Share(worth, m.Config.LiquidationFeeBps)))
		slip := sdkmath.MinInt(cost, perps.Share(worth, m.Config.LiquidationBandBps)).Quo(m.Terms.Value(lots, 1)).Int64()
		if p.Lots < 0 {
			side, slip = perps.Side_SIDE_SELL, -slip
		}
		sold := false
		for _, at := range []int64{index - slip, index - slip/2, index} {
			if err := w.send(&perps.MsgLiquidate{Liquidator: w.who(liquidator), OperationId: w.op(), Market: id, Trader: w.who(trader),
				OrderId: w.perpOrder(taker, id, side, lots, uint64(at), false), Lots: lots, Price: uint64(at)}, nil); err == nil {
				sold = true
				break
			}
		}
		if !sold {
			return sales
		}
		sales++
	}
	return sales
}

// worth is what accounts have in their wallets and in both markets, and net the
// lots that they hold together.
func (w *dWorld) worth(names []string, wallets bool) (sum int64, net map[string]int64) {
	net = map[string]int64{}
	for _, name := range names {
		if wallets {
			sum += w.has(w.who(name), Denom)
		}
		for _, id := range []string{dGoldPerp, dSilverPerp} {
			m, p := w.perpMarket(id), w.perpPosition(name, id)
			p.SettleFunding(m)
			sum += max(0, p.Risk(m.Terms, uint64(w.index(id))).Equity.Int64())
			net[id] += p.Lots
		}
	}
	return sum, net
}

const (
	dWash  = iota // a trade between two accounts of the attackers
	dDeal         // a trade with an honest maker, no better for the attacker than the index
	dGrab         // a liquidation by the attackers, taken over by one of them
	dDrain        // everything that can be withdrawn
)

// dAct is what the attackers do in a step.
type dAct struct {
	step, kind int
	id, a, b   string
	lots       uint64
	away       int64 // of the index, in basis points
}

// dPlan is a whole attack. The attackers know the index of every step.
type dPlan struct {
	open []dAct           // positions of attackers and victims at the start
	thin map[string]int64 // margins in hundredths of a basis point
	// fast has the attackers liquidate everybody else before the keepers do.
	fast  bool
	acts  []dAct
	waits []time.Duration
	moves map[string][]int64
}

var (
	dAttackers = []string{"eve", "erin", "dave", "frank", "grace"}
	dVictims   = []string{"alice", "bob"}
)

// dWay is whether the attackers trade with themselves, or what they do instead.
type dWay struct {
	wash bool
	// gift is the part of the fees, in hundredths, that is paid as margin for
	// the positions that the trades would have helped.
	gift int64
	// leave is the part, in hundredths, of their own weak positions that they
	// close with an honest maker in a step.
	leave int64
	step  int
	// quiet leaves out the trades with honest makers, which cost fees and may
	// be refused in one run and not in another.
	quiet bool
}

func (w *dWorld) act(x dAct) {
	price := w.index(x.id)
	at := price + price*x.away/10_000
	switch x.kind {
	case dWash:
		if x.a != x.b {
			_ = w.trade(x.a, x.b, x.id, x.lots, uint64(at))
		}
	case dDeal:
		buyer, seller := x.a, "carol"
		at = max(at, price)
		if x.away < 0 {
			buyer, seller, at = seller, buyer, min(price, price+price*x.away/10_000)
		}
		_ = w.trade(buyer, seller, x.id, x.lots, uint64(at))
	case dGrab:
		w.sellOut(x.a, x.b, "eve", x.id)
	case dDrain:
		_ = w.send(&perps.MsgWithdraw{Trader: w.who(x.a), OperationId: w.op(), Market: x.id, Amount: dn(0)}, nil)
	}
}

// play runs a plan on a copy of the world and returns what the attackers have
// gained, without what the index did to the lots they held, and their fees.
func (w *dWorld) play(p dPlan, bps int64, how dWay) (gain, paid int64, sales int) {
	w.t.Helper()
	saved, price, ops := w.Ctx, map[string]int64{dGold: w.price[dGold], dSilver: w.price[dSilver]}, w.ops
	ctx, _ := saved.CacheContext()
	w.setCtx(ctx)
	defer func() { w.setCtx(saved); w.price, w.ops = price, ops }()
	w.price = map[string]int64{dGold: price[dGold], dSilver: price[dSilver]}
	for _, x := range p.open {
		lots := int64(x.lots)
		for _, name := range []string{x.a, x.b} {
			if margin, ok := p.thin[name]; ok {
				w.margin(name, x.id, lots*w.index(x.id)*dTick*(margin+100*bps)/1_000_000+1)
			}
		}
		require.NoError(w.t, w.trade(x.a, x.b, x.id, x.lots, uint64(w.index(x.id))))
	}
	started, _ := w.worth(dAttackers, true)
	drift := int64(0)
	for step, wait := range p.waits {
		_, net := w.worth(dAttackers, false)
		w.SkipTime(wait)
		for id, denom := range map[string]string{dGoldPerp: dGold, dSilverPerp: dSilver} {
			was := w.index(id)
			w.price[denom] = max(1_000, w.price[denom]+w.price[denom]*p.moves[id][step]/10_000)
			drift += net[id] * (w.index(id) - was) * dTick
		}
		w.next(1)
		w.accrue()
		for _, x := range p.open {
			for _, name := range dAttackers[3:] {
				lots := w.perpPosition(name, x.id).Lots * how.leave / 100
				if how.step != step || lots == 0 || name != x.a && name != x.b {
					continue
				}
				away := int64(1)
				if lots > 0 {
					away = -1
				}
				w.act(dAct{kind: dDeal, id: x.id, a: name, lots: uint64(lots * -away), away: away})
			}
		}
		for _, x := range p.acts {
			if x.step != step || x.kind == dDeal && how.quiet {
				continue
			}
			if x.kind != dWash {
				w.act(x)
				continue
			}
			if how.wash {
				fees := func() int64 { return w.perpPosition(x.a, x.id).Fees.Int64() + w.perpPosition(x.b, x.id).Fees.Int64() }
				before := fees()
				w.act(x)
				paid += fees() - before
				continue
			}
			money := 2 * int64(x.lots) * w.index(x.id) * dTick * bps / 10_000 * how.gift / 100
			helped, all := map[string]int64{}, int64(0)
			for _, name := range append(dVictims, dAttackers...) {
				if lots := w.perpPosition(name, x.id).Lots; lots != 0 && (lots > 0) == (x.away > 0) {
					helped[name], all = lots, all+lots
				}
			}
			for _, name := range append(dVictims, dAttackers...) {
				if lots, ok := helped[name]; ok && money*lots/all > 0 {
					w.do(&perps.MsgDeposit{Payer: w.who("eve"), OperationId: w.op(), Market: x.id, Trader: w.who(name), Amount: dn(money * lots / all)}, nil)
				}
			}
		}
		for _, id := range []string{dGoldPerp, dSilverPerp} {
			for _, name := range dVictims {
				if p.fast {
					w.sellOut(name, "dave", "eve", id)
				}
			}
		}
		// Honest keepers come last in the block.
		for _, id := range []string{dGoldPerp, dSilverPerp} {
			for _, name := range append(dVictims, dAttackers...) {
				sales += w.sellOut(name, "carol", "keeper", id)
			}
		}
	}
	ended, _ := w.worth(dAttackers, true)
	return ended - started - drift, paid, sales
}

func dPlanOf(r *rand.Rand, c perps.Config, bps int64) dPlan {
	pick := func(list []string) string { return list[r.Intn(len(list))] }
	size := func(most int64) uint64 { return uint64(1 + r.Int63n(1+r.Int63n(most))) }
	p := dPlan{fast: r.Intn(3) > 0, thin: map[string]int64{}, moves: map[string][]int64{}}
	steps := 6 + r.Intn(6)
	for range steps {
		p.waits = append(p.waits, []time.Duration{0, 5 * time.Minute, 20 * time.Minute, 50 * time.Minute, 59 * time.Minute}[r.Intn(5)])
	}
	near := int64(c.InitialMarginBps) + 1 + r.Int63n(60)
	for _, id := range []string{dGoldPerp, dSilverPerp} {
		p.moves[id] = make([]int64, steps)
	}
	for i, id := range []string{dGoldPerp, dSilverPerp} {
		if i == 1 && r.Intn(2) == 0 {
			break
		}
		// Somebody with little margin is long or short against the attackers. In
		// half of the plans that is an attacker, and the insurance is the target.
		weak, other := dVictims[i], pick(dAttackers[:3])
		if r.Intn(2) == 0 {
			weak = dAttackers[3+i]
		}
		p.thin[weak] = 100*near + r.Int63n(100)
		x := dAct{id: id, a: weak, b: other, lots: 50 + size(3_000)}
		up := int64(-1)
		if r.Intn(2) == 0 {
			x.a, x.b, up = x.b, x.a, 1
		}
		p.open = append(p.open, x)
		// It begins to fail in one step and goes on failing in the next ones.
		at := 1 + r.Intn(3)
		by := 10_000*(near-int64(c.MaintenanceMarginBps))/(10_000+up*int64(c.MaintenanceMarginBps)) + 1
		if r.Intn(3) == 0 {
			by += r.Int63n(40) - 5
		} else {
			// By as little as a mark can make up for.
			by += r.Int63n(2 + bps/4)
		}
		p.moves[id][at] = up * by
		for s := at + 1; s < steps; s++ {
			if r.Intn(2) == 0 {
				p.moves[id][s] = up * (r.Int63n(2*int64(c.MaintenanceMarginBps)) - int64(c.MaintenanceMarginBps)/2)
			}
		}
		// Wash trades push the mark or the funding for or against it.
		for range 1 + r.Intn(4) {
			away := int64(1 + r.Int63n(int64(c.FillBandBps)))
			if r.Intn(3) > 0 {
				away *= -up
			} else {
				away *= up
			}
			lots := x.lots * uint64(1+r.Intn(150)) / 100
			p.acts = append(p.acts, dAct{step: r.Intn(steps), kind: dWash, id: id, a: pick(dAttackers[:3]), b: pick(dAttackers[:3]), lots: max(1, lots), away: away})
		}
		if r.Intn(2) == 0 {
			p.acts = append(p.acts, dAct{step: at + r.Intn(steps-at), kind: dGrab, id: id, a: weak, b: pick(dAttackers[:3])})
		}
		if r.Intn(2) == 0 {
			p.acts = append(p.acts, dAct{step: r.Intn(steps), kind: dDrain, id: id, a: other})
		}
	}
	// In and out around the end of a window.
	for range r.Intn(3) {
		s, x := r.Intn(steps-1), dAct{kind: dDeal, id: []string{dGoldPerp, dSilverPerp}[r.Intn(2)], a: pick(dAttackers[:3]), lots: size(3_000), away: int64(1 - 2*r.Intn(2))}
		x.step = s
		y := x
		y.step, y.away = s+1, -x.away
		p.acts = append(p.acts, x, y)
	}
	return p
}

func (p dPlan) mutate(r *rand.Rand) dPlan {
	p.acts = append([]dAct(nil), p.acts...)
	moves := map[string][]int64{}
	for id, m := range p.moves {
		moves[id] = append([]int64(nil), m...)
	}
	p.moves = moves
	for range 1 + r.Intn(3) {
		x := &p.acts[r.Intn(len(p.acts))]
		switch r.Intn(5) {
		case 0:
			x.lots = max(1, x.lots*uint64(40+r.Intn(130))/100)
		case 1:
			x.away = x.away * int64(20+r.Intn(200)) / 100
		case 2:
			x.step = r.Intn(len(p.waits))
		case 3:
			m := p.moves[x.id]
			m[r.Intn(len(m))] += r.Int63n(9) - 4
		default:
			p.acts = append(p.acts, *x)
		}
		if x.kind == dWash {
			x.away = min(900, max(-900, x.away))
		}
	}
	return p
}

// Five accounts of one attacker, two markets, an index that they know in
// advance, liquidations that they take over themselves, and trades around the
// end of funding windows. Trades with themselves must bring nothing that the
// same money, or a part of it, does not bring as margin, or closing in time.
func TestDTradingWithOneselfNeverPays(t *testing.T) {
	r := rand.New(rand.NewSource(*dSeed))
	type field struct {
		w   *dWorld
		c   perps.Config
		bps int64
	}
	var fields []field
	for _, f := range []struct {
		bps    uint32
		change func(*perps.Config)
	}{
		{10, func(c *perps.Config) {}},
		{2, func(c *perps.Config) { c.MinVolumeBps, c.CloseFactorBps, c.FundingShareBps = 2_500, 10_000, 0 }},
		{60, func(c *perps.Config) {
			c.InitialMarginBps, c.MaintenanceMarginBps, c.LiquidationBandBps, c.LiquidationFeeBps, c.FullMarginBps = 700, 600, 299, 1, 300
			c.MaxBasisBps, c.MaxFundingBps, c.LiquidatorShareBps, c.FundingShareBps = 150, 150, 10_000, 3_000
		}},
	} {
		w := dNew(t)
		w.setFee(f.bps)
		w.next(2)
		var c perps.Config
		for id, denom := range map[string]string{dGoldPerp: dGold, dSilverPerp: dSilver} {
			w.perp(id, denom, 1_000_000_000, func(x *perps.Config) { f.change(x); c = *x })
		}
		for _, name := range []string{"frank", "grace"} {
			w.fund(name, dusd(dRich))
		}
		for _, name := range []string{"eve", "erin", "dave", "carol"} {
			for _, id := range []string{dGoldPerp, dSilverPerp} {
				w.margin(name, id, 100_000_000_000)
			}
		}
		fields = append(fields, field{w, c, int64(f.bps)})
	}
	best := make([]dPlan, len(fields))
	rate := []float64{-9, -9, -9}
	played, sold, gifts, left, small := 0, 0, 0, 0, int64(0)
	for i := range *dPlans {
		f := fields[i%len(fields)]
		p := dPlanOf(r, f.c, f.bps)
		if from := best[i%len(fields)]; len(from.acts) > 0 && r.Intn(2) == 0 {
			p = from.mutate(r)
		}
		with, paid, sales := f.w.play(p, f.bps, dWay{wash: true})
		if paid == 0 {
			continue
		}
		played, sold = played+1, sold+sales
		without, _, _ := f.w.play(p, f.bps, dWay{})
		lots := int64(0)
		for _, x := range p.open {
			lots += int64(x.lots)
		}
		rounding := lots * (int64(len(p.waits)) + dTick)
		gain := with - without
		var ways []dWay
		for _, part := range []int64{0, 100, 50, 25, 12, 6, 3, 1} {
			ways = append(ways, dWay{gift: part, quiet: true}, dWay{gift: part})
		}
		for step := range p.waits {
			ways = append(ways, dWay{leave: 100, step: step}, dWay{leave: 25, step: step})
		}
		if gain > rounding {
			gifts++
		}
		for _, how := range ways {
			if gain <= rounding {
				break
			}
			other, _, _ := f.w.play(p, f.bps, how)
			gain = min(gain, with-other)
			if gain <= rounding && how.leave > 0 {
				left++
			}
		}
		require.LessOrEqual(t, gain, rounding, "a gain of %d for %d in fees at %d bps, plan %d: %+v", gain, paid, f.bps, i, p)
		small = max(small, gain)
		if x := float64(gain) / float64(paid); x > rate[i%len(fields)] {
			rate[i%len(fields)], best[i%len(fields)] = x, p
		}
	}
	for _, f := range fields {
		f.w.sound()
	}
	t.Logf("%d plans, %d liquidations. In %d the trades beat doing nothing. In %d of these closing an own position did as well, and in the others paying margin. At most %d units were left, within rounding. The best results for each unit of fees: %.3f",
		played, sold, gifts, left, small, rate)
	require.Positive(t, sold)
}

// Two victims fail by less than a mark can make up for, and the attackers know
// that the index falls by two percent in the next step. Keeping the victims
// alive until then is worth much more than the trades cost. It is the same with
// a small part of the money paid to them as margin, which anybody may do.
func TestDKeepingAVictimAliveIsCheaperWithMargin(t *testing.T) {
	w := dNew(t)
	w.setFee(2)
	w.next(2)
	for id, denom := range map[string]string{dGoldPerp: dGold, dSilverPerp: dSilver} {
		w.perp(id, denom, 1_000_000_000, func(c *perps.Config) { c.FundingShareBps = 0 })
	}
	for _, name := range []string{"eve", "erin", "dave", "carol"} {
		w.margin(name, dGoldPerp, 100_000_000_000)
	}
	// Funding would take from the victims what the mark gives them, so there is
	// none. With a tenth of value as margin and a maintenance margin of a twentieth, a
	// position fails when the index has fallen by 5.264 percent.
	still := make([]int64, 4)
	p := dPlan{fast: true, thin: map[string]int64{"alice": 100_050, "bob": 100_045}, waits: []time.Duration{0, 61 * time.Minute, 0, 0},
		moves: map[string][]int64{dGoldPerp: {0, -527, -200, 0}, dSilverPerp: still},
		open:  []dAct{{id: dGoldPerp, a: "alice", b: "eve", lots: 1_000}, {id: dGoldPerp, a: "bob", b: "eve", lots: 700}},
		acts:  []dAct{{id: dGoldPerp, a: "erin", b: "dave", lots: 2_500, away: 100}, {id: dGoldPerp, a: "dave", b: "erin", lots: 2_500, away: 100}}}
	nothing, _, _ := w.play(p, 2, dWay{})
	wash, paid, _ := w.play(p, 2, dWay{wash: true})
	best := nothing
	for _, part := range []int64{100, 50, 25, 12, 6, 3, 1} {
		gift, _, _ := w.play(p, 2, dWay{gift: part})
		t.Logf("%d%% of %d paid as margin brings %d", part, paid, gift-nothing)
		best = max(best, gift)
	}
	t.Logf("trades with oneself for %d in fees bring %d, and margin %d", paid, wash-nothing, best-nothing)
	require.Greater(t, wash, nothing, "the plan has to work, or it shows nothing")
	require.Greater(t, best, wash)
	w.sound()
}

// Eve has a large position that is about to fail, the opposite one, and many
// positions of one lot that fail with it. Eve liquidates the small ones first.
// A keeper must still get to the large one before it costs the insurance.
func TestDDustPositionsCannotDelayALiquidation(t *testing.T) {
	const dust, lots = 400, 10_000
	w := dNew(t)
	w.perp(dGoldPerp, dGold, 1_000_000_000)
	w.perp(dSilverPerp, dSilver, 1_000_000)
	for _, name := range []string{"eve", "carol"} {
		w.margin(name, dGoldPerp, 100_000_000_000)
	}
	w.margin("erin", dGoldPerp, lots*100_000*1_011/10_000)
	require.NoError(t, w.trade("erin", "eve", dGoldPerp, lots, 10_000))
	var names []string
	for i := range dust {
		name := fmt.Sprint("dust", i)
		w.fund(name, dusd(11_000))
		w.margin(name, dGoldPerp, 10_150)
		require.NoError(t, w.trade(name, "eve", dGoldPerp, 1, 10_000))
		names = append(names, name)
	}
	group := append([]string{"eve", "erin"}, names...)
	run := func(flood bool) (gain, drawn, waited int64) {
		saved := w.Ctx
		ctx, _ := saved.CacheContext()
		w.setCtx(ctx)
		defer w.setCtx(saved)
		before, _ := w.worth(group, true)
		left := names
		drift := int64(0)
		for _, price := range []int64{94_400, 92_000, 90_000, 87_000, 84_000, 84_000} {
			_, net := w.worth(group, false)
			was := w.index(dGoldPerp)
			w.price[dGold] = price
			drift += net[dGoldPerp] * (w.index(dGoldPerp) - was) * dTick
			w.next(1)
			for ; flood && len(left) > 0; left = left[1:] {
				_, err := w.closeOut(left[0], "eve", dGoldPerp, 1, uint64(w.index(dGoldPerp)))
				require.NoError(t, err)
			}
			w.sellOut("erin", "carol", "keeper", dGoldPerp)
			if w.perpPosition("erin", dGoldPerp).Lots == lots {
				waited++
			}
			// The keeper takes the small ones too. What it costs to leave them is
			// for TestDDustThatNobodySells.
			for _, name := range names {
				w.sellOut(name, "carol", "keeper", dGoldPerp)
			}
		}
		after, _ := w.worth(group, true)
		w.price[dGold] = 100_000
		return after - before - drift, w.perpMarket(dGoldPerp).InsuranceDrawn.Int64(), waited
	}
	gain, drawn, waited := run(false)
	t.Logf("without the small positions the insurance pays %d, eve's gain is %d, and the large one waits %d blocks", drawn, gain, waited)
	more, drawnNow, waitedNow := run(true)
	t.Logf("with %d of them the insurance pays %d, eve's gain is %d, and the large one waits %d blocks", dust, drawnNow, more, waitedNow)
	require.Zero(t, waitedNow, "nobody could liquidate the large position")
	require.LessOrEqual(t, drawnNow, drawn)
}

// The bounds that keep attackers away leave honest use alone: trades, funding
// in the right direction, and liquidations that pay the one who does them and
// leave the position better than it was.
func TestDHonestUseWithinTheBounds(t *testing.T) {
	for name, change := range map[string]func(*perps.Config){
		"usual": func(*perps.Config) {},
		"widest": func(c *perps.Config) {
			c.LiquidationBandBps, c.LiquidationFeeBps, c.FullMarginBps, c.MaxFundingBps, c.MinVolumeBps = 250, 250, 500, 125, 2_500
		},
		"tight": func(c *perps.Config) {
			c.InitialMarginBps, c.MaintenanceMarginBps, c.LiquidationBandBps, c.LiquidationFeeBps, c.FullMarginBps = 200, 100, 25, 25, 50
			c.MaxBasisBps, c.MaxFundingBps, c.FillBandBps = 25, 25, 100
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := dNew(t)
			var c perps.Config
			w.perp(dGoldPerp, dGold, 1_000_000_000, func(x *perps.Config) { change(x); c = *x })
			w.perp(dSilverPerp, dSilver, 1_000_000)
			for _, who := range []string{"bob", "carol", "dave"} {
				w.margin(who, dGoldPerp, 10_000_000_000)
			}
			const lots = 1_000
			w.margin("alice", dGoldPerp, lots*100_000/10_000*int64(c.InitialMarginBps+11))
			require.NoError(t, w.trade("alice", "bob", dGoldPerp, lots, 10_000))
			// A window in which as much is traded as is open, half a percent high.
			w.next(1)
			require.NoError(t, w.trade("carol", "dave", dGoldPerp, lots, 10_050))
			require.NoError(t, w.trade("dave", "carol", dGoldPerp, lots, 10_050))
			open := w.perpMarket(dGoldPerp)
			w.SkipTime(time.Hour)
			w.next(1)
			w.accrue()
			m := w.perpMarket(dGoldPerp)
			paid := m.FundingIndex.Sub(open.FundingIndex).Int64()
			require.Positive(t, paid, "longs pay when trades are above the index")
			mark, _ := m.Mark(10_000)
			t.Logf("a premium of 50 bps with the volume of the open interest: longs pay %d of 100,000 for a window, and the mark is %d of 10,000", paid, mark)

			// The index falls by a basis point at a time until alice fails, and
			// then until somebody earns more than the fee by taking over.
			keeper, had := w.has(w.who("keeper"), Denom), w.perpMarket(dGoldPerp).Insurance
			fails, sold := int64(0), int64(0)
			for price := int64(100_000); price > 0 && sold == 0; price -= 10 {
				w.quote(dGold, price)
				m, p := w.perpMarket(dGoldPerp), w.perpPosition("alice", dGoldPerp)
				p.SettleFunding(m)
				index := uint64(price / 10)
				if missing, _ := p.Lacking(m, index); !missing.IsPositive() {
					continue
				}
				risk := p.Risk(m.Terms, index)
				if fails == 0 {
					fails = risk.Equity.MulRaw(10_000).Quo(risk.Value).Int64()
				}
				part := (uint64(lots)*uint64(c.CloseFactorBps) + 9_999) / 10_000
				if !risk.Equity.GT(risk.Required(c.FullMarginBps)) {
					part = lots
				}
				taken, err := w.closeOut("alice", "carol", dGoldPerp, part, index-index*15/10_000)
				if err != nil {
					continue
				}
				sold = risk.Equity.MulRaw(10_000).Quo(risk.Value).Int64()
				after, now := w.perpPosition("alice", dGoldPerp), w.perpMarket(dGoldPerp)
				after.SettleFunding(now)
				t.Logf("alice fails with %d bps left. At %d bps a taker gets 15 bps, and the liquidator %s", fails, sold, taken.LiquidatorFee)
				require.Zero(t, taken.Shortfall.Int64())
				if after.Lots != 0 {
					require.True(t, after.Risk(now.Terms, index).Improved(risk))
				}
			}
			require.Positive(t, sold, "nobody would have taken it over")
			require.Greater(t, w.has(w.who("keeper"), Denom), keeper)
			require.True(t, w.perpMarket(dGoldPerp).Insurance.GTE(had))
			require.NoError(t, w.trade("bob", "carol", dGoldPerp, 10, uint64(w.index(dGoldPerp))), "trading goes on")
			w.do(&perps.MsgWithdraw{Trader: w.who("dave"), OperationId: w.op(), Market: dGoldPerp, Amount: sdk.NewInt64Coin(Denom, 1_000).Amount}, nil)
			w.sound()
		})
	}
}
