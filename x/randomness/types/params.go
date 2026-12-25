package types

import (
	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// Limits that are part of consensus and cannot be changed by a parameter.
const (
	// SlotVersion is the version of BeaconSlot.
	SlotVersion = 1
	// MaxSharesPerSlot bounds the rounds one validator can work on at once.
	MaxSharesPerSlot = 4
	// MaxSlotBytes holds that many shares with the largest numbers.
	MaxSlotBytes = 320
	// MaxParticipants bounds a committee, and an index is below it.
	MaxParticipants = 64
	// MaxChecksPerBlock bounds the signature checks in one block. Every
	// participant's first share is checked before anyone's second, so nobody
	// can use up the checks of the others.
	MaxChecksPerBlock = MaxParticipants
	// MaxRoundInterval bounds the blocks between two cutoffs.
	MaxRoundInterval = 1_000_000
	// MaxReasonLength bounds the reason for giving up a round.
	MaxReasonLength = 256

	maxPendingRounds = 1000
	maxPopulation    = 10_000
	minIDLength      = 96
	maxIDLength      = 256
	maxPageSize      = 1000
)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

// DefaultParams allow ten minutes of six-second blocks before a stalled round
// may be given up.
func DefaultParams() Params {
	return Params{MaxPendingRounds: 100, MinStallBlocks: 100, MaxPopulation: 1000, MaxIdLength: 128, MaxPageSize: 100}
}

// Validate checks every limit. An ID must have room for an audit of a
// 32-byte address.
func (p Params) Validate() error {
	if p.MaxPendingRounds == 0 || p.MaxPendingRounds > maxPendingRounds {
		return invalid("max_pending_rounds must be from 1 to %d", maxPendingRounds)
	}
	if p.MinStallBlocks == 0 || p.MinStallBlocks > 1<<32 {
		return invalid("min_stall_blocks must be from 1 to %d", uint64(1<<32))
	}
	if p.MaxPopulation == 0 || p.MaxPopulation > maxPopulation {
		return invalid("max_population must be from 1 to %d", maxPopulation)
	}
	if p.MaxIdLength < minIDLength || p.MaxIdLength > maxIDLength {
		return invalid("max_id_length must be from %d to %d", minIDLength, maxIDLength)
	}
	if p.MaxPageSize == 0 || p.MaxPageSize > maxPageSize {
		return invalid("max_page_size must be from 1 to %d", maxPageSize)
	}
	return nil
}
