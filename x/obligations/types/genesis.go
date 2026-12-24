package types

import (
	"fmt"
	"strconv"
	"strings"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultGenesis is an empty module. Exception IDs start at 1.
func DefaultGenesis() *GenesisState {
	return &GenesisState{Params: DefaultParams(), NextExceptionId: 1}
}

// maxForeignID bounds IDs that other modules assigned under their own limits.
const maxForeignID = 256

func invalid(format string, args ...any) error {
	return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "obligations genesis: "+fmt.Sprintf(format, args...))
}

type entryKey struct {
	obligation string
	sequence   uint64
}

// Validate checks every record and that the records agree with each other:
// the journal gives every stored total, and every posting is an allocation
// of exactly one receipt or transfer. The keeper also checks commitments,
// which need the chain ID.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	obligations := make(map[string]Obligation, len(g.Obligations))
	for _, o := range g.Obligations {
		if _, _, err := pledgeway.ParseRef(o.Id, Ceilings().MaxIdLength); err != nil {
			return err
		}
		if _, ok := obligations[o.Id]; ok {
			return invalid("obligation %s appears twice", o.Id)
		}
		if err := o.Terms.Normalize().Validate(o.Id); err != nil {
			return errorsmod.Wrapf(err, "obligation %s", o.Id)
		}
		if _, err := pledgeway.Address("opened_by", o.OpenedBy); err != nil {
			return err
		}
		if o.Cleared.IsNil() || o.Collected.IsNil() || o.Remitted.IsNil() || o.Adjusted.IsNil() {
			return invalid("obligation %s has no totals", o.Id)
		}
		if o.OpenedHeight < 0 || o.ClosedHeight < 0 {
			return invalid("obligation %s has a negative height", o.Id)
		}
		obligations[o.Id] = o
	}
	journals := map[string][]JournalEntry{}
	for _, e := range g.Entries {
		if _, ok := obligations[e.Obligation]; !ok {
			return invalid("a journal entry is for the unknown obligation %.80q", e.Obligation)
		}
		journals[e.Obligation] = append(journals[e.Obligation], e)
	}
	paid := map[string]map[uint32]sdkmath.Int{}
	for _, p := range g.TierPayments {
		if p.Paid.IsNil() || !p.Paid.IsPositive() {
			return invalid("tier %d of %.80q has no payment", p.Tier, p.Obligation)
		}
		if paid[p.Obligation] == nil {
			paid[p.Obligation] = map[uint32]sdkmath.Int{}
		}
		if _, ok := paid[p.Obligation][p.Tier]; ok {
			return invalid("tier %d of %s appears twice", p.Tier, p.Obligation)
		}
		if o, ok := obligations[p.Obligation]; !ok || int(p.Tier) >= len(o.Terms.Waterfall) {
			return invalid("a payment is for the unknown tier %d of %.80q", p.Tier, p.Obligation)
		}
		paid[p.Obligation][p.Tier] = p.Paid
	}
	for _, o := range g.Obligations {
		if err := o.validateAgainst(journals[o.Id], paid[o.Id]); err != nil {
			return err
		}
	}
	if err := g.validateSources(journals); err != nil {
		return err
	}
	if err := g.validateExceptions(obligations); err != nil {
		return err
	}
	if err := g.validateSweeps(); err != nil {
		return err
	}
	return g.validateRest()
}

// validateSweeps checks that every posting which rests on a superseded source
// either has its exception or is still ahead of the source's sweep.
func (g GenesisState) validateSweeps() error {
	sweeps := make(map[string]Sweep, len(g.Sweeps))
	for _, s := range g.Sweeps {
		if _, ok := sweeps[s.Source]; ok {
			return invalid("the sweep of %.80q appears twice", s.Source)
		}
		switch s.Kind {
		case KindReceiptRevoked, KindReceiptCorrected, KindConversionRevoked, KindConversionCorrected:
		default:
			return invalid("the sweep of %.80q has the unknown kind %.80q", s.Source, s.Kind)
		}
		sweeps[s.Source] = s
	}
	type cause struct{ obligation, source string }
	raised := make(map[cause]bool, len(g.Exceptions))
	for _, e := range g.Exceptions {
		raised[cause{e.Obligation, e.Reference}] = true
	}
	superseded := 0
	for _, u := range g.SourceUses {
		s, sweeping := sweeps[u.Source]
		if !u.Superseded {
			continue
		}
		if sweeping {
			superseded++
		}
		for _, a := range u.Allocations {
			if a.ReversedBy == 0 && !raised[cause{a.Obligation, u.Source}] && (!sweeping || a.Obligation <= s.After) {
				return invalid("obligation %s has no exception for the superseded source %s", a.Obligation, u.Source)
			}
		}
	}
	if superseded != len(sweeps) {
		return invalid("a sweep is for a source that is not superseded")
	}
	return nil
}

