package types

import (
	"slices"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

// DefaultParams returns the starting limits. Without fixture denoms, nothing
// trades through an app before governance has listed it.
func DefaultParams() Params {
	return Params{MaxIdLength: 128, MaxPageSize: 100, MaxListLength: 32, MaxTextLength: 256, MaxFeeBps: 1_000}
}

// Ceilings are the highest limits governance can set. Genesis is checked
// against them and not against the current parameters, because a record
// accepted before a limit was lowered must still import.
func Ceilings() Params {
	return Params{MaxIdLength: 128, MaxPageSize: 1_000, MaxListLength: 256, MaxTextLength: 4_096, MaxFeeBps: BasisPoints}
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
		{"max_list_length", p.MaxListLength, c.MaxListLength},
		{"max_text_length", p.MaxTextLength, c.MaxTextLength},
		{"max_fee_bps", p.MaxFeeBps, c.MaxFeeBps},
	} {
		if l.value == 0 || l.value > l.max {
			return invalid("%s must be between 1 and %d", l.name, l.max)
		}
	}
	if len(p.FixtureDenoms) > int(c.MaxListLength) {
		return invalid("there are at most %d fixture denoms", c.MaxListLength)
	}
	for i, denom := range p.FixtureDenoms {
		if err := sdk.ValidateDenom(denom); err != nil {
			return invalid("fixture denom: %v", err)
		}
		if slices.Contains(p.FixtureDenoms[:i], denom) {
			return invalid("fixture denom %s appears twice", denom)
		}
	}
	return nil
}
