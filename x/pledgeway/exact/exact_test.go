package exact

import (
	"math/big"
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"
)

func TestLimits(t *testing.T) {
	over := MaxAmount().AddRaw(1)
	for _, c := range []struct {
		amount                sdkmath.Int
		positive, notNegative bool
	}{
		{sdkmath.Int{}, false, false}, {sdkmath.NewInt(-1), false, false}, {sdkmath.ZeroInt(), false, true},
		{sdkmath.OneInt(), true, true}, {MaxAmount(), true, true}, {over, false, false},
	} {
		require.Equal(t, c.positive, Positive(c.amount))
		require.Equal(t, c.notNegative, NotNegative(c.amount))
	}
	require.Equal(t, sdkmath.NewInt(1_000), Pow10(3))
	require.Equal(t, sdkmath.OneInt(), Pow10(0))
}

// Both roundings are next to the true quotient, on the side they are named
// for, also when the product is larger than an sdkmath.Int.
func TestRounding(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	number := func() sdkmath.Int {
		return sdkmath.NewIntFromBigInt(new(big.Int).Rand(r, new(big.Int).Lsh(big.NewInt(1), uint(1+r.Intn(128))))).AddRaw(1)
	}
	one := big.NewInt(1)
	for range 5_000 {
		a, b := number(), number()
		c := sdkmath.MaxInt(number(), sdkmath.MinInt(a, b))
		product := new(big.Int).Mul(a.BigInt(), b.BigInt())
		down, up := MulDiv(a, b, c), MulDivUp(a, b, c)
		require.LessOrEqual(t, new(big.Int).Mul(down.BigInt(), c.BigInt()).Cmp(product), 0)
		require.Positive(t, new(big.Int).Mul(new(big.Int).Add(down.BigInt(), one), c.BigInt()).Cmp(product))
		require.GreaterOrEqual(t, new(big.Int).Mul(up.BigInt(), c.BigInt()).Cmp(product), 0)
		require.Negative(t, new(big.Int).Mul(new(big.Int).Sub(up.BigInt(), one), c.BigInt()).Cmp(product))
		require.Equal(t, sdkmath.MinInt(down, MaxAmount()), Capped(a, b, c))
		require.Equal(t, sdkmath.MinInt(up, MaxAmount()), CappedUp(a, b, c))
	}
	require.Equal(t, MaxAmount(), Capped(MaxAmount(), MaxAmount(), sdkmath.OneInt()))
	require.Equal(t, MaxAmount(), CappedUp(MaxAmount(), MaxAmount(), sdkmath.OneInt()))
}
