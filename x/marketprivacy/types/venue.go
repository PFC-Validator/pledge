package types

import (
	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

// Validate checks the terms' form.
func (t VenueTerms) Validate(p Params) error {
	for _, phase := range []struct {
		name          string
		blocks, least uint64
	}{
		{"commit_blocks", t.CommitBlocks, MinPhaseBlocks},
		{"reveal_blocks", t.RevealBlocks, MinPhaseBlocks},
		{"settle_blocks", t.SettleBlocks, MinSettleBlocks},
	} {
		if phase.blocks < phase.least || phase.blocks > p.MaxPhaseBlocks {
			return invalid("%s must be %d to %d", phase.name, phase.least, p.MaxPhaseBlocks)
		}
	}
	if t.IntentVersion == 0 {
		return invalid("a venue names a version of its intent type")
	}
	_, _, err := pledgeway.ParseRef(t.IntentType, p.MaxIdLength)
	return err
}

// Validate checks a venue's form.
func (v Venue) Validate(p Params) error {
	if _, _, err := pledgeway.ParseRef(v.Market, p.MaxIdLength); err != nil {
		return err
	}
	if _, err := pledgeway.Address("owner", v.Owner); err != nil {
		return err
	}
	if v.RegisteredHeight < 0 || v.StartHeight < 0 || v.Active && v.StartHeight == 0 || v.StartHeight > 0 && v.StartHeight <= v.RegisteredHeight {
		return invalid("venue %s is not in a possible state", v.Market)
	}
	return v.Terms.Validate(p)
}

func (t VenueTerms) length() uint64 { return t.CommitBlocks + t.RevealBlocks + t.SettleBlocks }

// Schedule says where a round of the venue is at a height. The caller took the
// round's number from a stored round or from Current, so nothing overflows.
func (v Venue) Schedule(round uint64, height int64) Schedule {
	start := v.StartHeight + int64((round-1)*v.Terms.length())
	s := Schedule{Round: round, RevealHeight: start + int64(v.Terms.CommitBlocks), EndHeight: start + int64(v.Terms.length())}
	s.SettleHeight = s.RevealHeight + int64(v.Terms.RevealBlocks)
	switch {
	case height < start:
	case height < s.RevealHeight:
		s.Phase = Phase_PHASE_COMMIT
	case height < s.SettleHeight:
		s.Phase = Phase_PHASE_REVEAL
	case height < s.EndHeight:
		s.Phase = Phase_PHASE_SETTLE
	default:
		s.Phase = Phase_PHASE_OVER
	}
	return s
}

// Current is the round that a height belongs to. Before the venue has started
// there is none.
func (v Venue) Current(height int64) (Schedule, bool) {
	if v.StartHeight == 0 || height < v.StartHeight {
		return Schedule{}, false
	}
	return v.Schedule(uint64(height-v.StartHeight)/v.Terms.length()+1, height), true
}
