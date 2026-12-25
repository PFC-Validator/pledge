package types

import (
	"math/big"
	"math/rand"
	"os"
	"strconv"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"
)

// washed is one trade of a window.
type washed struct {
	lots, price uint64
	// stranger means that the other side is not the attacker's.
	stranger bool
	// opens is whether the trade adds open lots.
	opens bool
}

// window plays trades at an index and returns the payment for a lot, exactly,
// and the mark's distance from the index for a lot.
func window(m Market, index uint64, bps uint32, trades []washed) (payment, above *big.Rat, open int64) {
	for _, w := range trades {
		if w.opens {
			m.LongLots += w.lots
			m.WindowLots = max(m.WindowLots, m.LongLots)
		}
		fee := m.Terms.Value(w.lots, w.price).MulRaw(int64(bps)).QuoRaw(BasisPoints)
		m.AddTrade(w.lots, w.price, index, fee, bps, 1)
	}
	paid, _ := m.EndWindow(index)
	exact := new(big.Rat).SetFrac(paid.Mul(carryScale).Add(m.FundingCarry).BigInt(), carryScale.BigInt())
	return exact, new(big.Rat).SetInt(m.above(index).BigInt()), int64(m.LongLots)
}

// TestMovingAWindowCostsMoreThanItMoves lets an attacker add trades to a window
// with any other trades, sizes, prices and rules. All that funding moves from
// one side to the other because of them, and all that the mark moves, is less
// than a part of the fees. The attacker is taken to hold one whole side.
func TestMovingAWindowCostsMoreThanItMoves(t *testing.T) {
	r, count := rand.New(rand.NewSource(1)), 200_000
	if v, err := strconv.Atoi(os.Getenv("PLEDGE_LONG_RUNS")); err == nil && v > 0 {
		count = 10_000 * v
	}
	zero := sdkmath.ZeroInt()
	size := func(most int64) uint64 { return uint64(1 + r.Int63n(1+r.Int63n(1+r.Int63n(most)))) }
	cheapest, moved := new(big.Rat), 0
	for range count {
		c := Config{MaxBasisBps: uint32(r.Intn(2_500)), MaxFundingBps: uint32(r.Intn(2_500)), FundingShareBps: uint32(r.Intn(BasisPoints + 1)),
			MinVolumeBps: uint32(1 + r.Intn(MaxVolumeBps)), MinPremiumLots: size(1_000) - 1, FundingPeriodSeconds: 3_600}
		m := Market{Terms: Terms{Tick: sdkmath.NewInt(1 + r.Int63n(1_000))}, Config: c, FundingIndex: zero, FundingCarry: zero, WindowPremium: zero, WindowDistance: zero, WindowValue: zero, Basis: zero}
		m.LongLots = size(1_000_000)
		m.WindowLots = m.LongLots + (size(1_000_000)-1)*uint64(r.Intn(2))
		index, bps := size(100_000)+100, uint32(1+r.Intn(100))
		trade := func() washed {
			price := max(1, int64(index)+int64(index)*int64(r.Intn(2_001)-1_000)/BasisPoints)
			return washed{lots: size(1_000_000), price: uint64(price), opens: r.Intn(3) == 0}
		}
		var others, all []washed
		for range r.Intn(6) {
			others = append(others, trade())
		}
		all = append(all, others...)
		cost := new(big.Rat)
		add := func(a sdkmath.Int) { cost.Add(cost, new(big.Rat).SetInt(a.BigInt())) }
		for range 1 + r.Intn(5) {
			w := trade()
			fee := m.Terms.Value(w.lots, w.price).MulRaw(int64(bps)).QuoRaw(BasisPoints)
			if w.stranger = r.Intn(3) == 0; w.stranger {
				// A stranger pays its own fee, and trades only to its advantage.
				add(fee.Add(m.Terms.Value(w.lots, 1).MulRaw(max(int64(w.price)-int64(index), int64(index)-int64(w.price)))))
			} else {
				add(fee.MulRaw(2))
			}
			at := r.Intn(len(all) + 1)
			all = append(all[:at:at], append([]washed{w}, all[at:]...)...)
		}
		pay, mark, open := window(m, index, bps, others)
		payNow, markNow, openNow := window(m, index, bps, all)
		// The carry is less than one unit for a lot, and so is the mark's
		// rounding, once for each of two divisions.
		rounding := big.NewRat(2*openNow, 1)
		for _, d := range []*big.Rat{
			new(big.Rat).Mul(new(big.Rat).Sub(payNow, pay), big.NewRat(open, 1)),
			new(big.Rat).Mul(new(big.Rat).Sub(markNow, mark), big.NewRat(open, 1)),
		} {
			d.Sub(d.Abs(d), rounding)
			if d.Sign() <= 0 {
				continue
			}
			// Twice, because a position that is pushed below its margin can lose
			// as much again in a liquidation.
			require.True(t, new(big.Rat).Add(d, d).Cmp(cost) <= 0, "%s moved for %s", d.FloatString(2), cost.FloatString(2))
			if ratio := new(big.Rat).Quo(d, cost); ratio.Cmp(cheapest) > 0 {
				cheapest = ratio
			}
			moved++
		}
	}
	require.Positive(t, moved)
	t.Logf("%d of %d windows moved. The cheapest cost %s for each unit moved", moved, 2*count, new(big.Rat).Inv(cheapest).FloatString(3))
}
