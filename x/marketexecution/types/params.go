package types

// DefaultParams returns the starting limits.
func DefaultParams() Params {
	return Params{MaxIdLength: 128, MaxPageSize: 100, MaxBatchOrders: 100, MaxFailures: 5, MaxOutputFees: 4, MaxOutputFeeBps: 1_000}
}

// Ceilings are the highest limits governance can set. Genesis is checked
// against them and not against the current parameters, because a record
// accepted before a limit was lowered must still import.
func Ceilings() Params {
	return Params{MaxIdLength: 128, MaxPageSize: 1_000, MaxBatchOrders: 500, MaxFailures: 50, MaxOutputFees: 16, MaxOutputFeeBps: BasisPoints}
}

// Validate checks every limit for a usable range.
func (p Params) Validate() error {
	c := Ceilings()
	for _, l := range []struct {
		name       string
		value, max uint32
	}{
		{"max_id_length", p.MaxIdLength, c.MaxIdLength},
		{"max_page_size", p.MaxPageSize, c.MaxPageSize},
		{"max_batch_orders", p.MaxBatchOrders, c.MaxBatchOrders},
		{"max_failures", p.MaxFailures, c.MaxFailures},
		{"max_output_fees", p.MaxOutputFees, c.MaxOutputFees},
		{"max_output_fee_bps", p.MaxOutputFeeBps, c.MaxOutputFeeBps},
	} {
		if l.value == 0 || l.value > l.max {
			return invalid("%s must be between 1 and %d", l.name, l.max)
		}
	}
	return nil
}
