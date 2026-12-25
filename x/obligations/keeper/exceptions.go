package keeper

import (
	"errors"
	"fmt"
	"math"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	"github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// raise opens an exception and counts it. The caller saves o.
func (k *Keeper) raise(ctx sdk.Context, o *types.Obligation, e types.Exception) (uint64, error) {
	id, err := k.NextException.Next(ctx)
	if err != nil {
		return 0, err
	}
	e.Id, e.Obligation, e.State, e.OpenedHeight = id, o.Id, types.ExceptionState_EXCEPTION_STATE_OPEN, ctx.BlockHeight()
	if err := k.Exceptions.Set(ctx, id, e); err != nil {
		return 0, err
	}
	if err := k.index(ctx, e); err != nil {
		return 0, err
	}
	o.OpenExceptions++
	if _, err := k.post(ctx, o, types.JournalEntry{Kind: types.EntryKind_ENTRY_KIND_EXCEPTION, Reference: types.Sequence(id), Note: e.Kind}); err != nil {
		return 0, err
	}
	emit(ctx, types.EventExceptionOpened, o.Id, "", attribute(types.AttributeException, types.Sequence(id)),
		attribute(types.AttributeKind, e.Kind), attribute(types.AttributeSource, e.Reference), attribute(types.AttributeReason, e.Reason))
	return id, nil
}

func (k *Keeper) index(ctx sdk.Context, e types.Exception) error {
	if err := k.ExceptionsByObligation.Set(ctx, collections.Join(e.Obligation, e.Id)); err != nil {
		return err
	}
	return k.ExceptionsByCause.Set(ctx, collections.Join(e.Obligation, e.Cause()), e.Id)
}

// latest returns the last exception that an obligation had for a cause.
func (k *Keeper) latest(ctx sdk.Context, obligation, cause string) (e types.Exception, found bool, err error) {
	id, err := k.ExceptionsByCause.Get(ctx, collections.Join(obligation, cause))
	if errors.Is(err, collections.ErrNotFound) {
		return e, false, nil
	}
	if err != nil {
		return e, false, err
	}
	e, err = k.Exceptions.Get(ctx, id)
	return e, err == nil, err
}

// AttestationInvalidated reacts to evidence that stopped being reliable.
//
// An approval lost before funding returns the obligation to proposed, where
// it cannot be funded until the buyer approves again. After funding it opens
// an exception, because the payment has happened. A receipt or conversion is
// marked superseded, which stops new allocations. One exception on each
// obligation it supports follows, the first few here and the rest in later
// blocks: a receipt can support more obligations than one transaction could
// reach. One that would close before that gets its exception at that moment.
// The postings stay until the resolver reverses them.
//
// A closed obligation stays closed: its closing was right when it happened,
// and the open exception shows that it is in question. Reversing a
// collection is what reopens it.
func (k *Keeper) AttestationInvalidated(ctx sdk.Context, record attestation.Attestation, reason string) error {
	return atomically(ctx, func(ctx sdk.Context) error {
		if record.Statement.Schema == types.SchemaBuyerApproval {
			return k.approvalLost(ctx, record, reason)
		}
		return k.sourceLost(ctx, record, reason)
	})
}

func (k *Keeper) approvalLost(ctx sdk.Context, record attestation.Attestation, reason string) error {
	id := record.Statement.Subject
	o, err := k.Obligations.Get(ctx, keyOf(id))
	if errors.Is(err, collections.ErrNotFound) || err == nil && (o.Id != id || o.Approval != record.Id) {
		return nil
	}
	if err != nil {
		return err
	}
	switch o.State {
	case types.ObligationState_OBLIGATION_STATE_APPROVED:
		approved := o.ApprovalEntry
		o.State, o.Approval, o.ApprovalEntry = types.ObligationState_OBLIGATION_STATE_PROPOSED, "", 0
		if _, err := k.post(ctx, &o, types.JournalEntry{Kind: types.EntryKind_ENTRY_KIND_REVERSED, Reference: types.Sequence(approved), Note: reason}); err != nil {
			return err
		}
		emit(ctx, types.EventApprovalWithdrawn, o.Id, "", attribute(types.AttributeSource, record.Id), attribute(types.AttributeReason, reason))
	case types.ObligationState_OBLIGATION_STATE_FUNDED, types.ObligationState_OBLIGATION_STATE_CLOSED:
		if _, told, err := k.latest(ctx, o.Id, record.Id); err != nil || told {
			return err
		}
		if _, err := k.raise(ctx, &o, types.Exception{Kind: types.KindApprovalRevoked, Reference: record.Id, OpenedBy: attestation.ModuleName, Reason: reason}); err != nil {
			return err
		}
	default:
		return nil
	}
	return k.save(ctx, o)
}

func (k *Keeper) sourceLost(ctx sdk.Context, record attestation.Attestation, reason string) error {
	use, err := k.SourceUses.Get(ctx, record.Id)
	if errors.Is(err, collections.ErrNotFound) || err == nil && use.Superseded {
		return nil
	}
	if err != nil {
		return err
	}
	use.Superseded = true
	if err := k.SourceUses.Set(ctx, record.Id, use); err != nil {
		return err
	}
	emit(ctx, types.EventSourceSuperseded, record.Id, "", attribute(types.AttributeReason, reason))
	_, err = k.sweep(ctx, types.Sweep{Source: record.Id, Kind: lostKind(record, reason), Reason: reason}, types.SweepFirstPage)
	return err
}

// lostKind is the kind of exception for a receipt or conversion that became
// invalid.
func lostKind(record attestation.Attestation, reason string) string {
	conversion, corrected := record.Statement.Schema == types.SchemaConversion, reason == attestation.ReasonCorrected
	switch {
	case conversion && corrected:
		return types.KindConversionCorrected
	case conversion:
		return types.KindConversionRevoked
	case corrected:
		return types.KindReceiptCorrected
	}
	return types.KindReceiptRevoked
}

// sweep opens the exceptions of the next obligations that a superseded source
// supports, in ID order. It visits at most limit of them, saves where it got
// to, and returns how many it visited.
func (k *Keeper) sweep(ctx sdk.Context, s types.Sweep, limit int) (int, error) {
	for visited := range limit {
		id, err := k.nextObligation(ctx, s.Source, s.After)
		if err != nil {
			return visited, err
		}
		if id == "" {
			return visited, k.Sweeps.Remove(ctx, s.Source)
		}
		s.After = id
		due, err := k.exceptionDue(ctx, s.Source, id)
		if err != nil {
			return visited, err
		}
		if !due {
			continue
		}
		// The terms are not needed, and reading them would cost gas that
		// x/attestation limits.
		o, err := k.Obligations.Get(ctx, keyOf(id))
		if err != nil {
			return visited, err
		}
		if _, err := k.raise(ctx, &o, types.Exception{Kind: s.Kind, Reference: s.Source, OpenedBy: attestation.ModuleName, Reason: s.Reason}); err != nil {
			return visited, err
		}
		if err := k.save(ctx, o); err != nil {
			return visited, err
		}
	}
	return limit, k.Sweeps.Set(ctx, s.Source, s)
}

// nextObligation returns the first obligation after one that a source has an
// allocation to, or nothing.
func (k *Keeper) nextObligation(ctx sdk.Context, source, after string) (string, error) {
	// No journal is that long, so this is behind every allocation to after.
	from := collections.Join3(source, after, uint64(math.MaxUint64))
	it, err := k.Allocations.Iterate(ctx, new(collections.Range[allocationKey]).StartExclusive(from))
	if err != nil {
		return "", err
	}
	defer it.Close()
	if !it.Valid() {
		return "", nil
	}
	key, err := it.Key()
	if err != nil || key.K1() != source {
		return "", err
	}
	return key.K2(), nil
}

// exceptionDue reports whether a superseded source still supports an
// obligation that has had no exception for it.
func (k *Keeper) exceptionDue(ctx sdk.Context, source, obligation string) (bool, error) {
	if had, err := k.ExceptionsByCause.Has(ctx, collections.Join(obligation, source)); err != nil || had {
		return false, err
	}
	return k.Support.Has(ctx, collections.Join(obligation, source))
}

// unreported verifies the approval of a funded or closed obligation and every
// receipt and conversion that still supports it, and returns the exceptions it
// should have for them and has never had. Evidence that only expired was valid
// when it was used and needs none.
func (k *Keeper) unreported(ctx sdk.Context, o types.Obligation) (lost []types.Exception, err error) {
	if o.State != types.ObligationState_OBLIGATION_STATE_FUNDED && o.State != types.ObligationState_OBLIGATION_STATE_CLOSED {
		return nil, nil
	}
	check := func(id string) error {
		if had, err := k.ExceptionsByCause.Has(ctx, collections.Join(o.Id, id)); err != nil || had {
			return err
		}
		record, v, err := k.attestation.Verify(ctx, id)
		if err != nil || v.Valid || v.Reason == attestation.ReasonExpired {
			return err
		}
		kind := types.KindApprovalRevoked
		if id != o.Approval {
			kind = lostKind(record, v.Reason)
		}
		lost = append(lost, types.Exception{Kind: kind, Reference: id, OpenedBy: attestation.ModuleName, Reason: v.Reason})
		return nil
	}
	if err := check(o.Approval); err != nil {
		return nil, err
	}
	err = k.Support.Walk(ctx, collections.NewPrefixedPairRange[string, string](o.Id), func(key pairKey, _ uint64) (bool, error) {
		err := check(key.K2())
		return err != nil, err
	})
	return lost, err
}

// EndBlocker carries on with the sweeps of superseded sources. One that fails
// is logged and tried again in the next block. The obligations it has not
// reached cannot close meanwhile, so nothing is lost by not stopping the chain.
func (k *Keeper) EndBlocker(ctx sdk.Context) error {
	var sweeps []types.Sweep
	if err := k.Sweeps.Walk(ctx, nil, func(_ string, s types.Sweep) (bool, error) {
		sweeps = append(sweeps, s)
		return len(sweeps) == types.SweepBlockPage, nil
	}); err != nil {
		return err
	}
	left := types.SweepBlockPage
	for _, s := range sweeps {
		if left <= 0 {
			break
		}
		visited := 0
		if err := atomically(ctx, func(ctx sdk.Context) (err error) {
			visited, err = k.sweep(ctx, s, left)
			return err
		}); err != nil {
			ctx.Logger().Error("cannot open the exceptions of a superseded source", "module", types.ModuleName, "source", s.Source, "error", err)
		}
		left -= visited + 1
	}
	return nil
}

// dispute opens an exception for a party. A party has one open dispute at a
// time, so that nobody can bury an obligation in them. Sending the same one
// again returns it.
func (k *Keeper) dispute(ctx sdk.Context, msg *types.MsgDispute) (uint64, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return 0, err
	}
	o, err := k.GetObligation(ctx, msg.Obligation)
	if err != nil {
		return 0, err
	}
	switch msg.Signer {
	case o.Terms.Supplier, o.Terms.Funder, o.Terms.Servicer, o.Terms.Resolver:
	default:
		return 0, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s is not a party to obligation %s", msg.Signer, o.Id)
	}
	if err := checkText("reason", msg.Reason, params.MaxNoteLength); err != nil {
		return 0, err
	}
	if o.State == types.ObligationState_OBLIGATION_STATE_CLOSED || o.State == types.ObligationState_OBLIGATION_STATE_CANCELLED {
		return 0, errorsmod.Wrapf(pledgeway.ErrState, "obligation %s is %s", o.Id, stateName(o.State))
	}
	old, found, err := k.latest(ctx, o.Id, msg.Signer)
	if err != nil {
		return 0, err
	}
	if found && old.State == types.ExceptionState_EXCEPTION_STATE_OPEN {
		if old.Reason == msg.Reason {
			return old.Id, nil
		}
		return 0, errorsmod.Wrapf(pledgeway.ErrState, "%s already has dispute %d open", msg.Signer, old.Id)
	}
	id, err := k.raise(ctx, &o, types.Exception{Kind: types.KindDispute, Reference: msg.Signer, OpenedBy: msg.Signer, Reason: msg.Reason})
	if err != nil {
		return 0, err
	}
	return id, k.save(ctx, o)
}

