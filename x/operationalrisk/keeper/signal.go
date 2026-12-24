package keeper

import (
	"bytes"
	"errors"
	"slices"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// streamName separates a signal's streams. A new producer, source or schema
// starts a new one, so that it does not inherit the old one's revision.
func streamName(signal string, stream uint64) string {
	return signal + "/" + strconv.FormatUint(stream, 10)
}

// latest returns the newest record of a signal's current stream.
func (k *Keeper) latest(ctx sdk.Context, scope string, s types.Signal) (types.SignalRecord, bool, error) {
	name := streamName(s.Name, s.Stream)
	stream, found, err := lookup(ctx, k.Streams, collections.Join(scope, name))
	if err != nil || !found {
		return types.SignalRecord{}, false, err
	}
	r, err := k.Records.Get(ctx, collections.Join3(scope, name, stream.Revision))
	return r, err == nil, err
}

// observe records one observation and the trips that follow from it. It moves
// no money, so the trips stay however the effects they stop turn out.
//
// Two different observations of the current revision are both recorded and
// make the revision unusable. That is a success, since an error would erase
// the evidence. Triggers judge the second one too, so that the scope ends up
// the same whichever came first.
func (k *Keeper) observe(ctx sdk.Context, producer, scope string, o types.Observation) (types.SignalOutcome, []uint64, error) {
	fail := func(err error) (types.SignalOutcome, []uint64, error) { return 0, nil, err }
	if err := o.Validate(); err != nil {
		return fail(err)
	}
	l, err := k.load(ctx, scope)
	if err != nil {
		return fail(err)
	}
	s, ok := l.v.Signal(o.Signal)
	switch {
	case !ok:
		return fail(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "scope %s has no signal %s", scope, o.Signal))
	case producer != s.Producer:
		return fail(errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not produce signal %s", producer, s.Name))
	case o.SchemaVersion != s.SchemaVersion || o.Unit != s.Unit:
		return fail(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "signal %s has schema version %d in %s", s.Name, s.SchemaVersion, s.Unit))
	case o.ObservedUnixTime > ctx.BlockTime().Unix()+int64(s.MaxFutureSkewSeconds):
		return fail(errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "signal %s was observed too far in the future", s.Name))
	}
	digest, err := o.Digest(l.ChainId, l.Id, s.Stream)
	if err != nil {
		return fail(err)
	}
	name := streamName(s.Name, s.Stream)
	stream, found, err := lookup(ctx, k.Streams, collections.Join(l.Id, name))
	if err != nil {
		return fail(err)
	}
	if !found {
		stream = types.Stream{Scope: l.Id, Signal: s.Name, Stream: s.Stream}
	}

	outcome := types.SignalOutcome_SIGNAL_OUTCOME_ACCEPTED
	key := collections.Join3(l.Id, name, o.Revision)
	record := types.SignalRecord{
		Scope: l.Id, Stream: s.Stream, Observation: o, Producer: producer, Source: s.Source,
		AcceptedHeight: ctx.BlockHeight(), Digests: [][]byte{digest},
	}
	if found && o.Revision <= stream.Revision {
		old, known, err := lookup(ctx, k.Records, key)
		if err != nil {
			return fail(err)
		}
		if known && slices.ContainsFunc(old.Digests, func(d []byte) bool { return bytes.Equal(d, digest) }) {
			return types.SignalOutcome_SIGNAL_OUTCOME_REPLAYED, nil, nil
		}
		if o.Revision < stream.Revision {
			return fail(errorsmod.Wrapf(pledgeway.ErrState, "signal %s is already at revision %d", s.Name, stream.Revision))
		}
		if len(old.Digests) >= types.MaxConflicts {
			return fail(errorsmod.Wrapf(pledgeway.ErrLimit, "revision %d of signal %s already has %d different observations", o.Revision, s.Name, len(old.Digests)))
		}
		outcome, record = types.SignalOutcome_SIGNAL_OUTCOME_CONFLICT, old
		record.Digests = slices.SortedFunc(slices.Values(append(slices.Clone(old.Digests), digest)), bytes.Compare)
	}
	if err := k.Records.Set(ctx, key, record); err != nil {
		return fail(err)
	}

	var incidents []uint64
	if outcome == types.SignalOutcome_SIGNAL_OUTCOME_CONFLICT {
		emit(ctx, eventSignalConflictRecorded, l, attr("signal", s.Name), number("revision", o.Revision), hash("digest", digest))
		id, err := k.tripConflict(ctx, l, s, record, o)
		if err != nil {
			return fail(err)
		}
		if id != 0 {
			incidents = append(incidents, id)
		}
	} else {
		stream.Revision = o.Revision
		stream.Retained++
		if err := k.prune(ctx, &stream, s.History); err != nil {
			return fail(err)
		}
		if err := k.Streams.Set(ctx, collections.Join(l.Id, name), stream); err != nil {
			return fail(err)
		}
		emit(ctx, eventSignalAccepted, l, attr("signal", s.Name), number("revision", o.Revision), attr("value", o.Value.String()), hash("digest", digest))
	}
	tripped, err := k.tripReached(ctx, l, producer, &o)
	return outcome, append(incidents, tripped...), err
}

