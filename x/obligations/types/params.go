package types

import (
	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultParams returns the starting limits, with no servicing fee.
func DefaultParams() Params {
	return Params{MaxWaterfallTiers: 8, MaxAllocations: 24, MaxIdLength: 64, MaxNoteLength: 256, MaxPageSize: 100}
}

// Ceilings are the highest limits governance can set. Genesis is checked
// against them and not against the current parameters, because a record
// accepted before a limit was lowered must still import. MaxAllocations also
// bounds how many exceptions one revoked receipt can open. All of them, with
// IDs of MaxIdLength, must fit in the gas that x/attestation allows a hook.
func Ceilings() Params {
	return Params{MaxWaterfallTiers: 16, MaxAllocations: 24, MaxIdLength: 64, MaxNoteLength: 1_024, MaxPageSize: 1_000}
}

// Validate checks every limit for a usable range, and the fee.
func (p Params) Validate() error {
	c := Ceilings()
	for _, l := range []struct {
		name       string
		value, max uint32
	}{
		{"max_waterfall_tiers", p.MaxWaterfallTiers, c.MaxWaterfallTiers},
		{"max_allocations", p.MaxAllocations, c.MaxAllocations},
		{"max_id_length", p.MaxIdLength, c.MaxIdLength},
		{"max_note_length", p.MaxNoteLength, c.MaxNoteLength},
		{"max_page_size", p.MaxPageSize, c.MaxPageSize},
	} {
		if l.value == 0 || l.value > l.max {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s must be between 1 and %d", l.name, l.max)
		}
	}
	if p.ServicingFeeBps > BasisPoints {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "servicing_fee_bps cannot be over %d", BasisPoints)
	}
	if p.ServicingFeeBps > 0 && p.MaxWaterfallTiers < 2 {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a servicing fee needs a waterfall of at least two tiers")
	}
	if p.ServicingFeeBps > 0 || p.ServicingFeeRecipient != "" {
		if _, err := pledgeway.Address("servicing_fee_recipient", p.ServicingFeeRecipient); err != nil {
			return err
		}
	}
	return nil
}
