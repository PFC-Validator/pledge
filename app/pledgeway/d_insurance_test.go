package pledgeway_test

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	perps "github.com/terra-money/core/v2/x/perpetuals/types"
)

// group opens positions of so many lots with the least margin, each in an
// account of its own and all against eve.
func (w *dWorld) group(prefix string, count int, lots, margin int64) (names []string) {
	w.t.Helper()
	for i := range count {
		name := fmt.Sprint(prefix, i)
		w.fund(name, dusd(2*margin))
		w.margin(name, dGoldPerp, margin)
		require.NoError(w.t, w.trade(name, "eve", dGoldPerp, uint64(lots), 10_000))
		names = append(names, name)
	}
	return names
}

func (w *dWorld) fork(f func()) {
	saved, price := w.Ctx, w.price[dGold]
	ctx, _ := saved.CacheContext()
	w.setCtx(ctx)
	f()
	w.setCtx(saved)
	w.price[dGold] = price
}

func (w *dWorld) gasOf(do func()) uint64 {
	before := w.Ctx.GasMeter().GasConsumed()
	do()
	return w.Ctx.GasMeter().GasConsumed() - before
}

// Nobody sells positions of one lot, because the gas is worth more than the
// fee. This shows what they cost the insurance for each lot when the index
// goes on falling, and what opening and selling one costs in gas.
func TestDDustThatNobodySells(t *testing.T) {
	const count = 100
	w := dNew(t)
	w.perp(dGoldPerp, dGold, 1_000_000_000)
	w.perp(dSilverPerp, dSilver, 1_000_000)
	for _, name := range []string{"eve", "carol"} {
		w.margin(name, dGoldPerp, 100_000_000_000)
	}
	var names []string
	opened := w.gasOf(func() { names = w.group("dust", count, 1, 10_150) })
	all := append([]string{"eve"}, names...)
	for _, price := range []int64{95_000, 90_000, 80_000, 70_000, 50_000, 20_000} {
		w.fork(func() {
			before, _ := w.worth(all, true)
			start := w.has(w.who("keeper"), Denom)
			w.price[dGold] = price
			w.next(1)
			failing := 0
			gas := w.gasOf(func() {
				for _, name := range names {
					failing += w.sellOut(name, "carol", "keeper", dGoldPerp)
				}
			})
			after, _ := w.worth(all, true)
			drawn := w.perpMarket(dGoldPerp).InsuranceDrawn.Int64()
			// The index took from them what they are short of eve's gain.
			require.LessOrEqual(t, drawn, count*max(0, (100_000-price)-10_050+price/100+10))
			t.Logf("index %d: %d sold for %d gas each, opened for %d each. The keeper gets %d each, the insurance pays %d for each lot, and the group gains %d for each",
				price, failing, gas/uint64(max(1, failing)), opened/count, (w.has(w.who("keeper"), Denom)-start)/count, drawn/count, (after-before)/count)
		})
	}
	w.sound()
}

// A market has a smallest position. No liquidation may leave less than that,
// or the rest is what the minimum was to prevent.
func TestDALiquidationLeavesNoDust(t *testing.T) {
	w := dNew(t)
	w.perp(dGoldPerp, dGold, 1_000_000_000, func(c *perps.Config) { c.MinPositionLots = 10 })
	for _, name := range []string{"eve", "carol"} {
		w.margin(name, dGoldPerp, 100_000_000_000)
	}
	name := w.group("weak", 1, 12, 12*10_150)[0]
	require.NoError(t, w.trade("carol", "eve", dGoldPerp, 100, 10_000))
	require.Error(t, w.trade("eve", name, dGoldPerp, 11, 10_000))
	w.price[dGold] = 91_500
	w.next(1)
	_, err := w.closeOut(name, "carol", dGoldPerp, 11, 9_150)
	t.Logf("a sale of 11 of 12 lots: %v, and %d are left", err, w.perpPosition(name, dGoldPerp).Lots)
	left := w.perpPosition(name, dGoldPerp).Lots
	require.True(t, left == 0 || left >= 10, "a position of %d lots is left", left)
}

