package types

import (
	"math"

	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// Fixed limits. They keep every sum of gas far from overflow and every scan
// of the targets short.
const (
	ceilTargets      = 100
	ceilGas          = 1_000_000_000
	maxInterval      = 1 << 32
	maxFailureStreak = 10_000
)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

// DefaultParams leave room for a few contracts. Nothing runs until governance
// registers a target.
func DefaultParams() Params {
	return Params{MaxTargets: 16, MaxBlockGas: 10_000_000, OverheadGas: 100_000}
}

// Validate checks the limits.
func (p Params) Validate() error {
	if p.MaxTargets == 0 || p.MaxTargets > ceilTargets {
		return invalid("max_targets must be 1 to %d", ceilTargets)
	}
	if p.MaxBlockGas == 0 || p.MaxBlockGas > ceilGas {
		return invalid("max_block_gas must be 1 to %d", ceilGas)
	}
	if p.OverheadGas == 0 || p.OverheadGas > p.MaxBlockGas {
		return invalid("overhead_gas must be 1 to max_block_gas")
	}
	return nil
}

// Validate checks a target's settings.
func (t Target) Validate() error {
	if t.Id == 0 {
		return invalid("a target needs an ID")
	}
	if _, err := pledgeway.Address("contract", t.Contract); err != nil {
		return err
	}
	if t.IntervalBlocks == 0 || t.IntervalBlocks > maxInterval {
		return invalid("interval_blocks must be 1 to %d", uint64(maxInterval))
	}
	if t.AnchorHeight <= 0 || t.AnchorHeight > math.MaxInt64/2 {
		return invalid("anchor_height %d is out of range", t.AnchorHeight)
	}
	if t.GasLimit == 0 || t.GasLimit > ceilGas {
		return invalid("gas_limit must be 1 to %d", ceilGas)
	}
	if t.FailureThreshold == 0 || t.FailureThreshold > maxFailureStreak {
		return invalid("failure_threshold must be 1 to %d", maxFailureStreak)
	}
	return nil
}

// DueAfter returns the first height of the schedule above height.
func (t Target) DueAfter(height int64) int64 {
	if height < t.AnchorHeight {
		return t.AnchorHeight
	}
	interval := int64(t.IntervalBlocks)
	return t.AnchorHeight + ((height-t.AnchorHeight)/interval+1)*interval
}

// Admit checks that all enabled targets fit into one block together. Their
// intervals do not matter: any two of them meet sooner or later, and then
// neither may wait.
func Admit(p Params, targets []Target) (Capacity, error) {
	c := Capacity{MaxBlockGas: p.MaxBlockGas, MaxTargets: p.MaxTargets, Targets: uint32(len(targets))}
	for _, t := range targets {
		if t.Enabled {
			c.ReservedGas += t.GasLimit + p.OverheadGas
		}
	}
	if c.Targets > c.MaxTargets {
		return c, errorsmod.Wrapf(pledgeway.ErrLimit, "%d targets are over the limit of %d", c.Targets, c.MaxTargets)
	}
	if c.ReservedGas > c.MaxBlockGas {
		return c, errorsmod.Wrapf(pledgeway.ErrLimit, "the enabled targets need %d gas in one block, over the limit of %d", c.ReservedGas, c.MaxBlockGas)
	}
	return c, nil
}