// resolve settles an exception, and first reverses what it is about if the
// resolver says so.
func (k *Keeper) resolve(ctx sdk.Context, msg *types.MsgResolve) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	e, err := k.Exceptions.Get(ctx, msg.ExceptionId)
	if err != nil {
		return notFound(err, "exception", types.Sequence(msg.ExceptionId))
	}
	o, err := k.GetObligation(ctx, e.Obligation)
	if err != nil {
		return err
	}
	if msg.Resolver != o.Terms.Resolver {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s is not the resolver of obligation %s", msg.Resolver, o.Id)
	}
	if err := checkText("resolution", msg.Resolution, params.MaxNoteLength); err != nil {
		return err
	}
	if e.State != types.ExceptionState_EXCEPTION_STATE_OPEN {
		return errorsmod.Wrapf(pledgeway.ErrState, "exception %d is already resolved", e.Id)
	}
	if msg.ReverseCollection {
		if err := k.reverse(ctx, &o, e, msg); err != nil {
			return err
		}
	}
	e.State, e.ResolvedHeight, e.Resolution = types.ExceptionState_EXCEPTION_STATE_RESOLVED, ctx.BlockHeight(), msg.Resolution
	if err := k.Exceptions.Set(ctx, e.Id, e); err != nil {
		return err
	}
	o.OpenExceptions--
	if _, err := k.post(ctx, &o, types.JournalEntry{Kind: types.EntryKind_ENTRY_KIND_RESOLVED, Reference: types.Sequence(e.Id), Party: msg.Resolver, Note: msg.Resolution}); err != nil {
		return err
	}
	emit(ctx, types.EventExceptionResolved, o.Id, msg.OperationId, attribute(types.AttributeException, types.Sequence(e.Id)), attribute(types.AttributeKind, e.Kind))
	if err := k.save(ctx, o); err != nil {
		return err
	}
	_, err = k.closeIfComplete(ctx, o.Id, msg.OperationId)
	return err
}

