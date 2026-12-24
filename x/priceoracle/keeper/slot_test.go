package keeper

import (
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/priceoracle/types"
)

// No way for the unseen validators to report gives a median outside the range,
// and both of its ends can happen.
func TestMedianRange(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	value := func(r report) sdkmath.Int { return r.Value }
	says := func(value, power int64) report {
		return report{Report: types.Report{Value: sdkmath.NewInt(value)}, power: power}
	}
	unbounded := 0
	for range 5000 {
		var seen []report
		power, unseen := int64(0), int64(r.Intn(12))
		for range 1 + r.Intn(6) {
			p := says(int64(100+r.Intn(20)), int64(1+r.Intn(5)))
			seen, power = append(seen, p), power+p.power
		}
		with := func(hidden ...report) sdkmath.Int {
			all, total := append([]report{}, seen...), power
			for _, h := range hidden {
				all, total = append(all, h), total+h.power
			}
			return weightedMedian(all, total, value, compareInt)
		}
		low, high, bounded := medianRange(seen, power, unseen)
		if !bounded {
			unbounded++
			require.Equal(t, int64(1), with(says(1, unseen)).Int64())
			continue
		}
		require.Equal(t, low, with(says(1, unseen)))
		require.Equal(t, high, with(says(1000, unseen)))
		for range 5 {
			first := r.Int63n(unseen + 1)
			got := with(says(int64(90+r.Intn(40)), first), says(int64(90+r.Intn(40)), r.Int63n(unseen-first+1)))
			require.True(t, got.GTE(low) && got.LTE(high), "%s is not from %s to %s", got, low, high)
		}
	}
	require.Positive(t, unbounded)
}
