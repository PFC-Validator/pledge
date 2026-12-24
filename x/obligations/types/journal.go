package types

import (
	"fmt"
	"strconv"

	sdkmath "cosmossdk.io/math"
)

// Totals is everything about an obligation that its journal determines.
type Totals struct {
	State                                          ObligationState
	Funded, Cleared, Collected, Remitted, Adjusted sdkmath.Int
	Paid                                           []sdkmath.Int
	OpenExceptions                                 uint32
}

// Sequence writes a journal sequence or exception ID as a reference.
func Sequence(n uint64) string { return strconv.FormatUint(n, 10) }

// Fold replays one obligation's journal from its first entry. The keeper's
// stored totals must equal the result. It fails on a gap, on a unit that is
// not the obligation's, on a reversal that does not mirror its entry, and on
// a step that the state before it does not allow.
func Fold(t Terms, entries []JournalEntry) (Totals, error) {
	zero := sdkmath.ZeroInt()
	r := Totals{Funded: zero, Cleared: zero, Collected: zero, Remitted: zero, Adjusted: zero, Paid: make([]sdkmath.Int, len(t.Waterfall))}
	for i := range r.Paid {
		r.Paid[i] = zero
	}
	reversed := map[uint64]bool{}
	for i, e := range entries {
		bad := func(why string) (Totals, error) {
			return r, fmt.Errorf("journal of %s, entry %d (%s): %s", e.Obligation, e.Sequence, e.Kind, why)
		}
		if e.Sequence != uint64(i)+1 {
			return bad("is out of sequence")
		}
		if e.Amount.IsNil() || e.SettlementAmount.IsNil() {
			return bad("has no amount")
		}
		in := func(states ...ObligationState) bool {
			for _, s := range states {
				if r.State == s {
					return true
				}
			}
			return false
		}
		ok, unit := true, ""
		switch e.Kind {
		case EntryKind_ENTRY_KIND_OPENED:
			ok = i == 0
			r.State = ObligationState_OBLIGATION_STATE_PROPOSED
		case EntryKind_ENTRY_KIND_APPROVED:
			ok = in(ObligationState_OBLIGATION_STATE_PROPOSED, ObligationState_OBLIGATION_STATE_APPROVED)
			r.State = ObligationState_OBLIGATION_STATE_APPROVED
		case EntryKind_ENTRY_KIND_FUNDED:
			ok, unit = in(ObligationState_OBLIGATION_STATE_APPROVED) && e.Amount.Equal(t.Advance), t.SettlementDenom
			r.State, r.Funded = ObligationState_OBLIGATION_STATE_FUNDED, r.Funded.Add(e.Amount)
		case EntryKind_ENTRY_KIND_COLLECTED:
			ok, unit = in(ObligationState_OBLIGATION_STATE_FUNDED) && e.Amount.IsPositive() && e.SettlementAmount.IsPositive(), t.Currency
			r.Cleared, r.Collected = r.Cleared.Add(e.Amount), r.Collected.Add(e.SettlementAmount)
		case EntryKind_ENTRY_KIND_REMITTED:
			if int(e.Tier) >= len(r.Paid) {
				return bad("names an unknown tier")
			}
			ok, unit = in(ObligationState_OBLIGATION_STATE_FUNDED) && e.Amount.IsPositive(), t.SettlementDenom
			r.Remitted, r.Paid[e.Tier] = r.Remitted.Add(e.Amount), r.Paid[e.Tier].Add(e.Amount)
		case EntryKind_ENTRY_KIND_EXCEPTION:
			r.OpenExceptions++
		case EntryKind_ENTRY_KIND_RESOLVED:
			if r.OpenExceptions == 0 {
				return bad("resolves nothing")
			}
			r.OpenExceptions--
		case EntryKind_ENTRY_KIND_ADJUSTED:
			ok, unit = in(ObligationState_OBLIGATION_STATE_FUNDED), t.Currency
			r.Adjusted = r.Adjusted.Add(e.Amount)
		case EntryKind_ENTRY_KIND_CLOSED:
			ok = in(ObligationState_OBLIGATION_STATE_FUNDED) && r.OpenExceptions == 0
			r.State = ObligationState_OBLIGATION_STATE_CLOSED
		case EntryKind_ENTRY_KIND_CANCELLED:
			ok = in(ObligationState_OBLIGATION_STATE_PROPOSED, ObligationState_OBLIGATION_STATE_APPROVED)
			r.State = ObligationState_OBLIGATION_STATE_CANCELLED
		case EntryKind_ENTRY_KIND_REVERSED:
			n, err := strconv.ParseUint(e.Reference, 10, 64)
			if err != nil || n == 0 || n >= e.Sequence || reversed[n] {
				return bad("does not name one earlier entry that still stands")
			}
			reversed[n] = true
			was := entries[n-1]
			switch was.Kind {
			case EntryKind_ENTRY_KIND_APPROVED:
				ok = in(ObligationState_OBLIGATION_STATE_APPROVED)
				r.State = ObligationState_OBLIGATION_STATE_PROPOSED
			case EntryKind_ENTRY_KIND_COLLECTED:
				ok, unit = e.Amount.Equal(was.Amount.Neg()) && e.SettlementAmount.Equal(was.SettlementAmount.Neg()), t.Currency
				r.Cleared, r.Collected = r.Cleared.Add(e.Amount), r.Collected.Add(e.SettlementAmount)
				r.State = ObligationState_OBLIGATION_STATE_FUNDED
			default:
				return bad("reverses an entry of a kind that cannot be reversed")
			}
		default:
			return bad("has an unknown kind")
		}
		if !ok {
			return bad("is not possible at this point")
		}
		if e.Unit != unit {
			return bad("has the wrong unit")
		}
		if unit == "" && !e.Amount.IsZero() || !e.SettlementAmount.IsZero() && e.Kind != EntryKind_ENTRY_KIND_COLLECTED && e.Kind != EntryKind_ENTRY_KIND_REVERSED {
			return bad("has an amount it should not have")
		}
	}
	return r, nil
}