// validateAgainst compares an obligation with what its journal adds up to.
func (o Obligation) validateAgainst(journal []JournalEntry, paid map[uint32]sdkmath.Int) error {
	if uint64(len(journal))+1 != o.NextEntry || len(journal) == 0 {
		return invalid("obligation %s has %d journal entries and expects entry %d next", o.Id, len(journal), o.NextEntry)
	}
	t, err := Fold(o.Terms, journal)
	if err != nil {
		return invalid("%v", err)
	}
	if t.State != o.State || t.OpenExceptions != o.OpenExceptions || !t.Cleared.Equal(o.Cleared) ||
		!t.Collected.Equal(o.Collected) || !t.Remitted.Equal(o.Remitted) || !t.Adjusted.Equal(o.Adjusted) {
		return invalid("the totals of obligation %s do not match its journal", o.Id)
	}
	for i, want := range t.Paid {
		if got, ok := paid[uint32(i)]; ok != want.IsPositive() || ok && !got.Equal(want) {
			return invalid("the payments of tier %d of %s do not match its journal", i, o.Id)
		}
	}
	if o.Cleared.IsNegative() || o.Cleared.GT(o.FaceToCollect()) || o.FaceToCollect().GT(MaxAmount) {
		return invalid("obligation %s has cleared more than its face", o.Id)
	}
	if approved := o.State != ObligationState_OBLIGATION_STATE_PROPOSED && o.State != ObligationState_OBLIGATION_STATE_CANCELLED; approved && o.Approval == "" ||
		o.State == ObligationState_OBLIGATION_STATE_PROPOSED && o.Approval != "" {
		return invalid("the approval of obligation %s does not fit its state", o.Id)
	}
	if n := o.ApprovalEntry; (n != 0) != (o.Approval != "") || n > uint64(len(journal)) ||
		n != 0 && (journal[n-1].Kind != EntryKind_ENTRY_KIND_APPROVED || journal[n-1].Reference != o.Approval) {
		return invalid("the approval of obligation %s is not entry %d", o.Id, n)
	}
	if t.Funded.IsPositive() != (o.Funding != nil) {
		return invalid("the funding of obligation %s does not fit its journal", o.Id)
	}
	if o.State == ObligationState_OBLIGATION_STATE_CLOSED {
		return o.Complete(t.Paid)
	}
	return nil
}

// Complete returns nil when nothing is left to collect or to pay. paid holds
// each tier's payments. A tier can have been paid more than it is due only
// after a reversal, which opens an exception of its own.
func (o Obligation) Complete(paid []sdkmath.Int) error {
	if left := o.FaceToCollect().Sub(o.Cleared); !left.IsZero() {
		return errorsmod.Wrapf(pledgeway.ErrState, "obligation %s still has %s %s to collect", o.Id, left, o.Terms.Currency)
	}
	for i, due := range Due(o.Terms.Waterfall, o.Collected) {
		if paid[i].LT(due) {
			return errorsmod.Wrapf(pledgeway.ErrState, "obligation %s still owes tier %d %s%s", o.Id, i, due.Sub(paid[i]), o.Terms.SettlementDenom)
		}
	}
	return nil
}

