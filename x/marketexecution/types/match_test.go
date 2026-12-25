package types

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func randomSide(r *rand.Rand, name string, n int, buys bool) []Entry {
	side := make([]Entry, n)
	for i := range side {
		lots := uint64(1 + r.Intn(9))
		side[i] = Entry{ID: fmt.Sprintf("%s%d", name, i), Price: uint64(1 + r.Intn(12)), Lots: lots, MinLots: uint64(r.Intn(int(lots) + 1))}
		if r.Intn(2) == 0 {
			side[i].MinLots = 0
		}
	}
	slices.SortStableFunc(side, func(a, b Entry) int {
		if buys {
			a, b = b, a
		}
		return int(a.Price) - int(b.Price)
	})
	return side
}

// volume is the most that any one price can trade, found by trying them all.
func volume(bids, asks []Entry) (most uint64) {
	for price := uint64(1); price <= 12; price++ {
		var bought, sold uint64
		for _, e := range bids {
			if e.Price >= price {
				bought += e.Lots
			}
		}
		for _, e := range asks {
			if e.Price <= price {
				sold += e.Lots
			}
		}
		most = max(most, min(bought, sold))
	}
	return most
}

// TestMatchAgainstBruteForce checks random books against the published rules
// and not against how they are carried out.
func TestMatchAgainstBruteForce(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	traded := 0
	for round := range 200_000 {
		bids, asks := randomSide(r, "b", r.Intn(7), true), randomSide(r, "a", r.Intn(7), false)
		price, lots, fills := Match(bids, asks)
		price2, lots2, fills2 := Match(bids, asks)
		if price != price2 || lots != lots2 || !slices.Equal(fills, fills2) {
			t.Fatalf("round %d: two results", round)
		}
		got := map[string]uint64{}
		for _, f := range fills {
			if f.Lots == 0 || got[f.OrderId] != 0 {
				t.Fatalf("round %d: %+v", round, fills)
			}
			got[f.OrderId] = f.Lots
		}
		var left [2][]Entry
		var sums [2]uint64
		partial := 0
		for s, side := range [][]Entry{bids, asks} {
			for _, e := range side {
				n := got[e.ID]
				sums[s] += n
				switch {
				case n > e.Lots, n > 0 && n < e.least():
					t.Fatalf("round %d: %s got %d", round, e.ID, n)
				case n > 0 && s == 0 && price > e.Price, n > 0 && s == 1 && price < e.Price:
					t.Fatalf("round %d: %s traded at %d", round, e.ID, price)
				case n > 0 && n < e.Lots:
					partial++
				}
				// Orders without a minimum are never left out for one, so they
				// show the priority.
				if n > 0 || e.least() == 1 {
					left[s] = append(left[s], e)
				}
			}
			seen := false
			for _, e := range left[s] {
				if seen && got[e.ID] > 0 {
					t.Fatalf("round %d: %s was served before an order with a better claim", round, e.ID)
				}
				seen = seen || got[e.ID] < e.Lots
			}
		}
		if sums[0] != lots || sums[1] != lots || partial > 1 {
			t.Fatalf("round %d: %v lots bought and sold, %d in part", round, sums, partial)
		}
		// Without the orders that were left out, no price trades more, and
		// nobody left over could have traded at this one.
		if want := volume(left[0], left[1]); want != lots {
			t.Fatalf("round %d: %d lots and not %d in %v %v", round, lots, want, left[0], left[1])
		}
		if lots == 0 {
			continue
		}
		traded++
		for s := range left {
			for _, e := range left[s] {
				if got[e.ID] < e.Lots && (s == 0 && e.Price > price || s == 1 && e.Price < price) {
					t.Fatalf("round %d: %s is left over although %d is better than its limit", round, e.ID, price)
				}
			}
		}
	}
	require.Greater(t, traded, 50_000)
}

func TestMatchExamples(t *testing.T) {
	entry := func(id string, price, lots, least uint64) Entry {
		return Entry{ID: id, Price: price, Lots: lots, MinLots: least}
	}
	for name, c := range map[string]struct {
		bids, asks  []Entry
		price, lots uint64
	}{
		"empty":             {},
		"no overlap":        {bids: []Entry{entry("a", 9, 1, 0)}, asks: []Entry{entry("b", 10, 1, 0)}},
		"middle":            {bids: []Entry{entry("a", 20, 1, 0)}, asks: []Entry{entry("b", 11, 1, 0)}, price: 15, lots: 1},
		"next seller":       {bids: []Entry{entry("a", 20, 1, 0)}, asks: []Entry{entry("b", 10, 1, 0), entry("c", 12, 1, 0)}, price: 11, lots: 1},
		"next buyer":        {bids: []Entry{entry("a", 20, 1, 0), entry("c", 16, 1, 0)}, asks: []Entry{entry("b", 10, 1, 0)}, price: 18, lots: 1},
		"buyer left over":   {bids: []Entry{entry("a", 20, 5, 0)}, asks: []Entry{entry("b", 10, 1, 0)}, price: 20, lots: 1},
		"all or nothing":    {bids: []Entry{entry("a", 20, 5, 5)}, asks: []Entry{entry("b", 10, 4, 0)}},
		"skips the minimum": {bids: []Entry{entry("a", 20, 5, 5), entry("c", 12, 4, 0)}, asks: []Entry{entry("b", 10, 4, 0)}, price: 11, lots: 4},
		"end of an order":   {bids: []Entry{entry("a", 20, 2, 5)}, asks: []Entry{entry("b", 10, 4, 0)}, price: 10, lots: 2},
	} {
		price, lots, _ := Match(c.bids, c.asks)
		require.Equal(t, c.price, price, name)
		require.Equal(t, c.lots, lots, name)
	}
}