// prune drops the oldest records of a stream.
func (k *Keeper) prune(ctx sdk.Context, stream *types.Stream, history uint32) error {
	if stream.Retained <= history {
		return nil
	}
	it, err := k.Records.Iterate(ctx, collections.NewSuperPrefixedTripleRange[string, string, uint64](stream.Scope, streamName(stream.Signal, stream.Stream)))
	if err != nil {
		return err
	}
	var old []recordKey
	for ; it.Valid() && uint32(len(old)) < stream.Retained-history; it.Next() {
		key, err := it.Key()
		if err != nil {
			return errors.Join(err, it.Close())
		}
		old = append(old, key)
	}
	if err := it.Close(); err != nil {
		return err
	}
	for _, key := range old {
		if err := k.Records.Remove(ctx, key); err != nil {
			return err
		}
	}
	stream.Retained = history
	return nil
}

// repeated returns the newest active trip that match accepts, for a trip that
// adds nothing to it. While a recovery is open there is none: that recovery
// did not know of the new trip, so it has to be recorded and end it.
func (k *Keeper) repeated(ctx sdk.Context, l *live, match func(types.Incident) bool) (uint64, error) {
	if l.PendingRecovery != 0 {
		return 0, nil
	}
	return k.newest(ctx, l, match)
}

// newest returns the newest active trip that match accepts, or zero.
func (k *Keeper) newest(ctx sdk.Context, l *live, match func(types.Incident) bool) (uint64, error) {
	incidents, err := k.active(ctx, l)
	if err != nil {
		return 0, err
	}
	for _, i := range slices.Backward(incidents) {
		if match(i) {
			return i.Id, nil
		}
	}
	return 0, nil
}

// tripConflict applies a signal's conflict rule once until it is cleared or a
// recovery is requested.
func (k *Keeper) tripConflict(ctx sdk.Context, l *live, s types.Signal, record types.SignalRecord, o types.Observation) (uint64, error) {
	old, err := k.repeated(ctx, l, func(i types.Incident) bool {
		return i.Kind == types.IncidentKind_INCIDENT_KIND_CONFLICT && i.Signal == s.Name
	})
	if err != nil || old != 0 {
		return 0, err
	}
	return k.trip(ctx, l, types.Incident{
		Kind: types.IncidentKind_INCIDENT_KIND_CONFLICT, Signal: s.Name, TargetState: s.ConflictState,
		Evidence: []types.Observation{record.Observation, o}, Measured: sdkmath.ZeroInt(), Initiator: record.Producer,
	})
}

