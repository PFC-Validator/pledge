package types

// DefaultParams returns the starting limits.
func DefaultParams() Params {
	return Params{MaxIdLength: 128, MaxPageSize: 100, MaxStep: 50, MaxPhaseBlocks: 10_000}
}

// Ceilings are the highest limits governance can set. Genesis is checked
// against them and not against the current parameters, because a record
// accepted before a limit was lowered must still import.
func Ceilings() Params {
	return Params{MaxIdLength: 128, MaxPageSize: 1_000, MaxStep: 1_000, MaxPhaseBlocks: 1_000_000}
}

// Validate checks every limit for a usable range.
func (p Params) Validate() error {
	c := Ceilings()
	for _, l := range []struct {
		name       string
		value, max uint64
	}{
		{"max_id_length", uint64(p.MaxIdLength), uint64(c.MaxIdLength)},
		{"max_page_size", uint64(p.MaxPageSize), uint64(c.MaxPageSize)},
		{"max_step", uint64(p.MaxStep), uint64(c.MaxStep)},
		{"max_phase_blocks", p.MaxPhaseBlocks, c.MaxPhaseBlocks},
	} {
		if l.value == 0 || l.value > l.max {
			return invalid("%s must be between 1 and %d", l.name, l.max)
		}
	}
	return nil
}