// reverse takes back every posting to o that still rests on the exception's
// receipt or conversion. The original entries stay.
//
// Tiers may already have been paid out of what is taken back. Those transfers
// cannot be undone here, so an overpaid exception is opened, which shows
// the amounts and blocks closing. No more can be remitted to such a tier until new
// collections cover what it has. The resolver settles the exception when that
// has happened or when the parties accept the overpayment.
func (k *Keeper) reverse(ctx sdk.Context, o *types.Obligation, e types.Exception, msg *types.MsgResolve) error {
	switch e.Kind {
	case types.KindReceiptRevoked, types.KindReceiptCorrected, types.KindConversionRevoked, types.KindConversionCorrected:
	default:
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "exception %d (%s) is not about a collection", e.Id, e.Kind)
	}
	posted, err := k.allocations(ctx, e.Reference, o.Id)
	if err != nil {
		return err
	}
	last := uint64(0)
	for _, a := range posted {
		if a.ReversedBy != 0 {
			continue
		}
		if last, err = k.reverseEntry(ctx, o, a.Entry, e.Id, msg.OperationId); err != nil {
			return err
		}
	}
	if last == 0 {
		return errorsmod.Wrapf(pledgeway.ErrState, "nothing of %s is left to reverse on %s", e.Reference, o.Id)
	}
	if o.State == types.ObligationState_OBLIGATION_STATE_CLOSED {
		o.State, o.ClosedHeight = types.ObligationState_OBLIGATION_STATE_FUNDED, 0
		emit(ctx, types.EventReopened, o.Id, msg.OperationId)
	}

	paid, err := k.paid(ctx, *o)
	if err != nil {
		return err
	}
	over := ""
	for i, due := range types.Due(o.Terms.Waterfall, o.Collected) {
		if paid[i].GT(due) {
			over += fmt.Sprintf("tier %d was paid %s and is due %s; ", i, paid[i], due)
		}
	}
	if over == "" {
		return nil
	}
	if old, found, err := k.latest(ctx, o.Id, types.KindOverpaid); err != nil || found && old.State == types.ExceptionState_EXCEPTION_STATE_OPEN {
		return err
	}
	_, err = k.raise(ctx, o, types.Exception{Kind: types.KindOverpaid, Reference: types.Sequence(last), OpenedBy: msg.Resolver, Reason: over[:len(over)-2]})
	return err
}

