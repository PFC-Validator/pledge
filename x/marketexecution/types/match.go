package types

import "slices"

// Entry is an order as the matching rules see it.
type Entry struct {
	ID       string
	Revision uint64
	Price    uint64
	// Lots is what is left of the order and MinLots the least it takes at once.
	Lots, MinLots uint64
}

// least is the smallest fill of an entry. What is left at the end of an order
// may be smaller than its minimum.
func (e Entry) least() uint64 { return min(max(e.MinLots, 1), e.Lots) }

// Match applies the matching rules to a book. bids and asks are in priority
// order: the best price first, and at one price the older order first.
//
//  1. Buyers and sellers are paired from the top of the book while the buyer's
//     limit is at least the seller's. This trades as much as any single price
//     can, and never passes over an order with a better claim.
//  2. Everyone trades at one price: the middle, rounded down, of the prices
//     that no order in the book would object to.
//  3. At most the last order on one side is filled in part. When its part is
//     smaller than the least it takes, it is left out and the rules start again
//     without it.
//
// It returns no fills when nothing can trade. Every step follows from the
// arguments alone, so all nodes and solvers get the same result.
func Match(bids, asks []Entry) (price, lots uint64, fills []BatchFill) {
	bids, asks = LeaveOut(bids, asks)
	c := cross(bids, asks)
	if c.lots == 0 {
		return 0, 0, nil
	}
	return c.price(bids, asks), c.lots, append(c.fills(bids[:c.bids], c.bidPart), c.fills(asks[:c.asks], c.askPart)...)
}

// LeaveOut returns a book without the orders that rule 3 leaves out of it.
func LeaveOut(bids, asks []Entry) ([]Entry, []Entry) {
	bids, asks = slices.Clone(bids), slices.Clone(asks)
	for {
		c := cross(bids, asks)
		switch c.unmet(bids, asks) {
		case Side_SIDE_BUY:
			bids = slices.Delete(bids, c.bids-1, c.bids)
		case Side_SIDE_SELL:
			asks = slices.Delete(asks, c.asks-1, c.asks)
		default:
			return bids, asks
		}
	}
}

// crossing is how far the two sides of a book overlap.
type crossing struct {
	lots uint64
	// bids and asks count the orders that trade, and the parts are what the last
	// one of each trades.
	bids, asks       int
	bidPart, askPart uint64
}

// unmet is the side whose last order rule 3 leaves out, if there is one.
func (c crossing) unmet(bids, asks []Entry) Side {
	switch {
	case c.lots == 0:
		return Side_SIDE_UNSPECIFIED
	case c.bidPart < bids[c.bids-1].least():
		return Side_SIDE_BUY
	case c.askPart < asks[c.asks-1].least():
		return Side_SIDE_SELL
	}
	return Side_SIDE_UNSPECIFIED
}

func cross(bids, asks []Entry) (c crossing) {
	var i, j int
	var bidUsed, askUsed uint64
	for i < len(bids) && j < len(asks) && bids[i].Price >= asks[j].Price {
		n := min(bids[i].Lots-bidUsed, asks[j].Lots-askUsed)
		bidUsed, askUsed, c.lots = bidUsed+n, askUsed+n, c.lots+n
		c.bids, c.asks, c.bidPart, c.askPart = i+1, j+1, bidUsed, askUsed
		if bidUsed == bids[i].Lots {
			i, bidUsed = i+1, 0
		}
		if askUsed == asks[j].Lots {
			j, askUsed = j+1, 0
		}
	}
	return c
}

// price is between what the last pair agreed to and what the first orders left
// over want. An order that is left over in part counts there too.
func (c crossing) price(bids, asks []Entry) uint64 {
	return middle(asks[c.asks-1].Price, bids[c.bids-1].Price, rest(bids, c.bids, c.bidPart), rest(asks, c.asks, c.askPart))
}

// rest is what a side has left after its first n orders traded, the last of
// them the given part.
func rest(side []Entry, n int, part uint64) []Entry {
	if n > 0 && part < side[n-1].Lots {
		n--
	}
	return side[n:]
}

func middle(low, high uint64, bids, asks []Entry) uint64 {
	if len(bids) > 0 {
		low = max(low, bids[0].Price)
	}
	if len(asks) > 0 {
		high = min(high, asks[0].Price)
	}
	return low + (high-low)/2
}

func (c crossing) fills(side []Entry, part uint64) []BatchFill {
	fills := make([]BatchFill, len(side))
	for i, e := range side {
		fills[i] = BatchFill{OrderId: e.ID, Revision: e.Revision, Lots: e.Lots}
	}
	fills[len(fills)-1].Lots = part
	return fills
}
