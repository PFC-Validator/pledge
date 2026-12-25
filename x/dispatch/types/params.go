package types

import (
	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// DefaultParams are starting values for a test network.
func DefaultParams() Params {
	return Params{
		MaxIdLength: 64, MaxListLength: 32, MaxPageSize: 100,
		MaxArgsBytes: 8_192, MaxResultBytes: 4_096, MaxGas: 2_000_000,
		MaxDepth: 3, StallBlocks: 20,
	}
}

// Ceilings are the highest limits governance can set. Stored records are held
// to them and not to the current parameters, which may have been lowered.
func Ceilings() Params {
	return Params{
		MaxIdLength: 100, MaxListLength: 256, MaxPageSize: 1_000,
		MaxArgsBytes: 1 << 17, MaxResultBytes: 1 << 16, MaxGas: 50_000_000,
		MaxDepth: 16, StallBlocks: 1_000_000,
	}
}

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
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
		{"max_args_bytes", uint64(p.MaxArgsBytes), uint64(c.MaxArgsBytes)},
		{"max_result_bytes", uint64(p.MaxResultBytes), uint64(c.MaxResultBytes)},
		{"max_gas", p.MaxGas, c.MaxGas},
		{"max_depth", uint64(p.MaxDepth), uint64(c.MaxDepth)},
		{"stall_blocks", p.StallBlocks, c.StallBlocks},
	} {
		if l.value == 0 || l.value > l.max {
			return invalid("%s must be between 1 and %d", l.name, l.max)
		}
	}
	return nil
}
