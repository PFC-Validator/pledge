package pledgeway_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The market falls while the price stands still. Then the price follows at once.
// This is what the insurance pays for a position that had just the initial margin
// at the old price, in hundredths of a percent of what it was worth. A new loan of
// 60% costs its lender nothing, even with the largest discount for its buyers.
func TestEGapAfterAnOldPrice(t *testing.T) {
	const worth = 100_000_000
	paid := map[int64]int64{}
	for _, fall := range []int64{80, 100, 111, 200, 300} {
		w := dNew(t)
		w.perp("acme/gold", dGold, 50_000_000)
		// The fee of the trade is a thousandth.
		w.margin("alice", "acme/gold", 10_100_000)
		w.margin("bob", "acme/gold", 500_000_000)
		w.margin("carol", "acme/gold", 500_000_000)
		require.NoError(t, w.trade("alice", "bob", "acme/gold", 1_000, 10_000))
		w.lending("owner", "acme/loans", dSilver, 50_000_000)
		w.loan("dave", "acme/loans", 100_000, 6_000_000)
		_, err := w.bid("erin", "acme/loans-queue", 2, 20_000_000)
		require.NoError(t, err)
		w.next(5)
		insurance := w.perpMarket("acme/gold").Insurance
		w.price[dGold], w.price[dSilver] = 100_000-fall*100, 100_000-fall*100
		w.next(1)
		w.sellOut("alice", "carol", "keeper", "acme/gold")
		for range 5 {
			if _, err := w.seize("dave", "acme/loans"); err != nil {
				break
			}
		}
		paid[fall] = insurance.Sub(w.perpMarket("acme/gold").Insurance).Int64() * 10_000 / worth
		loans, err := w.App.Keepers.MarketRiskKeeper.Markets.Get(w.Ctx, "acme/loans")
		require.NoError(t, err)
		t.Logf("%.1f%% down: the insurance pays %d", float64(fall)/10, paid[fall])
		require.True(t, loans.DeficitTotal.IsZero(), "%d", fall)
	}
	require.LessOrEqual(t, paid[100], int64(0))
	require.InDelta(t, 200, paid[111], 20)
	require.InDelta(t, 1_080, paid[200], 20)
}