// The part that the close factor allows can be less than the smallest position.
// Somebody without a position must still be able to take it over.
func TestDANewTakerCanBuyWhatFails(t *testing.T) {
	for _, lots := range []int64{10, 20, 30, 60} {
		t.Run(fmt.Sprintf("%d lots", lots), func(t *testing.T) {
			w := dNew(t)
			w.perp(dGoldPerp, dGold, 1_000_000_000, func(c *perps.Config) { c.MinPositionLots = 10 })
			for _, name := range []string{"eve", "carol"} {
				w.margin(name, dGoldPerp, 100_000_000_000)
			}
			name := w.group("weak", 1, lots, lots*10_150)[0]
			var waited []int64
			for price := int64(94_600); price >= 91_000; price -= 200 {
				w.price[dGold] = price
				w.next(1)
				if w.sellOut(name, "carol", "keeper", dGoldPerp) > 0 {
					break
				}
				waited = append(waited, price)
			}
			if len(waited) > 0 {
				t.Logf("nobody can take it over from %d to %d", waited[0], waited[len(waited)-1])
			}
			require.LessOrEqual(t, len(waited), 2)
		})
	}
}

// Nothing is sold for some blocks of a fall, because there is no taker, no
// keeper, or no room in the blocks. This shows what a group with both sides
// gains by it. Filling a block costs its gas limit times the gas price.
func TestDWhatADelayIsWorth(t *testing.T) {
	w := dNew(t)
	w.perp(dGoldPerp, dGold, 1_000_000_000)
	w.perp(dSilverPerp, dSilver, 1_000_000)
	for _, name := range []string{"eve", "carol"} {
		w.margin(name, dGoldPerp, 100_000_000_000)
	}
	const lots = 10_000
	name := w.group("large", 1, lots, lots*100_000*1_011/10_000)[0]
	path := []int64{94_400, 92_000, 90_000, 87_000, 84_000, 84_000}
	last := int64(0)
	for delay := range len(path) {
		w.fork(func() {
			before, _ := w.worth([]string{name, "eve"}, true)
			drift := int64(0)
			gas := uint64(0)
			for i, price := range path {
				_, net := w.worth([]string{name, "eve"}, false)
				drift += net[dGoldPerp] * (price - w.price[dGold]) / 10 * dTick
				w.price[dGold] = price
				w.next(1)
				if i >= delay {
					gas = max(gas, w.gasOf(func() { w.sellOut(name, "carol", "keeper", dGoldPerp) }))
				}
			}
			after, _ := w.worth([]string{name, "eve"}, true)
			drawn := w.perpMarket(dGoldPerp).InsuranceDrawn.Int64()
			t.Logf("%d blocks without a sale: the insurance pays %d and the group gains %d. All sales of one block use %d gas", delay, drawn, after-before-drift, gas)
			if delay == 0 {
				require.Zero(t, drawn)
			}
			require.GreaterOrEqual(t, drawn, last)
			last = drawn
		})
	}
	w.sound()
}

// The scope limits how much is liquidated by value. A group with a position as
// large as that sells it first, in small parts, and another one of theirs has
// to wait. A market should not go live with such a limit.
func TestDATightBudgetIsRefused(t *testing.T) {
	const lots = 10_000
	drawn := map[bool]int64{}
	for _, tight := range []bool{false, true} {
		w := dNew(t)
		if tight {
			// One such position in five blocks.
			w.perpBudget = lots * 100_000
		}
		if err := w.openPerp(dGoldPerp, dGold, 1_000_000_000); err != nil {
			require.True(t, tight)
			t.Logf("refused: %v", err)
			return
		}
		for _, name := range []string{"eve", "carol"} {
			w.margin(name, dGoldPerp, 100_000_000_000)
		}
		names := w.group("large", 3, lots, lots*100_000*1_011/10_000)
		for _, price := range []int64{94_400, 92_000, 90_000, 87_000, 84_000, 81_000, 78_000} {
			w.price[dGold] = price
			w.next(1)
			for _, name := range names {
				w.sellOut(name, "carol", "keeper", dGoldPerp)
			}
		}
		drawn[tight] = w.perpMarket(dGoldPerp).InsuranceDrawn.Int64()
		w.sound()
	}
	t.Logf("without a limit the insurance pays %d, and with one of a third of all lots, which was accepted, %d", drawn[false], drawn[true])
	require.LessOrEqual(t, drawn[true], drawn[false], "a market went live with a limit that costs its insurance")
}

