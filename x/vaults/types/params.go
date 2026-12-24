package types

// DefaultParams returns the starting limits.
func DefaultParams() Params {
	return Params{
		MaxIdLength: 64, MaxPageSize: 100, MaxHoldings: 8, MaxLines: 16, MaxOpenRequests: 16,
		MaxBlockSettlements: 100, MaxBlockPools: 50, PaymentGas: 1_000_000,
	}
}

// Ceilings are the highest limits governance can set. Genesis is checked
// against them and not against the current parameters, because a record
// accepted before a limit was lowered must still import.
func Ceilings() Params {
	return Params{
		MaxIdLength: 128, MaxPageSize: 1_000, MaxHoldings: 31, MaxLines: 256, MaxOpenRequests: 256,
		MaxBlockSettlements: 10_000, MaxBlockPools: 1_000, PaymentGas: 20_000_000,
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
		{"max_page_size", uint64(p.MaxPageSize), uint64(c.MaxPageSize)},
		{"max_holdings", uint64(p.MaxHoldings), uint64(c.MaxHoldings)},
		{"max_lines", uint64(p.MaxLines), uint64(c.MaxLines)},
		{"max_open_requests", uint64(p.MaxOpenRequests), uint64(c.MaxOpenRequests)},
		{"max_block_settlements", uint64(p.MaxBlockSettlements), uint64(c.MaxBlockSettlements)},
		{"max_block_pools", uint64(p.MaxBlockPools), uint64(c.MaxBlockPools)},
		{"payment_gas", p.PaymentGas, c.PaymentGas},
	} {
		if l.value == 0 || l.value > l.max {
			return invalid("%s must be between 1 and %d", l.name, l.max)
		}
	}
	return nil
}
