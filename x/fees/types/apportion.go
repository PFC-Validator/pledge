package types

import (
	"math/big"
	"slices"

	sdkmath "cosmossdk.io/math"
)

// Apportion divides an amount in proportion to weights. The parts add up to
// the amount exactly. Every part is rounded down, and the atoms that are left
// go one each to the largest remainders, the earlier one on a tie. A weight
// of zero gets nothing. The weights must not all be zero.
func Apportion(amount sdkmath.Int, weights []uint64) []sdkmath.Int {
	divisor := new(big.Int)
	for _, w := range weights {
		divisor.Add(divisor, new(big.Int).SetUint64(w))
	}
	parts, rest := make([]*big.Int, len(weights)), make([]*big.Int, len(weights))
	left, order := amount.BigInt(), make([]int, len(weights))
	for i, w := range weights {
		product := new(big.Int).Mul(amount.BigInt(), new(big.Int).SetUint64(w))
		parts[i], rest[i] = new(big.Int).QuoRem(product, divisor, new(big.Int))
		left.Sub(left, parts[i])
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return rest[b].Cmp(rest[a]) })
	// Fewer atoms are left than there are parts with a remainder.
	for _, i := range order[:left.Int64()] {
		parts[i].Add(parts[i], big.NewInt(1))
	}
	out := make([]sdkmath.Int, len(parts))
	for i, p := range parts {
		out[i] = sdkmath.NewIntFromBigInt(p)
	}
	return out
}
