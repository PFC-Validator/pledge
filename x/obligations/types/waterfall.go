package types

import sdkmath "cosmossdk.io/math"

// Due divides the collected amount over valid tiers. The amounts always add
// up to collected, and no tier's amount ever falls as collected grows, so a
// tier that was paid what it was due can never turn out overpaid later.
//
// Rounding each share down on its own would break that: two shares can both
// gain their next unit at once and take one back from the last tier. So each
// share is taken from what earlier shares left, in proportion to the basis
// points still to share out. One more unit collected then goes to exactly one
// place. The first share is exactly collected*bps/10000 rounded down, and all
// are exact when collected divides evenly.
//
// Tiers are then paid in order. A share or a fixed amount that is more than
// what is left gets what is left.
func Due(tiers []Tier, collected sdkmath.Int) []sdkmath.Int {
	due := make([]sdkmath.Int, len(tiers))
	unshared, bps := collected, int64(BasisPoints)
	left := collected
	for i, t := range tiers {
		want := left
		if t.Bps > 0 {
			want = unshared.MulRaw(int64(t.Bps)).QuoRaw(bps)
			unshared, bps = unshared.Sub(want), bps-int64(t.Bps)
		} else if i < len(tiers)-1 {
			want = t.Fixed
		}
		due[i] = sdkmath.MinInt(want, left)
		left = left.Sub(due[i])
	}
	return due
}