// A friend takes over a position of the same person and is the liquidator too,
// at every index around the point where nothing is left. A position that has
// nothing pays no fee. All that this may bring is what the index took, and the
// band for the taker.
func TestDAFriendlyKeeperGainsNothing(t *testing.T) {
	const lots = 1_000
	w := dNew(t)
	w.perp(dGoldPerp, dGold, 1_000_000_000)
	w.perp(dSilverPerp, dSilver, 1_000_000)
	for _, name := range []string{"eve", "dave", "carol"} {
		w.margin(name, dGoldPerp, 100_000_000_000)
	}
	name := w.group("friend", 1, lots, lots*100_000*1_011/10_000)[0]
	group := []string{name, "eve", "dave", "frank"}
	w.fund("frank", dusd(1))
	most, at := int64(-1<<60), int64(0)
	for price := int64(94_400); price >= 86_000; price -= 100 {
		w.fork(func() {
			before, _ := w.worth(group, true)
			_, net := w.worth(group, false)
			drift := net[dGoldPerp] * (price - w.price[dGold]) / 10 * dTick
			w.price[dGold] = price
			w.next(1)
			m, p := w.perpMarket(dGoldPerp), w.perpPosition(name, dGoldPerp)
			equity := p.Risk(m.Terms, uint64(price/10)).Equity.Int64()
			w.sellOut(name, "dave", "frank", dGoldPerp)
			after, _ := w.worth(group, true)
			paid := w.perpMarket(dGoldPerp).InsuranceDrawn.Int64()
			gap := max(0, -equity)
			gain := after - before - drift - gap
			if gain > most {
				most, at = gain, price
			}
			allowed := int64(0)
			if equity < 0 {
				allowed = lots * price / 100
			}
			require.LessOrEqual(t, gain, allowed+lots, "at %d", price)
			require.LessOrEqual(t, paid, gap+allowed+lots, "at %d", price)
		})
	}
	t.Logf("beyond what the index took, the group gains at most %d, at an index of %d, for a position worth %d", most, at, lots*at)
	w.sound()
}

