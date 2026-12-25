package types

import (
	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// DefaultParams returns the starting limits.
func DefaultParams() Params {
	return Params{MaxPageSize: 100, MaxGauges: 16, MaxDenoms: 4, MaxEpochs: 1_000, MaxAdvance: 32}
}

// Ceilings are the highest limits governance can set. Genesis is checked
// against them, so that lowering a limit never blocks an import.
func Ceilings() Params {
	return Params{MaxPageSize: 1_000, MaxGauges: 32, MaxDenoms: 8, MaxEpochs: 10_000, MaxAdvance: 256}
}

// Validate checks every limit for a usable range.
func (p Params) Validate() error {
	c := Ceilings()
	for _, l := range []struct {
		name       string
		value, max uint64
	}{
		{"max_page_size", uint64(p.MaxPageSize), uint64(c.MaxPageSize)},
		{"max_gauges", uint64(p.MaxGauges), uint64(c.MaxGauges)},
		{"max_denoms", uint64(p.MaxDenoms), uint64(c.MaxDenoms)},
		{"max_epochs", p.MaxEpochs, c.MaxEpochs},
		{"max_advance", uint64(p.MaxAdvance), uint64(c.MaxAdvance)},
	} {
		if l.value == 0 || l.value > l.max {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s must be between 1 and %d", l.name, l.max)
		}
	}
	return nil
}
