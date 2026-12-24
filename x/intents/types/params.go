package types

import (
	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// DefaultParams returns the starting limits.
func DefaultParams() Params {
	return Params{MaxPayloadBytes: 4_096, MaxSchemaBytes: 16_384, MaxIdLength: 64, MaxListLength: 32, MaxPageSize: 100}
}

// Ceilings are the highest limits governance can set. Genesis is checked
// against them and not against the current parameters, because a record
// accepted before a limit was lowered must still import. IDs stay short
// because handlers join an intent ID and a fill ID into one operation ID.
func Ceilings() Params {
	return Params{MaxPayloadBytes: 65_536, MaxSchemaBytes: 262_144, MaxIdLength: 64, MaxListLength: 256, MaxPageSize: 1_000}
}

// Validate checks every limit for a usable range.
func (p Params) Validate() error {
	c := Ceilings()
	for _, l := range []struct {
		name       string
		value, max uint32
	}{
		{"max_payload_bytes", p.MaxPayloadBytes, c.MaxPayloadBytes},
		{"max_schema_bytes", p.MaxSchemaBytes, c.MaxSchemaBytes},
		{"max_id_length", p.MaxIdLength, c.MaxIdLength},
		{"max_list_length", p.MaxListLength, c.MaxListLength},
		{"max_page_size", p.MaxPageSize, c.MaxPageSize},
	} {
		if l.value == 0 || l.value > l.max {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s must be between 1 and %d", l.name, l.max)
		}
	}
	return nil
}
