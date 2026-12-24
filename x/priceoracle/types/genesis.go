package types

import "slices"

// DefaultGenesis has no feeds.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

// Validate checks the feeds and every stored price. Prices are in order of
// feed and height.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	if len(g.Feeds) > MaxFeeds {
		return invalid("there are at most %d feeds", MaxFeeds)
	}
	feeds := map[string]Feed{}
	for _, f := range g.Feeds {
		if err := f.Validate(); err != nil {
			return err
		}
		if _, ok := feeds[f.Id]; ok {
			return invalid("feed %s is repeated", f.Id)
		}
		feeds[f.Id] = f
	}
	for i, p := range g.Prices {
		f, ok := feeds[p.Feed]
		if !ok || p.Version == 0 || p.Version > f.Version {
			return invalid("the price of %.40q at %d has no feed or a future version", p.Feed, p.AppliedHeight)
		}
		if p.Value.IsNil() || !p.Value.IsPositive() || p.Value.GT(maxValue) || p.Decimals > maxDecimals || p.ObservedAt <= 0 {
			return invalid("the price of %s at %d is out of range", p.Feed, p.AppliedHeight)
		}
		if p.SignedHeight <= 0 || p.AppliedHeight != p.SignedHeight+1 || p.Power <= 0 || p.TotalPower < p.Power {
			return invalid("the price of %s at %d has inconsistent heights or powers", p.Feed, p.AppliedHeight)
		}
		if p.Version == f.Version && (p.Base != f.Base || p.Quote != f.Quote || p.Decimals != f.Decimals) {
			return invalid("the price of %s at %d has other units than its feed", p.Feed, p.AppliedHeight)
		}
		if i > 0 {
			if last := g.Prices[i-1]; p.Feed < last.Feed || p.Feed == last.Feed && (p.AppliedHeight <= last.AppliedHeight || p.Version < last.Version) {
				return invalid("the price of %s at %d is repeated or out of order", p.Feed, p.AppliedHeight)
			}
		}
	}
	for i, id := range g.Held {
		if !slices.ContainsFunc(g.Prices, func(p Price) bool { return p.Feed == id }) || i > 0 && id <= g.Held[i-1] {
			return invalid("the held feed %.40q has no price, is repeated or out of order", id)
		}
	}
	return nil
}
