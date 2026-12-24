package types

import (
	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// DefaultParams returns the starting limits. The shortest delay is a day of
// six-second blocks.
func DefaultParams() Params {
	return Params{MaxPageSize: 100, MaxPositions: 8, MaxAssets: 8, MaxRoutes: 8, MinDelayBlocks: 14_400, MaxStepGas: 20_000_000}
}

// Ceilings are the highest limits governance can set. Genesis is checked
// against them, so that lowering a limit never blocks an import.
func Ceilings() Params {
	return Params{MaxPageSize: 1_000, MaxPositions: 16, MaxAssets: 16, MaxRoutes: 16, MinDelayBlocks: MaxBlocks, MaxStepGas: 100_000_000}
}

// Validate checks every limit for a usable range.
func (p Params) Validate() error {
	c := Ceilings()
	for _, l := range []struct {
		name       string
		value, max uint64
	}{
		{"max_page_size", uint64(p.MaxPageSize), uint64(c.MaxPageSize)},
		{"max_positions", uint64(p.MaxPositions), uint64(c.MaxPositions)},
		{"max_assets", uint64(p.MaxAssets), uint64(c.MaxAssets)},
		{"max_routes", uint64(p.MaxRoutes), uint64(c.MaxRoutes)},
		{"min_delay_blocks", p.MinDelayBlocks, c.MinDelayBlocks},
		{"max_step_gas", p.MaxStepGas, c.MaxStepGas},
	} {
		if l.value == 0 || l.value > l.max {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s must be between 1 and %d", l.name, l.max)
		}
	}
	return nil
}
