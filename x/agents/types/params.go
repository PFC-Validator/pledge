package types

import (
	errorsmod "cosmossdk.io/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultParams returns the starting limits.
func DefaultParams() Params {
	return Params{MaxIdLength: 64, MaxListLength: 32, MaxReasonLength: 256, MaxPageSize: 100}
}

// Ceilings are the highest limits governance can set. Genesis is checked
// against them and not against the current parameters, because a record
// accepted before a limit was lowered must still import.
func Ceilings() Params {
	return Params{MaxIdLength: 64, MaxListLength: 256, MaxReasonLength: 4_096, MaxPageSize: 1_000}
}

// Validate checks every limit for a usable range.
func (p Params) Validate() error {
	c := Ceilings()
	for _, l := range []struct {
		name       string
		value, max uint32
	}{
		{"max_id_length", p.MaxIdLength, c.MaxIdLength},
		{"max_list_length", p.MaxListLength, c.MaxListLength},
		{"max_reason_length", p.MaxReasonLength, c.MaxReasonLength},
		{"max_page_size", p.MaxPageSize, c.MaxPageSize},
	} {
		if l.value == 0 || l.value > l.max {
			return invalid("%s must be between 1 and %d", l.name, l.max)
		}
	}
	return nil
}

func overLimit(what string, size int, max uint32) error {
	return errorsmod.Wrapf(pledgeway.ErrLimit, "%s has %d, the limit is %d", what, size, max)
}
