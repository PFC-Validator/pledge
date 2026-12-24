package types

// DefaultParams returns the starting limits.
func DefaultParams() Params {
	return Params{
		MaxIdLength: 64, MaxListLength: 100, MaxPageSize: 100, MaxPayloadBytes: 4_096,
		MaxEpochs: 20, MaxWork: 1_000, MaxGas: 2_000_000,
	}
}

// Ceilings are the highest limits governance can set. Genesis is checked
// against them and not against the current parameters, because a record
// accepted before a limit was lowered must still import.
func Ceilings() Params {
	return Params{
		MaxIdLength: 128, MaxListLength: 1_000, MaxPageSize: 1_000, MaxPayloadBytes: 64 << 10,
		MaxEpochs: 1_000, MaxWork: 1_000_000, MaxGas: 50_000_000,
	}
}

// Validate checks every limit for a usable range.
func (p Params) Validate() error {
	c := Ceilings()
	for _, l := range []struct {
		name       string
		value, max uint64
	}{
		{"max_id_length", uint64(p.MaxIdLength), uint64(c.MaxIdLength)},
		{"max_list_length", uint64(p.MaxListLength), uint64(c.MaxListLength)},
		{"max_page_size", uint64(p.MaxPageSize), uint64(c.MaxPageSize)},
		{"max_payload_bytes", uint64(p.MaxPayloadBytes), uint64(c.MaxPayloadBytes)},
		{"max_epochs", uint64(p.MaxEpochs), uint64(c.MaxEpochs)},
		{"max_work", p.MaxWork, c.MaxWork},
		{"max_gas", p.MaxGas, c.MaxGas},
	} {
		if l.value == 0 || l.value > l.max {
			return invalid("%s must be between 1 and %d", l.name, l.max)
		}
	}
	return nil
}
