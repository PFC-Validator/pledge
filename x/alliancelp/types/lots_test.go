package types

import (
	"fmt"
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
)

func scaled(v int64) sdkmath.Int { return sdkmath.NewInt(v).Mul(sdkmath.NewIntFromBigInt(Scale)) }

// at is a pool with a whole invariant.
func at(shares, invariant int64, feeIndex sdkmath.Int) Pool {
	return Pool{
		Reserves: [2]sdk.Coin{sdk.NewInt64Coin("uaa", invariant), sdk.NewInt64Coin("ubb", invariant)},
		Shares:   sdkmath.NewInt(shares), FeeIndex: feeIndex,
	}
}

func newLot(p Pool, shares int64) Lot {
	return Lot{Shares: sdkmath.NewInt(shares), Protected: p.Protect(sdkmath.NewInt(shares)), Fees: sdkmath.ZeroInt(), FeeIndex: p.FeeIndex}
}

func protectedUnits(l Lot) int64 {
	return l.Protected.Quo(sdkmath.NewIntFromBigInt(Scale)).Int64()
}

// The worked examples of treasury-liquidity.md.
func TestProtectedPrincipal(t *testing.T) {
	start := at(1_000, 10_000, sdkmath.ZeroInt()) // index 10
	hundredth := sdkmath.NewIntFromBigInt(Scale).QuoRaw(100)

	// Index 10.20 with 20 proven: 1.96 shares are fees, and one whole one.
	l := newLot(start, 100)
	p := at(1_000, 10_200, hundredth.MulRaw(20))
	l.Checkpoint(p.FeeIndex)
	require.Equal(t, int64(1), l.Collectable(p).Int64())

	// With shares of a hundredth, 196 of them.
	fine := at(100_000, 10_000, sdkmath.ZeroInt())
	l = newLot(fine, 10_000)
	p = at(100_000, 10_200, hundredth.MulRaw(20).QuoRaw(100))
	l.Checkpoint(p.FeeIndex)
	require.Equal(t, int64(196), l.Collectable(p).Int64())

	// Index 12.5 with 250 proven: burn 20 and keep 80 that cover 1,000.
	l = newLot(fine, 10_000)
	p = at(100_000, 12_500, hundredth.MulRaw(250).QuoRaw(100))
	l.Checkpoint(p.FeeIndex)
	n := l.Collectable(p)
	require.Equal(t, int64(2_000), n.Int64())
	l.Collect(p, n)
	require.Equal(t, int64(8_000), l.Shares.Int64())
	require.True(t, l.Collectable(p).IsZero(), "fees are taken once")

	// Exit half of the old lot, and a new one of 20 at 12.5 keeps its own.
	top := newLot(p, 2_000)
	l.Exit(sdkmath.NewInt(4_000))
	require.Equal(t, int64(500), protectedUnits(l))
	require.Equal(t, int64(250), protectedUnits(top))
	require.True(t, top.Collectable(p).IsZero(), "a top-up brings no fees")
}

func TestOnlyProvenFeesAreCollected(t *testing.T) {
	fine := at(100_000, 10_000, sdkmath.ZeroInt())
	hundredth := sdkmath.NewIntFromBigInt(Scale).QuoRaw(100)

	// A donation raises the value and proves nothing.
	l := newLot(fine, 10_000)
	donated := at(100_000, 12_500, sdkmath.ZeroInt())
	l.Checkpoint(donated.FeeIndex)
	require.True(t, l.Collectable(donated).IsZero())

	// Proven fees do not pay out while a loss has eaten the capital.
	lossy := at(100_000, 9_000, hundredth.MulRaw(20).QuoRaw(100))
	l.Checkpoint(lossy.FeeIndex)
	require.True(t, l.Collectable(lossy).IsZero())
	// They do once the value is back above it, and not more than is above.
	back := at(100_000, 10_100, lossy.FeeIndex)
	l.Checkpoint(back.FeeIndex)
	require.InDelta(t, 99, l.Collectable(back).Int64(), 1)

	// An index that falls is a debt that later fees repay first.
	l = newLot(fine, 10_000)
	l.Checkpoint(hundredth.Neg())
	l.Checkpoint(sdkmath.ZeroInt())
	require.True(t, l.Fees.IsZero())
}

func TestCollectNeverTouchesCapital(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for range 20_000 {
		total := 1 + r.Int63n(1_000_000)
		start := at(total, 1+r.Int63n(1_000_000), sdkmath.ZeroInt())
		l := newLot(start, 1+r.Int63n(total))
		p := at(total, 1+r.Int63n(2_000_000), scaled(r.Int63n(100)).QuoRaw(1+r.Int63n(1_000)))
		l.Checkpoint(p.FeeIndex)
		fees := l.Fees
		n := l.Collectable(p)
		require.False(t, n.IsNegative())
		if n.IsZero() {
			continue
		}
		require.True(t, n.LT(l.Shares))
		l.Collect(p, n)
		require.False(t, l.Fees.IsNegative())
		require.True(t, l.Fees.LTE(fees))
		low, _ := p.invariant()
		worth := mulDiv(l.Shares.BigInt(), low, p.Shares.BigInt())
		require.True(t, worth.Cmp(l.Protected.BigInt()) >= 0, "the shares left do not cover the capital")
		require.True(t, l.Collectable(p).LTE(sdkmath.OneInt()))
	}
}

func TestSplitUsesLargestRemainder(t *testing.T) {
	for _, c := range []struct {
		amount int64
		terms  Terms
		want   string
	}{
		{100, Terms{TreasuryBps: 6_000, RetainedBps: 2_500, IncentiveBps: 1_500}, "60 25 15"},
		{1, Terms{TreasuryBps: 5_000, RetainedBps: 5_000}, "1 0 0"},
		{1, Terms{RetainedBps: 5_000, IncentiveBps: 5_000}, "0 1 0"},
		{3, Terms{TreasuryBps: 3_333, RetainedBps: 3_333, IncentiveBps: 3_334}, "1 1 1"},
		{10, Terms{TreasuryBps: 2_500, RetainedBps: 2_500, IncentiveBps: 5_000}, "3 2 5"},
		{7, Terms{TreasuryBps: 10_000}, "7 0 0"},
	} {
		a, b, d := c.terms.Split(sdkmath.NewInt(c.amount))
		require.Equal(t, c.want, fmt.Sprintf("%s %s %s", a, b, d))
	}
	r := rand.New(rand.NewSource(2))
	for range 5_000 {
		x := r.Int31n(BasisPoints + 1)
		y := r.Int31n(BasisPoints + 1 - x)
		terms := Terms{TreasuryBps: uint32(x), RetainedBps: uint32(y), IncentiveBps: uint32(BasisPoints - x - y)}
		amount := sdkmath.NewInt(r.Int63n(1 << 40))
		a, b, d := terms.Split(amount)
		require.True(t, a.Add(b).Add(d).Equal(amount))
		require.False(t, terms.IncentiveBps == 0 && d.IsPositive())
	}
}

func TestTermsAndScopes(t *testing.T) {
	require.NoError(t, Terms{TreasuryBps: 10_000}.Validate())
	for _, bad := range []Terms{
		{TreasuryBps: 9_999}, {TreasuryBps: 1<<32 - 1, RetainedBps: 10_001}, {IncentiveBps: 10_000},
		{TreasuryBps: 10_000, IncentiveProgram: "acme/x"}, {TreasuryBps: 10_000, ReturnTo: "nobody"},
	} {
		require.Error(t, bad.Validate(), bad)
	}
	require.Equal(t, "acme/main.terra.pool", PositionScope("acme/main", "terra/pool"))
}
