package types

import "slices"

// UsedUp reports whether a match of so many lots took all of a side. The bounds
// of an order keep the sum from overflowing.
func UsedUp(side []Entry, lots uint64) bool {
	for _, e := range side {
		if e.Lots > lots {
			return false
		}
		lots -= e.Lots
	}
	return lots == 0
}

// SearchStep is what one step of a search found.
type SearchStep struct {
	Lots uint64
	// Price is the result if no orders follow. Zero means that nothing trades.
	Price uint64
	// Bid and Ask are the last orders that traded.
	Bid, Ask Reached
}

// Reached is an order and how many of its lots a search left.
type Reached struct {
	ID   string
	Left uint64
}

// Step matches the next orders of a search by the same rules as Match.
func (s *PriceSearch) Step(bids, asks []Entry) (r SearchStep) {
	bids, asks = LeaveOut(bids, asks)
	c := cross(bids, asks)
	if c.lots > 0 {
		bid, ask := bids[c.bids-1], asks[c.asks-1]
		s.Bid, s.Ask = bid.Price, ask.Price
		r = SearchStep{Lots: c.lots, Bid: Reached{bid.ID, bid.Lots - c.bidPart}, Ask: Reached{ask.ID, ask.Lots - c.askPart}}
	}
	if s.Bid > 0 {
		r.Price = middle(s.Ask, s.Bid, rest(bids, c.bids, c.bidPart), rest(asks, c.asks, c.askPart))
	}
	return r
}

// Decisive lists the orders that the next step rests on. If rule 3 leaves an
// order out, that is out, and the list has those that leave nothing for it.
// Otherwise it has all that trade, and the first on each side that do not,
// because their limits bound the price.
func (s *PriceSearch) Decisive(bids, asks []Entry) (orders []Entry, out string) {
	c := cross(bids, asks)
	switch c.unmet(bids, asks) {
	case Side_SIDE_BUY:
		return slices.Concat(bids[:c.bids-1], asks[:c.asks]), bids[c.bids-1].ID
	case Side_SIDE_SELL:
		return slices.Concat(bids[:c.bids], asks[:c.asks-1]), asks[c.asks-1].ID
	}
	if c.lots == 0 && s.Bid == 0 {
		return nil, ""
	}
	return slices.Concat(withRest(bids, c.bids, c.bidPart), withRest(asks, c.asks, c.askPart)), ""
}

// withRest is the first n orders of a side and the first that rest gives.
func withRest(side []Entry, n int, part uint64) []Entry {
	return side[:len(side)-max(len(rest(side, n, part))-1, 0)]
}

// Validate checks a search's form.
func (s PriceSearch) Validate() error {
	if (s.Bid == 0) != (s.Ask == 0) || s.Bid < s.Ask || s.Bid > MaxPrice {
		return invalid("a price search cannot have the last pair %d and %d", s.Bid, s.Ask)
	}
	return nil
}
