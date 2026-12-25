package types

import (
	"math/big"
	"slices"

	sdkmath "cosmossdk.io/math"
)

// Part is one claim on a total: its score, and the least and most it can get.
type Part struct {
	Score    uint32
	Min, Max sdkmath.Int
}

// Divide splits a total in proportion to the scores and keeps every part
// within its bounds. What one part cannot take goes to the others by their
// scores. A part without a score gets its least. The result adds up to the
// total unless every part with a score is at its most, or the least amounts
// alone are more than the total.
//
// Units left over by rounding go to the largest remainders, and then to the
// first part.
func Divide(total sdkmath.Int, parts []Part) []sdkmath.Int {
	out := make([]*big.Int, len(parts))
	left, scores := total.BigInt(), new(big.Int)
	var open []int
	for i, p := range parts {
		if p.Score == 0 {
			out[i] = p.Min.BigInt()
			left.Sub(left, out[i])
			continue
		}
		open = append(open, i)
		scores.Add(scores, new(big.Int).SetUint64(uint64(p.Score)))
	}
	// Each round fixes the parts on the side that is out of bounds by more, so
	// it ends after at most one round for each part.
	for len(open) > 0 {
		var low, high []int
		under, above := new(big.Int), new(big.Int)
		for _, i := range open {
			// Everything here is multiplied by the sum of the scores.
			share := new(big.Int).Mul(left, new(big.Int).SetUint64(uint64(parts[i].Score)))
			if least := new(big.Int).Mul(parts[i].Min.BigInt(), scores); share.Cmp(least) < 0 {
				low, under = append(low, i), under.Add(under, least.Sub(least, share))
			} else if most := new(big.Int).Mul(parts[i].Max.BigInt(), scores); share.Cmp(most) > 0 {
				high, above = append(high, i), above.Add(above, share.Sub(share, most))
			}
		}
		if len(low) == 0 && len(high) == 0 {
			break
		}
		fix, bound := low, func(p Part) sdkmath.Int { return p.Min }
		if above.Cmp(under) > 0 {
			fix, bound = high, func(p Part) sdkmath.Int { return p.Max }
		}
		for _, i := range fix {
			out[i] = bound(parts[i]).BigInt()
			left.Sub(left, out[i])
			scores.Sub(scores, new(big.Int).SetUint64(uint64(parts[i].Score)))
		}
		open = slices.DeleteFunc(open, func(i int) bool { return out[i] != nil })
	}
	remainders := make(map[int]*big.Int, len(open))
	rest := new(big.Int).Set(left)
	for _, i := range open {
		share := new(big.Int).Mul(left, new(big.Int).SetUint64(uint64(parts[i].Score)))
		out[i], remainders[i] = share.QuoRem(share, scores, new(big.Int))
		rest.Sub(rest, out[i])
	}
	slices.SortStableFunc(open, func(a, b int) int { return remainders[b].Cmp(remainders[a]) })
	for _, i := range open {
		if rest.Sign() <= 0 {
			break
		}
		out[i].Add(out[i], big.NewInt(1))
		rest.Sub(rest, big.NewInt(1))
	}
	result := make([]sdkmath.Int, len(out))
	for i, v := range out {
		result[i] = sdkmath.NewIntFromBigInt(v)
	}
	return result
}

// Band is a range of basis points and the score of what it is for.
type Band struct {
	Score    uint32
	Min, Max uint32
}

// DivideBps is Divide for weights in basis points.
func DivideBps(total uint32, bands []Band) []uint32 {
	parts := make([]Part, len(bands))
	for i, b := range bands {
		parts[i] = Part{Score: b.Score, Min: sdkmath.NewIntFromUint64(uint64(b.Min)), Max: sdkmath.NewIntFromUint64(uint64(b.Max))}
	}
	out := make([]uint32, len(bands))
	for i, v := range Divide(sdkmath.NewIntFromUint64(uint64(total)), parts) {
		out[i] = uint32(v.Uint64())
	}
	return out
}
