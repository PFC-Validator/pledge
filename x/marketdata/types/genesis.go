package types

// DefaultGenesis lists nothing.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

// Validate checks every record and its versions. The keeper checks what they
// refer to.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	var lastAsset Asset
	for _, a := range g.Assets {
		if err := a.Validate(); err != nil {
			return err
		}
		if err := next(Ref{lastAsset.Id, lastAsset.Version}, Ref{a.Id, a.Version}); err != nil {
			return err
		}
		if a.Version > 1 {
			if err := a.Follows(lastAsset); err != nil {
				return err
			}
		}
		lastAsset = a
	}
	var last Ref
	for _, s := range g.Sources {
		if err := s.Validate(); err != nil {
			return err
		}
		if err := next(last, Ref{s.Id, s.Version}); err != nil {
			return err
		}
		last = Ref{s.Id, s.Version}
	}
	last = Ref{}
	for _, c := range g.Calendars {
		if err := c.Validate(); err != nil {
			return err
		}
		if err := next(last, Ref{c.Id, c.Version}); err != nil {
			return err
		}
		last = Ref{c.Id, c.Version}
	}
	for i, h := range g.Halts {
		if err := h.Validate(); err != nil {
			return err
		}
		if i > 0 && h.Calendar <= g.Halts[i-1].Calendar {
			return invalid("the halts are out of order at %s", h.Calendar)
		}
	}
	for i, p := range g.Pins {
		if err := p.Validate(); err != nil {
			return err
		}
		if i > 0 && (p.BaseDenom < g.Pins[i-1].BaseDenom || p.BaseDenom == g.Pins[i-1].BaseDenom && p.QuoteDenom <= g.Pins[i-1].QuoteDenom) {
			return invalid("the pins are out of order at %s", p.BaseDenom)
		}
	}
	for i, p := range g.SimulatedPools {
		if err := p.Validate(); err != nil {
			return err
		}
		if i > 0 && p.Id <= g.SimulatedPools[i-1].Id {
			return invalid("the pools are out of order at %s", p.Id)
		}
	}
	return nil
}

// next checks that versions are complete and in order.
func next(last, now Ref) error {
	if now.Id == last.Id && now.Version == last.Version+1 || now.Id > last.Id && now.Version == 1 {
		return nil
	}
	return invalid("version %d of %s is missing, repeated or out of order", now.Version, now.Id)
}