// reverseEntry posts the opposite of one collection and marks its allocation,
// and its conversion's if it had one, as reversed.
func (k *Keeper) reverseEntry(ctx sdk.Context, o *types.Obligation, sequence, exception uint64, operation string) (uint64, error) {
	was, err := k.Entries.Get(ctx, collections.Join(o.Id, sequence))
	if err != nil {
		return 0, err
	}
	by, err := k.post(ctx, o, types.JournalEntry{
		Kind: types.EntryKind_ENTRY_KIND_REVERSED, Unit: was.Unit, Amount: was.Amount.Neg(), SettlementAmount: was.SettlementAmount.Neg(),
		Reference: types.Sequence(sequence), Note: "exception " + types.Sequence(exception),
	})
	if err != nil {
		return 0, err
	}
	o.Cleared, o.Collected = o.Cleared.Sub(was.Amount), o.Collected.Sub(was.SettlementAmount)
	conversion, err := k.markReversed(ctx, was.Reference, o.Id, sequence, by)
	if err == nil && conversion != "" {
		_, err = k.markReversed(ctx, conversion, o.Id, sequence, by)
	}
	emit(ctx, types.EventCollectionReversed, o.Id, operation, attribute(types.AttributeSource, was.Reference),
		attribute(types.AttributeAmount, was.Amount.String()), attribute(types.AttributeUnit, was.Unit))
	return by, err
}

