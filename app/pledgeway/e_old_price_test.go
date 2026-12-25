package pledgeway_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"
)

// A proposer that hides votes keeps the last price for its block. This is what
// that costs a trader and a borrower who are just safe at the new price and not
// at the old one, when a block's move is 0.5% and when it is 1.7%. The buyer and
// the liquidator get what they lose.
func TestEOneBlockOfAnOldPrice(t *testing.T) {
	const top = 100_000
	for _, bps := range []int64{50, 170} {
		w := dNew(t)
		w.perp("acme/gold", dGold, 50_000_000)
		w.margin("alice", "acme/gold", 10_200_000)
		w.margin("bob", "acme/gold", 500_000_000)
		w.margin("carol", "acme/gold", 500_000_000)
		require.NoError(t, w.trade("alice", "bob", "acme/gold", 1_000, 10_000))
		m, p := w.perpMarket("acme/gold"), w.perpPosition("alice", "acme/gold")
		safe := int64(top / 10)
		for missing, _ := p.Lacking(m, uint64(safe-1)); !missing.IsPositive(); missing, _ = p.Lacking(m, uint64(safe-1)) {
			safe--
		}
		before := p.Risk(m.Terms, uint64(safe))
		insurance := m.Insurance
		w.quote(dGold, safe*(10_000-bps)/1_000)
		sales := w.sellOut("alice", "carol", "keeper", "acme/gold")
		w.quote(dGold, safe*10)
		m, p = w.perpMarket("acme/gold"), w.perpPosition("alice", "acme/gold")
		lost := before.Equity.Sub(sdkmath.MaxInt(p.Risk(m.Terms, uint64(safe)).Equity, sdkmath.ZeroInt()))
		t.Logf("%d bps, perpetuals: %d sales, alice loses %s of a value of %s (%d bps) and of %s in equity, the insurance changes by %s",
			bps, sales, lost, before.Value, lost.MulRaw(10_000).Quo(before.Value).Int64(), before.Equity, m.Insurance.Sub(insurance))

		w.lending("owner", "acme/loans", dSilver, 50_000_000)
		w.loan("dave", "acme/loans", 100_000, 5_900_000)
		_, err := w.bid("erin", "acme/loans-queue", 2, 20_000_000)
		require.NoError(t, err)
		w.next(5)
		// At 78.667 dollars the debt is 75% of the value.
		const line = 78_667
		w.quote(dSilver, line)
		_, err = w.seize("dave", "acme/loans")
		require.Error(t, err)
		worth := func() int64 {
			l := w.lendPosition("dave", "acme/loans")
			return l.Collateral.Int64()*line/1_000 + l.Credit.Int64() - l.Debt.Int64()
		}
		had := worth()
		w.quote(dSilver, line*(10_000-bps)/10_000)
		_, err = w.seize("dave", "acme/loans")
		require.NoError(t, err)
		w.quote(dSilver, line)
		t.Logf("%d bps, lending: dave loses %d of %d that were his (%d bps of the debt)", bps, had-worth(), had, (had-worth())*10_000/5_900_000)

		// The other way: the price fell, and the old one still opens a loan.
		w.quote(dSilver, top)
		w.loan("eve", "acme/loans", 100_000, 6_000_000)
		w.quote(dSilver, top*(10_000-bps)/10_000)
		_, err = w.seize("eve", "acme/loans")
		t.Logf("%d bps, lending: a loan taken at the old price can be liquidated in the next block: %v", bps, err == nil)
	}
}