// tripReached records a trip for every trigger whose bound is reached and that
// has no active trip. With an observation, only its triggers are judged, and
// they judge it even if its revision is in conflict. It is new evidence, so it
// also ends an open recovery of a trigger that is tripped already.
func (k *Keeper) tripReached(ctx sdk.Context, l *live, initiator string, o *types.Observation) ([]uint64, error) {
	views, err := k.views(ctx, l)
	if err != nil {
		return nil, err
	}
	if o != nil {
		s, _ := l.v.Signal(o.Signal)
		views[o.Signal] = newView(ctx, s, *o)
	}
	var ids []uint64
	for _, t := range l.v.Triggers {
		if o != nil && t.Signal != o.Signal && t.Reference != o.Signal {
			continue
		}
		f, err := k.evaluate(ctx, l, t, views)
		if err != nil {
			return nil, err
		}
		if !f.reached {
			continue
		}
		id, recorded, err := k.tripTrigger(ctx, l, t, f, o != nil, initiator, "")
		if err != nil {
			return nil, err
		}
		if recorded {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// tripTrigger records a trigger's trip, or returns the active one. renewed
// means that something new reached the bound, as the mark of a budget trigger
// does too. Without it an open recovery is left alone, because it was
// requested with the active trip in view.
func (k *Keeper) tripTrigger(ctx sdk.Context, l *live, t types.Trigger, f finding, renewed bool, initiator, reason string) (uint64, bool, error) {
	mark := collections.Join(l.Id, t.Id)
	marked, err := k.Reached.Has(ctx, mark)
	if err != nil {
		return 0, false, err
	}
	if err := k.Reached.Remove(ctx, mark); err != nil {
		return 0, false, err
	}
	find := k.newest
	if renewed || marked {
		find = k.repeated
	}
	old, err := find(ctx, l, func(i types.Incident) bool {
		return i.Kind == types.IncidentKind_INCIDENT_KIND_TRIGGER && i.Trigger == t.Id
	})
	if err != nil || old != 0 {
		return old, false, err
	}
	id, err := k.trip(ctx, l, types.Incident{
		Kind: types.IncidentKind_INCIDENT_KIND_TRIGGER, Trigger: t.Id, Signal: t.Signal, TargetState: t.TargetState,
		Evidence: f.evidence, Measured: f.measured, Initiator: initiator, Reason: reason,
	})
	return id, err == nil, err
}

// trip records an incident. It moves the scope only to a more restrictive
// state and ends any open recovery request, which did not know of it.
func (k *Keeper) trip(ctx sdk.Context, l *live, i types.Incident) (uint64, error) {
	id, err := next(ctx, k.NextIncident)
	if err != nil {
		return 0, err
	}
	i.Id, i.Scope, i.PriorState, i.Height, i.ScopeVersion = id, l.Id, l.State, ctx.BlockHeight(), l.Version
	if err := k.Incidents.Set(ctx, id, i); err != nil {
		return 0, err
	}
	if err := k.ScopeIncidents.Set(ctx, collections.Join(l.Id, id)); err != nil {
		return 0, err
	}
	if l.PendingRecovery != 0 {
		if err := k.closeRecovery(ctx, l, types.RecoveryState_RECOVERY_STATE_CANCELLED, "", "new_trip"); err != nil {
			return 0, err
		}
	}
	if i.TargetState > l.State {
		l.State, l.StateHeight = i.TargetState, ctx.BlockHeight()
	}
	l.ActiveIncidents = append(slices.Clone(l.ActiveIncidents), id)
	l.LastIncident, l.LastTripHeight = id, ctx.BlockHeight()
	if err := k.save(ctx, l); err != nil {
		return 0, err
	}
	emit(ctx, eventScopeTripped, l,
		number("incident_id", id), attr("trigger", subject(i)),
		attr("prior_state", i.PriorState.String()), attr("target_state", i.TargetState.String()), attr("state", l.State.String()),
		attr("initiator", i.Initiator), attr("reason", i.Reason))
	return id, nil
}

// Trip restricts a scope for its guardian, or for anyone when a registered
// trigger is reached. The same trip again returns the active one, unless a
// recovery is open. Then it is a new trip and ends the recovery.
func (k *Keeper) Trip(ctx sdk.Context, msg *types.MsgTrip) (id uint64, recorded bool, err error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return 0, false, err
	}
	if err := params.CheckReason(msg.Reason); err != nil {
		return 0, false, err
	}
	l, err := k.load(ctx, msg.Scope)
	if err != nil {
		return 0, false, err
	}
	if msg.Trigger == "" {
		return k.tripGuardian(ctx, l, msg)
	}
	t, ok := l.v.Trigger(msg.Trigger)
	if !ok {
		return 0, false, errorsmod.Wrapf(pledgeway.ErrNotFound, "trigger %.80q of scope %s", msg.Trigger, l.Id)
	}
	if msg.TargetState != types.State_STATE_UNSPECIFIED && msg.TargetState != t.TargetState {
		return 0, false, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "trigger %s trips to %s", t.Id, t.TargetState)
	}
	views, err := k.views(ctx, l)
	if err != nil {
		return 0, false, err
	}
	f, err := k.evaluate(ctx, l, t, views)
	if err != nil {
		return 0, false, err
	}
	if incidents, err := k.active(ctx, l); err != nil {
		return 0, false, err
	} else if !f.reached && (l.PendingRecovery != 0 || !tripped(incidents, t.Id)) {
		return 0, false, errorsmod.Wrapf(pledgeway.ErrState, "trigger %s has not reached its bound", t.Id)
	}
	return k.tripTrigger(ctx, l, t, f, true, msg.Signer, msg.Reason)
}

func (k *Keeper) tripGuardian(ctx sdk.Context, l *live, msg *types.MsgTrip) (uint64, bool, error) {
	if msg.Signer != l.v.Recovery.Guardian {
		return 0, false, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only the guardian of %s can trip it without a trigger", l.Id)
	}
	if msg.TargetState <= types.State_STATE_NORMAL || msg.TargetState > types.State_STATE_HALTED {
		return 0, false, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a trip needs a restrictive target_state")
	}
	// During a recovery a lesser trip still ends it. The scope stays as it is.
	if msg.TargetState < l.State && l.PendingRecovery == 0 {
		return 0, false, errorsmod.Wrapf(pledgeway.ErrState, "scope %s is in %s, and a trip can only restrict it further", l.Id, l.State)
	}
	old, err := k.repeated(ctx, l, func(i types.Incident) bool {
		return i.Kind == types.IncidentKind_INCIDENT_KIND_GUARDIAN && i.TargetState >= msg.TargetState
	})
	if err != nil || old != 0 {
		return old, false, err
	}
	id, err := k.trip(ctx, l, types.Incident{
		Kind: types.IncidentKind_INCIDENT_KIND_GUARDIAN, TargetState: msg.TargetState,
		Measured: sdkmath.ZeroInt(), Initiator: msg.Signer, Reason: msg.Reason,
	})
	return id, err == nil, err
}
