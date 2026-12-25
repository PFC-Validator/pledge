package types

import (
	"math/big"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// Fixed limits. The parameters can only be set below the ceilings, which also
// bound what genesis accepts, so that lowering a parameter never makes an
// exported state impossible to import.
const (
	MaxIDLength        = 128
	MaxOperationLength = 512
	// MaxBlocks bounds every delay and age, about three years of blocks.
	MaxBlocks = 1 << 24

	// defaultMaxDelay is 30 days of six-second blocks. That is long enough to
	// notice and cancel a bad request, and short enough that a mistake in the
	// first rules does not lock a paused vault for years.
	defaultMaxDelay = 30 * 24 * 60 * 10

	maxActionLength  = 64
	ceilListLength   = 1000
	ceilReasonLength = 4096
	ceilPageSize     = 1000
)

// maxAmount bounds every amount, so that arithmetic on them cannot overflow.
var maxAmount = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 128))

// DefaultParams suit a pilot.
func DefaultParams() Params {
	return Params{MaxListLength: 64, MaxReasonLength: 256, MaxPageSize: 100, MaxRelaxationDelayBlocks: defaultMaxDelay}
}

// Ceilings are the largest parameters.
func Ceilings() Params {
	return Params{MaxListLength: ceilListLength, MaxReasonLength: ceilReasonLength, MaxPageSize: ceilPageSize, MaxRelaxationDelayBlocks: MaxBlocks}
}

// Validate checks that every limit is set and below its ceiling.
func (p Params) Validate() error {
	for _, l := range []struct {
		name       string
		value, max uint32
	}{
		{"max_list_length", p.MaxListLength, ceilListLength},
		{"max_reason_length", p.MaxReasonLength, ceilReasonLength},
		{"max_page_size", p.MaxPageSize, ceilPageSize},
	} {
		if l.value == 0 || l.value > l.max {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s must be 1 to %d", l.name, l.max)
		}
	}
	if p.MaxRelaxationDelayBlocks == 0 || p.MaxRelaxationDelayBlocks > MaxBlocks {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "max_relaxation_delay_blocks must be 1 to %d", MaxBlocks)
	}
	return nil
}
