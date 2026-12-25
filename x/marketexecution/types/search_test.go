package types

import (
	"math/rand"
	"slices"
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

// TestOnlyDecisiveOrdersCount takes all other orders away, which changes nothing.
func TestOnlyDecisiveOrdersCount(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	left, fewer := 0, 0
	for range 20_000 {
		bids, asks := randomSide(r, "b", r.Intn(8), true), randomSide(r, "a", r.Intn(8), false)
		var s PriceSearch
		if r.Intn(2) == 0 {
			// An earlier step ended with a pair that accepts what follows.
			s.Bid, s.Ask = MaxPrice, 1
		}
		for {
			orders, out := s.Decisive(bids, asks)
			only := func(side []Entry) (kept []Entry) {
				for _, e := range side {
					if e.ID == out || slices.Contains(orders, e) {
						kept = append(kept, e)
					}
				}
				return kept
			}
			b, a := only(bids), only(asks)
			if out == "" {
				all, some := s, s
				require.Equal(t, all.Step(bids, asks), some.Step(b, a))
				require.Equal(t, all, some)
				if len(b)+len(a) < len(bids)+len(asks) {
					fewer++
				}
				break
			}
			left++
			require.NotContains(t, orders, out)
			_, again := s.Decisive(b, a)
			require.Equal(t, out, again)
			wantBids, wantAsks := LeaveOut(bids, asks)
			drop := func(e Entry) bool { return e.ID == out }
			bids, asks = slices.DeleteFunc(slices.Clone(bids), drop), slices.DeleteFunc(slices.Clone(asks), drop)
			gotBids, gotAsks := LeaveOut(bids, asks)
			require.Equal(t, wantBids, gotBids)
			require.Equal(t, wantAsks, gotAsks)
		}
	}
	require.Greater(t, left, 1_000)
	require.Greater(t, fewer, 1_000)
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
