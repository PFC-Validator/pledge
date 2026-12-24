// Package exact is integer arithmetic whose rounding is always chosen by name.
package exact

import (
	"math/big"

	sdkmath "cosmossdk.io/math"
)

// maxAmount bounds every amount, so that no product of two overflows.
var maxAmount = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 128))

// MaxAmount is the largest amount a message may state.
func MaxAmount() sdkmath.Int { return maxAmount }

// Positive reports whether an amount from a message is positive and in range.
func Positive(a sdkmath.Int) bool { return !a.IsNil() && a.IsPositive() && a.LTE(maxAmount) }

// NotNegative reports whether an amount is zero or more and in range.
func NotNegative(a sdkmath.Int) bool { return !a.IsNil() && !a.IsNegative() && a.LTE(maxAmount) }

// Pow10 is 10^n.
func Pow10(n uint32) sdkmath.Int {
	return sdkmath.NewIntFromBigInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil))
}

// MulDiv returns a × b / c rounded down. The product may be of any size, but
// a result over 2^255 panics, which the callers' bounds rule out.
func MulDiv(a, b, c sdkmath.Int) sdkmath.Int {
	r := new(big.Int).Mul(a.BigInt(), b.BigInt())
	return sdkmath.NewIntFromBigInt(r.Quo(r, c.BigInt()))
}

// MulDivUp returns a × b / c rounded up.
func MulDivUp(a, b, c sdkmath.Int) sdkmath.Int {
	d := c.BigInt()
	r := new(big.Int).Mul(a.BigInt(), b.BigInt())
	r.Add(r, new(big.Int).Sub(d, big.NewInt(1)))
	return sdkmath.NewIntFromBigInt(r.Quo(r, d))
}

// Capped is MulDiv, or MaxAmount when the result is larger.
func Capped(a, b, c sdkmath.Int) sdkmath.Int {
	r := new(big.Int).Mul(a.BigInt(), b.BigInt())
	r.Quo(r, c.BigInt())
	if r.Cmp(maxAmount.BigInt()) > 0 {
		return maxAmount
	}
	return sdkmath.NewIntFromBigInt(r)
}

// CappedUp is MulDivUp, or MaxAmount when the result is larger.
func CappedUp(a, b, c sdkmath.Int) sdkmath.Int {
	d := c.BigInt()
	r := new(big.Int).Mul(a.BigInt(), b.BigInt())
	r.Add(r, new(big.Int).Sub(d, big.NewInt(1)))
	r.Quo(r, d)
	if r.Cmp(maxAmount.BigInt()) > 0 {
		return maxAmount
	}
	return sdkmath.NewIntFromBigInt(r)
}
