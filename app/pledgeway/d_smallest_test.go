package pledgeway_test

import (
	"fmt"
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	queue "github.com/terra-money/core/v2/x/liquidationqueue/types"
	lend "github.com/terra-money/core/v2/x/marketrisk/types"
	risk "github.com/terra-money/core/v2/x/operationalrisk/types"
	perps "github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

func (w *dWorld) trip(id string, to risk.State) {
	w.t.Helper()
	w.do(&risk.MsgTrip{Signer: w.who("guardian"), Scope: risk.ScopeID(risk.TypeMarket, id), TargetState: to, Reason: "test"}, nil)
}

// reconfigure changes a market that is live, as its owner and the risk
// authority would, and waits until it holds.
func (w *dWorld) reconfigure(id string, change func(*perps.Config)) error {
	w.t.Helper()
	c := w.perpMarket(id).Config
	change(&c)
	var res perps.MsgProposeConfigResponse
	if err := w.send(&perps.MsgProposeConfig{Owner: w.who("owner"), Market: id, Config: c}, &res); err != nil {
		return err
	}
	pending, err := w.App.Keepers.PerpetualsKeeper.Pending.Get(w.Ctx, id)
	require.NoError(w.t, err)
	if err := w.send(&perps.MsgApproveConfig{RiskAuthority: w.who("riskauth"), Market: id, Commitment: pending.Commitment, EffectiveHeight: w.Height() + 6}, nil); err != nil {
		return err
	}
	w.next(7)
	w.accrue()
	require.Equal(w.t, c.MinPositionLots, w.perpMarket(id).Config.MinPositionLots)
	return nil
}

// The least smallest position that goes live really pays: at half the index,
// the smallest sale of such a position brings the liquidator what the gas
// costs. One lot less is refused.
func TestDTheSmallestSalePaysForItsGas(t *testing.T) {
	r := rand.New(rand.NewSource(*dSeed))
	for i := range 12 {
		cost := 1 + r.Int63n(20_000)
		change := func(least uint64) func(*perps.Config) {
			return func(c *perps.Config) {
				c.LiquidationCost, c.MinPositionLots = dn(cost), least
				c.LiquidatorShareBps, c.CloseFactorBps = uint32(2_000+1_000*(i%9)), uint32(1_000+900*(i%11))
			}
		}
		w := dNew(t)
		c := perps.Config{}
		require.Error(t, w.openPerp(dGoldPerp, dGold, 1_000_000_000, func(x *perps.Config) { change(1)(x); x.LiquidationCost = dn(1_000_000_000_000); c = *x }))
		change(1)(&c)
		terms := w.perpMarket(dGoldPerp).Terms
		n, ok := c.SafePositionLots(terms, 10_000)
		require.True(t, ok)
		least := n.Uint64()
		// By hand: the liquidator's part of a sale of s lots at half the index.
		income := func(s uint64) int64 {
			return int64(s) * 5_000 * dTick * int64(c.LiquidationFeeBps) / 10_000 * int64(c.LiquidatorShareBps) / 10_000
		}
		smallest := func(p uint64) uint64 { return (p*uint64(c.CloseFactorBps) + 9_999) / 10_000 }
		require.GreaterOrEqual(t, income(smallest(least)), cost-1)
		if least > 1 {
			require.LessOrEqual(t, income(smallest(least-1)), cost, "the least is too much")
			require.Error(t, dNew(t).openPerp(dGoldPerp, dGold, 1_000_000_000, change(least-1)))
		}
		if i%3 > 0 {
			continue
		}
		w = dNew(t)
		w.perp(dGoldPerp, dGold, 1_000_000_000, change(least))
		w.perp(dSilverPerp, dSilver, 1_000_000)
		for _, name := range []string{"eve", "carol"} {
			w.margin(name, dGoldPerp, 100_000_000_000)
		}
		w.price[dGold] = 50_000
		w.next(1)
		lots := int64(least)
		w.fund("weak", dusd(lots*100_000))
		w.margin("weak", dGoldPerp, lots*50_000*1_011/10_000+1)
		require.NoError(t, w.trade("weak", "eve", dGoldPerp, least, 5_000))
		// Enough below the margin for the whole fee.
		w.price[dGold] = 46_800
		w.next(1)
		before := w.has(w.who("keeper"), Denom)
		sold := min(smallest(least), least)
		if least-sold < least {
			sold = least
		}
		_, err := w.closeOut("weak", "carol", dGoldPerp, sold, 4_680)
		require.NoError(t, err)
		paid := w.has(w.who("keeper"), Denom) - before
		t.Logf("a cost of %d needs %d lots, and a sale of %d paid %d", cost, least, sold, paid)
		require.GreaterOrEqual(t, paid, cost*46_800/50_000-2)
	}
}

// Whatever the owner calls the cost, the market is refused or works.
func TestDAnAbsurdCostIsRefusedOrHarmless(t *testing.T) {
	huge := sdkmath.OneInt().MulRaw(1 << 62).MulRaw(1 << 62).MulRaw(16)
	for _, cost := range []sdkmath.Int{huge, huge.AddRaw(1), dn(1 << 62), dn(0), dn(-1)} {
		for _, least := range []uint64{1, 500_000} {
			w := dNew(t)
			require.Error(t, w.tryPerp(dGoldPerp, dGold, func(x *perps.Config) { x.LiquidationCost, x.MinPositionLots = cost, least }), "%s and %d", cost, least)
		}
	}
	// As much as max_position_lots allows. Each position is as large as may be.
	w := dNew(t)
	w.perp(dGoldPerp, dGold, 1_000_000_000, func(x *perps.Config) { x.LiquidationCost, x.MinPositionLots = dn(31_250_000), 500_000 })
	require.Error(t, dNew(t).tryPerp(dGoldPerp, dGold, func(x *perps.Config) { x.LiquidationCost, x.MinPositionLots = dn(40_000_000), 500_000 }))
}

// tryPerp is openPerp for configs that may be refused at any step.
func (w *dWorld) tryPerp(id, index string, change func(*perps.Config)) error {
	c := perps.Config{}
	probe := dNew(w.t)
	probe.perp("acme/probe", dSilver, 1_000_000_000, func(x *perps.Config) { c = *x })
	change(&c)
	if err := c.Validate(); err != nil {
		return err
	}
	return w.openPerp(id, index, 1_000_000_000, change)
}

// Governance raises the smallest position above most of those that are open.
// Each one can still be made smaller, closed, and sold when it fails, also to
// somebody without a position.
func TestDARaisedMinimumTrapsNobody(t *testing.T) {
	w := dNew(t)
	w.perp(dGoldPerp, dGold, 1_000_000_000)
	w.perp(dSilverPerp, dSilver, 1_000_000)
	for _, name := range []string{"eve", "carol"} {
		w.margin(name, dGoldPerp, 100_000_000_000)
	}
	sizes := []int64{1, 2, 3, 7, 9, 10, 11, 13, 19, 20, 27, 39, 41, 100}
	var names []string
	for i, lots := range sizes {
		name := fmt.Sprint("held", i)
		w.fund(name, dusd(lots*30_000))
		w.margin(name, dGoldPerp, lots*10_150)
		require.NoError(t, w.trade(name, "eve", dGoldPerp, uint64(lots), 10_000))
		names = append(names, name)
	}
	require.NoError(t, w.reconfigure(dGoldPerp, func(c *perps.Config) { c.MinPositionLots = 10 }))
	for i, name := range names {
		lots := uint64(sizes[i])
		w.fork(func() {
			require.NoError(t, w.trade("eve", name, dGoldPerp, lots, 10_000), "closing %d lots", lots)
		})
		if lots > 1 && (lots <= 9 || lots >= 11) {
			w.fork(func() {
				require.NoError(t, w.trade("eve", name, dGoldPerp, 1, 10_000), "%d lots, one less", lots)
			})
		}
		for _, price := range []int64{94_000, 93_000, 91_500, 90_000, 85_000} {
			for _, least := range []uint64{0, 1} {
				w.fork(func() {
					w.price[dGold] = price
					w.next(1)
					fresh := fmt.Sprint("fresh", i)
					w.fund(fresh, dusd(100_000_000))
					w.margin(fresh, dGoldPerp, 100_000_000)
					if least == 0 {
						require.Positive(t, w.sellOut(name, fresh, "keeper", dGoldPerp), "%d lots at %d", lots, price)
						return
					}
					// The keeper asks for all and takes what is allowed.
					require.NoError(t, w.send(&perps.MsgLiquidate{Liquidator: w.who("keeper"), OperationId: w.op(), Market: dGoldPerp, Trader: w.who(name),
						OrderId: w.perpOrder(fresh, dGoldPerp, perps.Side_SIDE_BUY, lots, uint64(price/10), false), Lots: lots, MinLots: 1, Price: uint64(price / 10)}, nil), "%d lots at %d", lots, price)
				})
			}
		}
	}
	w.reborn()
}

// After a restriction positions can only become smaller. Nobody has less than
// the minimum, and as many are long as short, so all of them must be able to
// leave.
func TestDReduceOnlyLetsEverybodyOut(t *testing.T) {
	for name, raised := range map[string]bool{"always the same minimum": false, "a minimum that was raised": true} {
		t.Run(name, func(t *testing.T) {
			w := dNew(t)
			w.perp(dGoldPerp, dGold, 1_000_000_000, func(c *perps.Config) {
				if !raised {
					c.MinPositionLots = 10
				}
			})
			w.perp(dSilverPerp, dSilver, 1_000_000)
			for _, name := range []string{"alice", "bob", "carol", "dave", "erin", "eve"} {
				w.margin(name, dGoldPerp, 1_000_000)
			}
			type pair struct {
				buyer, seller string
				lots          uint64
			}
			var closing []pair
			if raised {
				require.NoError(t, w.trade("alice", "carol", dGoldPerp, 5, 10_000))
				require.NoError(t, w.trade("alice", "dave", dGoldPerp, 5, 10_000))
				require.NoError(t, w.reconfigure(dGoldPerp, func(c *perps.Config) { c.MinPositionLots = 10 }))
				closing = []pair{{"carol", "alice", 5}, {"dave", "alice", 5}}
			} else {
				// Two are long 15 lots and three are short 10, by way of eve.
				for _, p := range []pair{{"alice", "eve", 15}, {"bob", "eve", 15}, {"eve", "carol", 10}, {"eve", "dave", 10}, {"eve", "erin", 10}} {
					require.NoError(t, w.trade(p.buyer, p.seller, dGoldPerp, p.lots, 10_000))
				}
				closing = []pair{{"carol", "alice", 10}, {"dave", "alice", 5}, {"dave", "bob", 5}, {"erin", "bob", 10}}
			}
			require.Zero(t, w.perpPosition("eve", dGoldPerp).Lots)
			w.trip(dGoldPerp, dRestricted)
			require.Error(t, w.trade("bob", "eve", dGoldPerp, 10, 10_000), "nobody opens anything now")
			var matches []perps.Match
			for _, p := range closing {
				matches = append(matches, perps.Match{FillId: w.op(), Lots: p.lots, Price: 10_000,
					BuyOrder: w.perpOrder(p.buyer, dGoldPerp, perps.Side_SIDE_BUY, p.lots, 10_000, true), SellOrder: w.perpOrder(p.seller, dGoldPerp, perps.Side_SIDE_SELL, p.lots, 10_000, true)})
			}
			err := w.send(&perps.MsgSettleFills{Executor: w.who("keeper"), Market: dGoldPerp, Matches: matches}, nil)
			require.NoError(t, err, "everybody signed to leave, and all orders fit")
			require.Zero(t, w.perpMarket(dGoldPerp).LongLots)
		})
	}
}

// The owner has the scope restrict new loans, and no sales, once 8,000 of
// collateral is sold in five blocks. The largest sales must count for that.
func TestDLargeSalesCountForTheBreaker(t *testing.T) {
	for name, c := range map[string]struct {
		budget, size int64
		loans        int
	}{
		"one that fits":          {10_000, 9_000, 1},
		"one beyond the budget":  {10_000, 40_000, 1},
		"four that add up":       {10_000, 3_800, 4},
		"a budget without limit": {1_000_000_000, 40_000, 1},
	} {
		t.Run(name, func(t *testing.T) {
			w := dNew(t)
			w.throughput, w.breaker = c.budget, 8_000
			w.lending("owner", "acme/loans", dGold, 50_000_000)
			names := []string{"alice", "bob", "carol", "dave"}[:c.loans]
			for _, name := range names {
				w.loan(name, "acme/loans", c.size, c.size*60)
			}
			_, err := w.bid("bidder", "acme/loans-queue", 0, 100_000_000)
			require.NoError(t, err)
			w.next(5)
			w.quote(dGold, 67_000)
			sold := int64(0)
			for _, name := range names {
				res, err := w.seize(name, "acme/loans")
				require.NoError(t, err)
				sold += res.Seized.Int64()
			}
			w.next(1)
			d, err := w.App.Keepers.OperationalRiskKeeper.Check(w.Ctx, risk.Request{Scope: risk.ScopeID(risk.TypeMarket, "acme/loans"), Action: lend.ActionBorrow, Operation: "x", Amounts: []risk.Amount{{Measure: Denom, Amount: dn(1)}}})
			require.NoError(t, err)
			require.Equal(t, dRestricted, d.State, "%d sold did not trip a limit of 8,000", sold)
			w.reborn()
			w.sound()
		})
	}
}

// A sale beyond the budget is no way around a stop.
func TestDAStopHoldsWithoutRoomInTheBudget(t *testing.T) {
	w := dNew(t)
	w.throughput = 10
	w.lending("owner", "acme/loans", dGold, 50_000_000, func(*lend.Config, *queue.Terms) {})
	for _, name := range []string{"alice", "bob"} {
		w.loan(name, "acme/loans", 10_000, 600_000)
	}
	_, err := w.bid("bidder", "acme/loans-queue", 0, 100_000_000)
	require.NoError(t, err)
	w.next(5)
	w.quote(dGold, 67_000)
	_, err = w.seize("alice", "acme/loans")
	require.NoError(t, err)
	w.trip("acme/loans", dRestricted)
	_, err = w.seize("bob", "acme/loans")
	require.ErrorIs(t, err, pledgeway.ErrHeld)
	w.sound()
}