// A group with positions of all sizes on both sides acts first in every block.
// They know the index, trade with themselves, pay in and out, and liquidate one
// another in parts, at the worst price and with takers of their own. A keeper
// comes last and sells what fails. The insurance may pay for what the index
// takes beyond a margin in one block, and the band for the taker, and no more.
func TestDInsuranceDoesNotPayAGroup(t *testing.T) {
	runs, paying, total, missing, jumps := *dPlans, 0, int64(0), int64(0), 0
	r := rand.New(rand.NewSource(*dSeed))
	for i, f := range []struct {
		bps    uint32
		change func(*perps.Config)
	}{
		{10, func(*perps.Config) {}},
		{2, func(c *perps.Config) { c.MinPositionLots, c.CloseFactorBps, c.FundingShareBps = 5, 1_000, 0 }},
		{60, func(c *perps.Config) {
			c.InitialMarginBps, c.MaintenanceMarginBps, c.LiquidationBandBps, c.LiquidationFeeBps, c.FullMarginBps = 700, 600, 299, 1, 300
			c.MaxBasisBps, c.MaxFundingBps, c.LiquidatorShareBps = 150, 150, 10_000
		}},
	} {
		w := dNew(t)
		w.setFee(f.bps)
		w.next(2)
		var c perps.Config
		w.perp(dGoldPerp, dGold, 10_000_000_000, func(x *perps.Config) { f.change(x); c = *x })
		w.perp(dSilverPerp, dSilver, 1_000_000)
		for _, name := range []string{"eve", "erin", "dave", "carol"} {
			w.margin(name, dGoldPerp, 100_000_000_000)
		}
		weak := make([]string, 8)
		for j := range weak {
			weak[j] = fmt.Sprint("member", j)
			w.fund(weak[j], dusd(dRich/100))
		}
		group := append([]string{"eve", "erin", "dave"}, weak...)
		for range runs / 3 {
			w.fork(func() {
				up := int64(1 - 2*r.Intn(2))
				for j, name := range weak {
					lots := int64(5 + r.Intn(20))
					if j < 3 {
						lots = 5 + r.Int63n(3_000)
					}
					w.margin(name, dGoldPerp, lots*100_000*(int64(c.InitialMarginBps)+int64(f.bps)+2+r.Int63n(20))/10_000+1)
					buyer, seller := name, "eve"
					if (r.Intn(4) == 0) == (up < 0) {
						buyer, seller = seller, buyer
					}
					require.NoError(t, w.trade(buyer, seller, dGoldPerp, uint64(lots), 10_000))
				}
				for range 8 {
					move := r.Int63n(int64(c.MaintenanceMarginBps)*3/2) - int64(c.MaintenanceMarginBps)/4
					if r.Intn(5) == 0 {
						move += int64(c.InitialMarginBps)
					}
					jump := move > int64(c.MaintenanceMarginBps)/2
					before := w.perpMarket(dGoldPerp).InsuranceDrawn.Int64()
					w.price[dGold] = max(1_000, w.price[dGold]-up*w.price[dGold]*move/10_000)
					w.SkipTime(time.Duration(r.Intn(2)) * 59 * time.Minute)
					w.next(1)
					w.accrue()
					if w.perpMarket(dGoldPerp).Lifecycle != perps.Lifecycle_LIFECYCLE_ACTIVE {
						return
					}
					index := w.index(dGoldPerp)
					allowed, gap := int64(0), int64(0)
					for _, name := range group {
						m, p := w.perpMarket(dGoldPerp), w.perpPosition(name, dGoldPerp)
						p.SettleFunding(m)
						if e := p.Risk(m.Terms, uint64(index)).Equity.Int64(); e < 0 {
							worth := int64(p.AbsLots()) * index * dTick
							gap, allowed = gap-e, allowed-e+worth*int64(c.LiquidationBandBps)/10_000+int64(p.AbsLots())*dTick
						}
					}
					for range 12 {
						a, b := weak[r.Intn(len(weak))], []string{"eve", "erin", "dave"}[r.Intn(3)]
						lots := w.perpPosition(a, dGoldPerp).Lots
						away := r.Int63n(int64(2*c.FillBandBps)+1) - int64(c.FillBandBps)
						at := uint64(max(1, index+index*away/10_000))
						part := uint64(1 + r.Int63n(1+max(lots, -lots)))
						switch r.Intn(7) {
						case 0:
							_ = w.trade(a, b, dGoldPerp, part, at)
						case 1:
							_ = w.trade(b, a, dGoldPerp, part, at)
						case 2:
							_ = w.trade("erin", "dave", dGoldPerp, 1+uint64(r.Intn(3_000)), at)
						case 3:
							_ = w.send(&perps.MsgWithdraw{Trader: w.who(a), OperationId: w.op(), Market: dGoldPerp, Amount: dn(0)}, nil)
						case 4:
							_ = w.send(&perps.MsgDeposit{Payer: w.who(b), OperationId: w.op(), Market: dGoldPerp, Trader: w.who(a), Amount: dn(1 + r.Int63n(100_000))}, nil)
						default:
							slip := index * r.Int63n(int64(c.LiquidationBandBps)+1) / 10_000
							if lots < 0 {
								slip = -slip
							}
							_, _ = w.closeOut(a, b, dGoldPerp, part, uint64(max(1, index-slip)))
						}
					}
					for _, name := range group {
						w.sellOut(name, "carol", "keeper", dGoldPerp)
					}
					paid := w.perpMarket(dGoldPerp).InsuranceDrawn.Int64() - before
					total, missing = total+paid, missing+gap
					if paid > 0 {
						paying++
						if jump {
							jumps++
						}
					}
					require.LessOrEqual(t, paid, allowed, "seed %d, market %d: %d was missing", *dSeed, i, gap)
				}
				w.sound()
			})
		}
	}
	t.Logf("in %d blocks the insurance paid, together %d, and at the index %d was missing. %d of these blocks had a move of more than half of the maintenance margin", paying, total, missing, jumps)
	require.Positive(t, paying)
}
