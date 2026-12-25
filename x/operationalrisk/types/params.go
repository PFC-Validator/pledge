package types

import (
	"math/big"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// Fixed limits. The parameters can only be set below the ceilings, which also
// bound what genesis accepts, so that lowering a parameter never makes an
// exported state impossible to import.
const (
	MaxIDLength        = 128
	MaxOperationLength = 512
	MaxHashLength      = 64
	// MaxBlocks bounds every delay and block window, about three years.
	MaxBlocks = 1 << 24
	// MaxSeconds bounds every age, skew and time window, about three years.
	MaxSeconds = 100_000_000
	// MaxConflicts bounds the different observations kept for one revision.
	MaxConflicts = 8
	// MaxDepth is the ceiling of max_depth.
	MaxDepth = 16

	maxNameLength    = 64
	ceilListLength   = 256
	ceilReasonLength = 4096
	ceilPageSize     = 1000
	ceilBuckets      = 1024
	ceilHistory      = 1024
	ceilDue          = 1000
	// defaultMaxDelay is 30 days of six-second blocks.
	defaultMaxDelay = 30 * 24 * 60 * 10
)

// maxAmount bounds every amount, so that arithmetic on them cannot overflow.
var maxAmount = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 128))

// DefaultParams suit a pilot.
func DefaultParams() Params {
	return Params{
		MaxListLength: 32, MaxReasonLength: 256, MaxPageSize: 100, MaxDepth: 4,
		MaxBuckets: 128, MaxHistory: 128, MaxDelayBlocks: defaultMaxDelay, MaxDuePerBlock: 100,
	}
}

// Ceilings are the largest parameters.
func Ceilings() Params {
	return Params{
		MaxListLength: ceilListLength, MaxReasonLength: ceilReasonLength, MaxPageSize: ceilPageSize, MaxDepth: MaxDepth,
		MaxBuckets: ceilBuckets, MaxHistory: ceilHistory, MaxDelayBlocks: MaxBlocks, MaxDuePerBlock: ceilDue,
	}
}

// Validate checks that every limit is set and below its ceiling.
func (p Params) Validate() error {
	for _, l := range []struct {
		name       string
		value, max uint64
	}{
		{"max_list_length", uint64(p.MaxListLength), ceilListLength},
		{"max_reason_length", uint64(p.MaxReasonLength), ceilReasonLength},
		{"max_page_size", uint64(p.MaxPageSize), ceilPageSize},
		{"max_depth", uint64(p.MaxDepth), MaxDepth},
		{"max_buckets", uint64(p.MaxBuckets), ceilBuckets},
		{"max_history", uint64(p.MaxHistory), ceilHistory},
		{"max_delay_blocks", p.MaxDelayBlocks, MaxBlocks},
		{"max_due_per_block", uint64(p.MaxDuePerBlock), ceilDue},
	} {
		if l.value == 0 || l.value > l.max {
			return invalid("%s must be 1 to %d", l.name, l.max)
		}
	}
	return nil
}

// CheckReason bounds a reason reference.
func (p Params) CheckReason(reason string) error {
	if len(reason) > int(p.MaxReasonLength) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "reason is longer than %d bytes", p.MaxReasonLength)
	}
	return nil
}

func (p Params) checkList(name string, n int) error {
	if n > int(p.MaxListLength) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "%s has more than %d entries", name, p.MaxListLength)
	}
	return nil
}

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

// maxTaken bounds what a budget can have used. Records are not bounded by its
// capacity, and this is 2^64 of the greatest amount.
var maxTaken = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 192))

// inRange accepts zero up to 2^128.
func inRange(i sdkmath.Int) bool { return !i.IsNil() && !i.IsNegative() && i.LTE(maxAmount) }
