package types

import (
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

// Validate checks a clock's terms.
func (c Clock) Validate(p Params) error {
	if _, _, err := pledgeway.ParseRef(c.Id, p.MaxIdLength); err != nil {
		return errorsmod.Wrap(err, "clock")
	}
	if _, err := pledgeway.Address("owner", c.Owner); err != nil {
		return err
	}
	if c.Unit != Unit_UNIT_HEIGHT && c.Unit != Unit_UNIT_TIME {
		return invalid("a clock counts heights or seconds")
	}
	if c.Start < 0 || c.Start >= MaxPosition || c.Length < 1 || c.Length >= MaxPosition {
		return invalid("a clock starts at zero or later and its epochs have a positive length")
	}
	if c.CutoffAfter < 0 || c.CutoffAfter >= c.Length {
		return invalid("the cutoff lies within the epoch")
	}
	return nil
}

// Position is the committed height or time, whichever the clock counts.
func (c Clock) Position(ctx sdk.Context) int64 {
	if c.Unit == Unit_UNIT_TIME {
		return ctx.BlockTime().Unix()
	}
	return ctx.BlockHeight()
}

// Reached is the number of the last epoch whose point at the offset has come,
// or zero.
func (c Clock) Reached(position, offset int64) uint64 {
	since := position - c.Start - offset
	if since < 0 {
		return 0
	}
	return uint64(since/c.Length) + 1
}

// At is the position of an epoch's point at the offset. It refuses an epoch
// that will never come.
func (c Clock) At(epoch uint64, offset int64) (int64, error) {
	if epoch == 0 || epoch-1 > uint64((MaxPosition-c.Start)/c.Length) {
		return 0, invalid("clock %s has no epoch %d", c.Id, epoch)
	}
	return c.Start + int64(epoch-1)*c.Length + offset, nil
}

// Cutoff is where the snapshot of an epoch is taken. Only what changed before
// it counts.
func (c Clock) Cutoff(epoch uint64) (int64, error) { return c.At(epoch, c.CutoffAfter) }

// CountsFrom is the first epoch whose snapshot has a change made at position.
func (c Clock) CountsFrom(position int64) uint64 { return c.Reached(position, c.CutoffAfter) + 1 }

// Validate checks a ledger.
func (l Ledger) Validate(p Params) error {
	if _, _, err := pledgeway.ParseRef(l.Id, p.MaxIdLength); err != nil {
		return errorsmod.Wrap(err, "ledger")
	}
	if _, err := pledgeway.Address("owner", l.Owner); err != nil {
		return err
	}
	_, _, err := pledgeway.ParseRef(l.Clock, p.MaxIdLength)
	return errorsmod.Wrap(err, "clock")
}

// ValidateWeight checks one weight. Zero removes a member.
func ValidateWeight(w sdkmath.Int) error {
	if w.IsNil() || w.IsNegative() || w.GT(MaxWeight) {
		return invalid("a weight is between zero and 2^120")
	}
	return nil
}
