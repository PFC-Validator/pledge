package types

import (
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSearchFindsThePriceOfOneMatch cuts random books into steps of a few
// orders. Without minimums, the price and the lots are those of one match.
func TestSearchFindsThePriceOfOneMatch(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	long := 0
	for range 20_000 {
		bids, asks := randomSide(r, "b", r.Intn(12), true), randomSide(r, "a", r.Intn(12), false)
		for _, side := range [][]Entry{bids, asks} {
			for i := range side {
				side[i].MinLots = 0
			}
		}
		price, lots, _ := Match(bids, asks)
		most := 1 + r.Intn(4)
		s, traded, steps := PriceSearch{}, uint64(0), 0
		for {
			b, a := bids[:min(most, len(bids))], asks[:min(most, len(asks))]
			step := s.Step(b, a)
			traded += step.Lots
			require.NoError(t, s.Validate())
			if steps++; (len(b) == len(bids) || !UsedUp(b, step.Lots)) && (len(a) == len(asks) || !UsedUp(a, step.Lots)) {
				require.Equal(t, []uint64{price, lots}, []uint64{step.Price, traded})
				break
			}
			bids, asks = after(bids, step.Lots), after(asks, step.Lots)
		}
		if steps > 2 {
			long++
		}
	}
	require.Greater(t, long, 1_000)
}

// after is what a side has left when so many of its lots are gone.
func after(side []Entry, lots uint64) []Entry {
	rest := append([]Entry(nil), side...)
	for len(rest) > 0 && rest[0].Lots <= lots {
		lots -= rest[0].Lots
		rest = rest[1:]
	}
	if lots > 0 {
		rest[0].Lots -= lots
	}
	return rest
}
