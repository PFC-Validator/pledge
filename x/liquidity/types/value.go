package types

import (
	"math/big"

	sdkmath "cosmossdk.io/math"
)

// MaxValue is the largest value that an account can have. It leaves room for
// the arithmetic with shares and basis points.
var MaxValue = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 200))

// Mark turns amounts of one asset into values, as a fraction.
type Mark struct{ num, den *big.Int }

func power(n uint32) *big.Int { return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil) }

// NewMark is a price of value/10^decimals units for one whole asset.
func NewMark(asset Asset, value sdkmath.Int, decimals, unitExponent uint32) Mark {
	return Mark{
		num: new(big.Int).Mul(value.BigInt(), power(unitExponent)),
		den: power(decimals + asset.Exponent),
	}
}

func quo(a *big.Int, b *big.Int) sdkmath.Int { return sdkmath.NewIntFromBigInt(a.Quo(a, b)) }

// Value is what an amount is worth, rounded down.
func (m Mark) Value(amount sdkmath.Int) sdkmath.Int {
	return quo(new(big.Int).Mul(amount.BigInt(), m.num), m.den)
}

// Amount is how much a value buys, rounded down.
func (m Mark) Amount(value sdkmath.Int) sdkmath.Int {
	return quo(new(big.Int).Mul(value.BigInt(), m.den), m.num)
}

// Part is value*a/b, rounded down.
func Part(value, a, b sdkmath.Int) sdkmath.Int {
	return quo(new(big.Int).Mul(value.BigInt(), a.BigInt()), b.BigInt())
}

// Bps is a/b in basis points, rounded up.
func Bps(a, b sdkmath.Int) sdkmath.Int {
	v := new(big.Int).Mul(a.BigInt(), big.NewInt(BasisPoints))
	return quo(v.Add(v, new(big.Int).Sub(b.BigInt(), big.NewInt(1))), b.BigInt())
}

// FairValue is what a constant-product pool is worth at the oracle's prices,
// whatever ratio somebody traded it to: twice the geometric mean of the two
// sides. The plain sum would grow with every manipulation.
func FairValue(a, b sdkmath.Int) sdkmath.Int {
	v := new(big.Int).Mul(a.BigInt(), b.BigInt())
	return sdkmath.NewIntFromBigInt(v.Lsh(v, 2).Sqrt(v))
}

// Divergence is how far the values of a constant-product pool's two sides are
// apart, which is how far its price is from the oracle's, in basis points of
// the smaller side.
func Divergence(a, b sdkmath.Int) sdkmath.Int {
	low, high := sdkmath.MinInt(a, b), sdkmath.MaxInt(a, b)
	if !low.IsPositive() {
		return sdkmath.NewIntFromUint64(1 << 62)
	}
	return Bps(high.Sub(low), low)
}