// validateSources checks that allocations and postings match one to one.
func (g GenesisState) validateSources(journals map[string][]JournalEntry) error {
	transfers := make(map[string]Transfer, len(g.Transfers))
	for _, t := range g.Transfers {
		if _, ok := transfers[t.Id]; ok || t.Id == "" {
			return invalid("transfer %.80q has no ID or appears twice", t.Id)
		}
		for _, a := range []struct{ field, address string }{
			{"payer", t.Payer}, {"beneficiary", t.Beneficiary}, {"servicer", t.Servicer},
		} {
			if _, err := pledgeway.Address(a.field, a.address); err != nil {
				return err
			}
		}
		if err := t.Amount.Validate(); err != nil {
			return invalid("transfer %s: %v", t.Id, err)
		}
		if err := ValidateAmount("transfer "+t.Id, t.Amount.Amount); err != nil {
			return err
		}
		transfers[t.Id] = t
	}
	uses := make(map[string]SourceUse, len(g.SourceUses))
	posted := map[entryKey]Allocation{}
	type support struct{ obligation, source string }
	supported, sources := map[support]bool{}, map[string]int{}
	entry := func(a Allocation) (JournalEntry, bool) {
		j := journals[a.Obligation]
		if a.Entry == 0 || a.Entry > uint64(len(j)) {
			return JournalEntry{}, false
		}
		return j[a.Entry-1], true
	}
	for _, u := range g.SourceUses {
		if _, ok := uses[u.Source]; ok || u.Source == "" {
			return invalid("source %.80q has no ID or appears twice", u.Source)
		}
		uses[u.Source] = u
		if err := u.validate(); err != nil {
			return err
		}
		t, isTransfer := transfers[u.Source]
		if isTransfer && (t.Amount.Denom != u.Unit || !t.Amount.Amount.Equal(u.Total)) {
			return invalid("source %s does not match its transfer", u.Source)
		}
		if !isTransfer && !attestation.IsAttestationID(u.Source) {
			return invalid("source %.80q is neither a transfer nor an attestation", u.Source)
		}
		for _, a := range u.Allocations {
			if key := (support{a.Obligation, u.Source}); !isTransfer && a.ReversedBy == 0 && !supported[key] {
				supported[key] = true
				if sources[a.Obligation]++; sources[a.Obligation] > MaxSources {
					return invalid("obligation %s rests on more than %d receipts and conversions", a.Obligation, MaxSources)
				}
			}
			e, ok := entry(a)
			if !ok {
				return invalid("an allocation of %s has no journal entry", u.Source)
			}
			if e.Reference != u.Source {
				continue // a conversion, checked below
			}
			kind := EntryKind_ENTRY_KIND_COLLECTED
			settled := a.SettlementAmount
			if isTransfer {
				kind = EntryKind_ENTRY_KIND_REMITTED
			} else if a.Conversion == "" {
				settled = a.Amount
			}
			key := entryKey{a.Obligation, a.Entry}
			if _, twice := posted[key]; twice || e.Kind != kind || e.Unit != u.Unit || e.Tier != a.Tier ||
				!e.Amount.Equal(a.Amount) || !e.SettlementAmount.Equal(settled) {
				return invalid("an allocation of %s does not match entry %d of %s", u.Source, a.Entry, a.Obligation)
			}
			posted[key] = a
		}
	}
	for id := range transfers {
		if _, ok := uses[id]; !ok {
			return invalid("transfer %s has no record of its use", id)
		}
	}
	converted := map[entryKey]bool{}
	for _, u := range g.SourceUses {
		for _, a := range u.Allocations {
			if e, _ := entry(a); e.Reference == u.Source {
				continue
			}
			key := entryKey{a.Obligation, a.Entry}
			p, ok := posted[key]
			if !ok || converted[key] || p.Conversion != u.Source || p.ReversedBy != a.ReversedBy || len(u.Allocations) != 1 ||
				!p.Amount.Equal(a.Amount) || !p.SettlementAmount.Equal(a.SettlementAmount) {
				return invalid("the conversion %s does not match entry %d of %s", u.Source, a.Entry, a.Obligation)
			}
			converted[key] = true
		}
	}
	for _, o := range g.Obligations {
		journal := journals[o.Id]
		for _, e := range journal {
			key := entryKey{o.Id, e.Sequence}
			switch e.Kind {
			case EntryKind_ENTRY_KIND_COLLECTED, EntryKind_ENTRY_KIND_REMITTED:
				p, ok := posted[key]
				if !ok || (p.Conversion != "") != converted[key] {
					return invalid("entry %d of %s has no matching allocation", e.Sequence, o.Id)
				}
				if by := p.ReversedBy; by != 0 && (by > uint64(len(journal)) || journal[by-1].Kind != EntryKind_ENTRY_KIND_REVERSED ||
					journal[by-1].Reference != Sequence(e.Sequence)) {
					return invalid("entry %d of %s is not reversed by entry %d", e.Sequence, o.Id, by)
				}
			case EntryKind_ENTRY_KIND_REVERSED:
				was, err := strconv.ParseUint(e.Reference, 10, 64)
				if err != nil {
					return invalid("entry %d of %s reverses nothing", e.Sequence, o.Id)
				}
				if p, ok := posted[entryKey{o.Id, was}]; ok && p.ReversedBy != e.Sequence {
					return invalid("the allocation of entry %d of %s should be marked reversed", was, o.Id)
				}
			}
		}
	}
	return nil
}

