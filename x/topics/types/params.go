package types

import (
	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// Ceilings of the parameters. Stored objects are held to these rather than to
// the current parameters, which may have been lowered since.
const (
	MaxPayloadBytes  = 1 << 18
	MaxIDLength      = 128
	MaxListLength    = 1_024
	MaxPageSize      = 1_000
	MaxPrunePerBlock = 10_000
)

// DefaultParams are starting values for a test network.
func DefaultParams() Params {
	return Params{
		MaxPayloadBytes: 16_384,
		MaxIdLength:     64,
		MaxListLength:   64,
		MaxPageSize:     100,
		PrunePerBlock:   100,
	}
}

// Validate checks every limit for a usable range.
func (p Params) Validate() error {
	for _, l := range []struct {
		name       string
		value, max uint32
	}{
		{"max_payload_bytes", p.MaxPayloadBytes, MaxPayloadBytes},
		{"max_id_length", p.MaxIdLength, MaxIDLength},
		{"max_list_length", p.MaxListLength, MaxListLength},
		{"max_page_size", p.MaxPageSize, MaxPageSize},
		{"prune_per_block", p.PrunePerBlock, MaxPrunePerBlock},
	} {
		if l.value == 0 || l.value > l.max {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s must be between 1 and %d", l.name, l.max)
		}
	}
	return nil
}
