package types_test

import (
	"math/big"
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/liquidity/types"
)

func n(v int64) sdkmath.Int { return sdkmath.NewInt(v) }

func TestMarkCountsDecimals(t *testing.T) {
	// 1.5 of an asset with 6 decimals at 2.50, counted in cents.
	m := types.NewMark(types.Asset{Exponent: 6}, n(2_500_000), 6, 2)
	require.Equal(t, n(375), m.Value(n(1_500_000)))
	require.Equal(t, n(1_500_000), m.Amount(n(375)))
	require.Equal(t, n(0), m.Value(n(3_999)))
	require.Equal(t, n(1), m.Value(n(4_000)))
}

func TestFairValueIgnoresTheRatio(t *testing.T) {
	require.Equal(t, n(2_000), types.FairValue(n(1_000), n(1_000)))
	// A trade that quadruples one side makes the sum 2,500 and no more value.
	require.Equal(t, n(2_000), types.FairValue(n(2_000), n(500)))
	require.Equal(t, n(30_000), types.Divergence(n(2_000), n(500)))
	require.Equal(t, n(200), types.Divergence(n(100), n(102)))
	require.Equal(t, n(1), types.Divergence(n(1_000_000), n(1_000_001)))
	require.True(t, types.Divergence(n(0), n(5)).GT(n(1<<60)))
}

// The arithmetic rounds down, or up for a limit, against exact fractions and
// at every size that the book accepts.
func TestRoundingAgainstExactFractions(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	random := func() sdkmath.Int {
		v := new(big.Int).Rand(r, new(big.Int).Lsh(big.NewInt(1), uint(1+r.Intn(128))))
		return sdkmath.NewIntFromBigInt(v.Add(v, big.NewInt(1)))
	}
	one := big.NewRat(1, 1)
	for range 20_000 {
		a, b, c := random(), random(), random()
		exact := new(big.Rat).SetFrac(new(big.Int).Mul(a.BigInt(), b.BigInt()), c.BigInt())
		if exact.Num().BitLen()-exact.Denom().BitLen() < 250 {
			gap := new(big.Rat).Sub(exact, new(big.Rat).SetInt(types.Part(a, b, c).BigInt()))
			require.True(t, gap.Sign() >= 0 && gap.Cmp(one) < 0)
		}
		bps := new(big.Rat).SetFrac(new(big.Int).Mul(a.BigInt(), big.NewInt(types.BasisPoints)), c.BigInt())
		gap := new(big.Rat).Sub(new(big.Rat).SetInt(types.Bps(a, c).BigInt()), bps)
		require.True(t, gap.Sign() >= 0 && gap.Cmp(one) < 0)
	}
}
