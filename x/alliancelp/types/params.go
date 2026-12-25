package types

import (
	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// DefaultParams returns the starting limits.
func DefaultParams() Params { return Params{MaxPageSize: 100, MaxFunders: 16, MaxLots: 32} }

// Ceilings are the highest limits governance can set. Genesis is checked
// against them, so that lowering a limit never blocks an import.
func Ceilings() Params { return Params{MaxPageSize: 1_000, MaxFunders: 64, MaxLots: 64} }

// Validate checks every limit for a usable range.
func (p Params) Validate() error {
	c := Ceilings()
	for _, l := range []struct {
		name       string
		value, max uint32
	}{
		{"max_page_size", p.MaxPageSize, c.MaxPageSize},
		{"max_funders", p.MaxFunders, c.MaxFunders},
		{"max_lots", p.MaxLots, c.MaxLots},
	} {
		if l.value == 0 || l.value > l.max {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s must be between 1 and %d", l.name, l.max)
		}
	}
	return nil
}