func (k *Keeper) markReversed(ctx sdk.Context, source, obligation string, sequence, by uint64) (conversion string, err error) {
	use, err := k.source(ctx, source)
	if err != nil {
		return "", err
	}
	key := collections.Join3(source, obligation, sequence)
	a, err := k.Allocations.Get(ctx, key)
	if err != nil {
		return "", err
	}
	a.ReversedBy, use.Allocated = by, use.Allocated.Sub(a.Amount)
	if err := k.Allocations.Set(ctx, key, a); err != nil {
		return "", err
	}
	if err := k.unsupport(ctx, obligation, source); err != nil {
		return "", err
	}
	return a.Conversion, k.SourceUses.Set(ctx, source, use)
}

// adjust changes what is still to collect. It never closes the obligation:
// that takes MsgClose, so a write-off is not mistaken for a repayment.
func (k *Keeper) adjust(ctx sdk.Context, msg *types.MsgAdjust) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	o, err := k.GetObligation(ctx, msg.Obligation)
	if err != nil {
		return err
	}
	if msg.Resolver != o.Terms.Resolver {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s is not the resolver of obligation %s", msg.Resolver, o.Id)
	}
	if err := types.ValidateAmount("the size of the adjustment", abs(msg.Amount)); err != nil {
		return err
	}
	if msg.Kind != types.AdjustCreditNote && msg.Kind != types.AdjustCharge && msg.Kind != types.AdjustWriteOff {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "kind must be %s, %s or %s", types.AdjustCreditNote, types.AdjustCharge, types.AdjustWriteOff)
	}
	if err := checkText("reason", msg.Reason, params.MaxNoteLength); err != nil {
		return err
	}
	if o.State != types.ObligationState_OBLIGATION_STATE_FUNDED {
		return errorsmod.Wrapf(pledgeway.ErrState, "obligation %s is %s", o.Id, stateName(o.State))
	}
	o.Adjusted = o.Adjusted.Add(msg.Amount)
	if o.FaceToCollect().LT(o.Cleared) || o.FaceToCollect().GT(types.MaxAmount) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "obligation %s has cleared %s, so its face cannot become %s", o.Id, o.Cleared, o.FaceToCollect())
	}
	if _, err := k.post(ctx, &o, types.JournalEntry{
		Kind: types.EntryKind_ENTRY_KIND_ADJUSTED, Unit: o.Terms.Currency, Amount: msg.Amount, Reference: msg.Kind, Party: msg.Resolver, Note: msg.Reason,
	}); err != nil {
		return err
	}
	emit(ctx, types.EventAdjusted, o.Id, msg.OperationId, attribute(types.AttributeKind, msg.Kind),
		attribute(types.AttributeAmount, msg.Amount.String()), attribute(types.AttributeUnit, o.Terms.Currency))
	return k.save(ctx, o)
}

func abs(i sdkmath.Int) sdkmath.Int {
	if i.IsNil() {
		return i
	}
	return i.Abs()
}