// validate checks one source on its own.
func (u SourceUse) validate() error {
	if err := ValidateAmount("the total of "+u.Source, u.Total); err != nil {
		return err
	}
	sum := sdkmath.ZeroInt()
	for _, a := range u.Allocations {
		if err := ValidateAmount("an allocation of "+u.Source, a.Amount); err != nil {
			return err
		}
		if a.SettlementAmount.IsNil() || a.SettlementAmount.IsNegative() || a.SettlementAmount.GT(MaxAmount) {
			return invalid("an allocation of %s has an invalid settlement amount", u.Source)
		}
		if a.ReversedBy == 0 {
			sum = sum.Add(a.Amount)
		}
	}
	if u.Allocated.IsNil() || !u.Allocated.Equal(sum) || sum.GT(u.Total) {
		return invalid("the allocations of %s add up to %s of %s", u.Source, sum, u.Total)
	}
	return nil
}

// Cause is what an obligation has at most one open exception for: an approval,
// a receipt, a conversion, a party's dispute, or overpaid tiers.
func (e Exception) Cause() string {
	if e.Kind == KindOverpaid {
		return KindOverpaid
	}
	return e.Reference
}

func (g GenesisState) validateExceptions(obligations map[string]Obligation) error {
	if g.NextExceptionId == 0 {
		return invalid("next_exception_id starts at 1")
	}
	last := uint64(0)
	open := map[string]uint32{}
	for _, e := range g.Exceptions {
		if e.Id <= last || e.Id >= g.NextExceptionId {
			return invalid("exception %d is out of order or out of range", e.Id)
		}
		last = e.Id
		if _, ok := obligations[e.Obligation]; !ok {
			return invalid("exception %d is for the unknown obligation %.80q", e.Id, e.Obligation)
		}
		if e.Reference == "" || strings.ContainsRune(e.Reference, 0) {
			return invalid("exception %d has no usable reference", e.Id)
		}
		switch e.Kind {
		case KindApprovalRevoked, KindReceiptRevoked, KindReceiptCorrected, KindConversionRevoked, KindConversionCorrected, KindDispute, KindOverpaid:
		default:
			return invalid("exception %d has the unknown kind %.80q", e.Id, e.Kind)
		}
		switch e.State {
		case ExceptionState_EXCEPTION_STATE_OPEN:
			open[e.Obligation]++
		case ExceptionState_EXCEPTION_STATE_RESOLVED:
		default:
			return invalid("exception %d has no state", e.Id)
		}
	}
	for id, o := range obligations {
		if open[id] != o.OpenExceptions {
			return invalid("obligation %s counts %d open exceptions and has %d", id, o.OpenExceptions, open[id])
		}
	}
	return nil
}

func (g GenesisState) validateRest() error {
	for _, r := range g.Operations {
		if _, err := pledgeway.Address("operation signer", r.Signer); err != nil {
			return err
		}
		if err := pledgeway.ValidateID(r.OperationId, pledgeway.MaxOperationIDLength); err != nil {
			return err
		}
		if len(r.Digest) != 32 || r.Height < 0 {
			return invalid("operation %s has an invalid digest or height", r.OperationId)
		}
	}
	seen := map[OpenFunding]bool{}
	for _, f := range g.OpenFundings {
		if _, _, err := pledgeway.ParseRef(f.Reservation, maxForeignID); err != nil {
			return err
		}
		if err := pledgeway.ValidateID(f.IntentId, maxForeignID); err != nil {
			return err
		}
		if seen[f] {
			return invalid("the funding of %s by %s appears twice", f.Reservation, f.IntentId)
		}
		seen[f] = true
	}
	return nil
}
