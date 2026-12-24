package keeper

import (
	"bytes"
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// reconcile records a snapshot the application reconciled. It counts for a
// recovery only while no trip and no other snapshot follow it.
func (k *Keeper) reconcile(ctx sdk.Context, reconciler, scope string, commitment []byte, snapshotHeight int64, open uint64) error {
	if err := types.CheckCommitment(commitment); err != nil {
		return err
	}
	l, err := k.load(ctx, scope)
	if err != nil {
		return err
	}
	if reconciler != l.v.Recovery.Reconciler {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not reconcile scope %s", reconciler, l.Id)
	}
	if snapshotHeight > ctx.BlockHeight() || snapshotHeight < l.LastTripHeight {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "the snapshot must be from height %d, the last trip, up to now", l.LastTripHeight)
	}
	if open != l.OpenReservations {
		return errorsmod.Wrapf(pledgeway.ErrState, "scope %s has %d operations without an outcome, and the snapshot lists %d", l.Id, l.OpenReservations, open)
	}
	r := types.Reconciliation{
		Scope: l.Id, Commitment: commitment, SnapshotHeight: snapshotHeight, OpenReservations: open,
		LastIncident: l.LastIncident, RecordedHeight: ctx.BlockHeight(),
	}
	if err := k.Reconciliations.Set(ctx, l.Id, r); err != nil {
		return err
	}
	emit(ctx, eventScopeReconciled, l, hash("commitment", commitment), number("snapshot_height", snapshotHeight), number("open_reservations", open))
	return nil
}

// reconciled returns the current reconciliation if it is the named one and
// covers the last trip.
func (k *Keeper) reconciled(ctx sdk.Context, l *live, snapshot []byte) (types.Reconciliation, error) {
	r, found, err := lookup(ctx, k.Reconciliations, l.Id)
	if err != nil {
		return r, err
	}
	if !found || r.LastIncident != l.LastIncident {
		return r, errorsmod.Wrapf(pledgeway.ErrState, "scope %s has not been reconciled since its last trip", l.Id)
	}
	if !bytes.Equal(r.Commitment, snapshot) {
		return r, errorsmod.Wrapf(pledgeway.ErrState, "the reconciled snapshot of scope %s is a different one", l.Id)
	}
	return r, nil
}

// RequestRecovery starts the relaxation delay. The scope stays as it is.
func (k *Keeper) RequestRecovery(ctx sdk.Context, msg *types.MsgRequestRecovery) (types.Recovery, error) {
	fail := func(err error) (types.Recovery, error) { return types.Recovery{}, err }
	params, err := k.Params.Get(ctx)
	if err != nil {
		return fail(err)
	}
	if err := params.CheckReason(msg.Reason); err != nil {
		return fail(err)
	}
	l, err := k.load(ctx, msg.Scope)
	if err != nil {
		return fail(err)
	}
	rule := l.v.Recovery
	switch {
	case msg.Requester != rule.Requester:
		return fail(errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q is not the recovery requester of %s", msg.Requester, l.Id))
	case l.PendingRecovery != 0:
		return fail(errorsmod.Wrapf(pledgeway.ErrState, "recovery %d of %s is still open", l.PendingRecovery, l.Id))
	case msg.TargetState < types.State_STATE_NORMAL || msg.TargetState >= l.State:
		return fail(errorsmod.Wrapf(pledgeway.ErrState, "scope %s is in %s, and a recovery needs a less restrictive target_state", l.Id, l.State))
	}
	snapshot, err := k.reconciled(ctx, l, msg.Snapshot)
	if err != nil {
		return fail(err)
	}
	now := ctx.BlockHeight()
	r := types.Recovery{
		Scope: l.Id, FromState: l.State, TargetState: msg.TargetState, Requester: msg.Requester,
		Snapshot: snapshot.Commitment, SnapshotHeight: snapshot.SnapshotHeight, Reason: msg.Reason,
		RequestedHeight: now, ProposedHeight: msg.ProposedHeight,
		EarliestHeight: max(msg.ProposedHeight, now+int64(rule.DelayBlocks)), ExpiryHeight: now + int64(rule.ExpiryBlocks),
		ScopeVersion: l.Version, State: types.RecoveryState_RECOVERY_STATE_PENDING,
	}
	if msg.ProposedHeight < 0 || r.EarliestHeight >= r.ExpiryHeight {
		return fail(errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "proposed_height must be below %d, where the request lapses", r.ExpiryHeight))
	}
	for _, s := range l.v.Signals {
		record, found, err := k.latest(ctx, l.Id, s)
		if err != nil {
			return fail(err)
		}
		if found {
			r.Signals = append(r.Signals, types.SignalRef{Signal: s.Name, Revision: record.Observation.Revision, Digest: record.Digests[0]})
		}
	}
	if r.Id, err = next(ctx, k.NextRecovery); err != nil {
		return fail(err)
	}
	if err := k.Recoveries.Set(ctx, r.Id, r); err != nil {
		return fail(err)
	}
	l.PendingRecovery = r.Id
	if err := k.save(ctx, l); err != nil {
		return fail(err)
	}
	if err := k.schedule(ctx, r.ExpiryHeight, l.Id); err != nil {
		return fail(err)
	}
	emit(ctx, eventRecoveryRequested, l, number("recovery_id", r.Id), attr("requester", r.Requester),
		attr("target_state", r.TargetState.String()), number("earliest_height", r.EarliestHeight), number("expiry_height", r.ExpiryHeight),
		hash("snapshot", r.Snapshot), attr("reason", r.Reason))
	return r, nil
}

// pendingRecovery returns an open request and its scope.
func (k *Keeper) pendingRecovery(ctx sdk.Context, id uint64) (*live, types.Recovery, error) {
	r, err := k.Recoveries.Get(ctx, id)
	if err != nil {
		return nil, r, notFound(err, "recovery %d", id)
	}
	l, err := k.load(ctx, r.Scope)
	if err != nil {
		return nil, r, err
	}
	if l.PendingRecovery != id {
		return nil, r, errorsmod.Wrapf(pledgeway.ErrState, "recovery %d is no longer open", id)
	}
	r, err = k.Recoveries.Get(ctx, id)
	return l, r, err
}

// ApproveRecovery adds a member's approval under the current version.
func (k *Keeper) ApproveRecovery(ctx sdk.Context, msg *types.MsgApproveRecovery) (uint32, error) {
	l, r, err := k.pendingRecovery(ctx, msg.RecoveryId)
	if err != nil {
		return 0, err
	}
	if !l.v.Recovery.IsAuthority(msg.Signer) || msg.Signer == r.Requester {
		return 0, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q may not approve a recovery of %s", msg.Signer, l.Id)
	}
	if msg.TargetState != r.TargetState || msg.ScopeVersion != l.Version {
		return 0, errorsmod.Wrapf(pledgeway.ErrConflict, "recovery %d is to %s under version %d", r.Id, r.TargetState, l.Version)
	}
	if !slices.ContainsFunc(r.Approvals, func(a types.Approval) bool { return a.Member == msg.Signer && a.ScopeVersion == l.Version }) {
		// An approval under an old version is worthless, so it is replaced.
		r.Approvals = slices.DeleteFunc(slices.Clone(r.Approvals), func(a types.Approval) bool { return a.Member == msg.Signer })
		r.Approvals = append(r.Approvals, types.Approval{Member: msg.Signer, ScopeVersion: l.Version})
		if err := k.Recoveries.Set(ctx, r.Id, r); err != nil {
			return 0, err
		}
		emit(ctx, eventRecoveryApproved, l, number("recovery_id", r.Id), attr("member", msg.Signer), attr("target_state", r.TargetState.String()))
	}
	return approvals(l, r), nil
}

// approvals counts those that the current members gave under the current
// version. The requester's own never counts.
func approvals(l *live, r types.Recovery) uint32 {
	var n uint32
	for _, a := range r.Approvals {
		if a.ScopeVersion == l.Version && a.Member != r.Requester && l.v.Recovery.IsAuthority(a.Member) {
			n++
		}
	}
	return n
}

// FinalizeRecovery relaxes the scope. The caller chooses nothing: every
// condition is checked again here, under the current rules.
func (k *Keeper) FinalizeRecovery(ctx sdk.Context, id uint64) error {
	l, r, err := k.pendingRecovery(ctx, id)
	if err != nil {
		return err
	}
	rule, now := l.v.Recovery, ctx.BlockHeight()
	// A version that came later may have a longer delay.
	earliest := max(r.EarliestHeight, r.RequestedHeight+int64(rule.DelayBlocks), l.LastTripHeight+int64(rule.MinBlocksSinceTrip))
	if now < earliest {
		return errorsmod.Wrapf(pledgeway.ErrState, "recovery %d cannot be finalized before height %d", r.Id, earliest)
	}
	if n := approvals(l, r); n < rule.Threshold {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "recovery %d has %d of %d approvals under version %d", r.Id, n, rule.Threshold, l.Version)
	}
	if _, err := k.reconciled(ctx, l, r.Snapshot); err != nil {
		return err
	}
	incidents, err := k.active(ctx, l)
	if err != nil {
		return err
	}
	if err := k.cleared(ctx, l, incidents, r.TargetState); err != nil {
		return err
	}

	l.ActiveIncidents = nil
	for _, i := range incidents {
		if i.TargetState <= r.TargetState {
			l.ActiveIncidents = append(l.ActiveIncidents, i.Id)
			continue
		}
		i.ClearedHeight, i.Recovery = now, r.Id
		if err := k.Incidents.Set(ctx, i.Id, i); err != nil {
			return err
		}
	}
	prior := l.State
	l.State, l.StateHeight = r.TargetState, now
	if err := k.closeRecovery(ctx, l, types.RecoveryState_RECOVERY_STATE_FINALIZED, "", ""); err != nil {
		return err
	}
	emit(ctx, eventScopeRecovered, l, number("recovery_id", r.Id), attr("prior_state", prior.String()), attr("state", l.State.String()))
	// A looser version may have waited for this.
	return k.schedule(ctx, now+1, l.Id)
}

// cleared checks that nothing still calls for a state above target: every
// required signal is fresh, every trip above target meets its clearance bound,
// and no other trigger is reached.
func (k *Keeper) cleared(ctx sdk.Context, l *live, incidents []types.Incident, target types.State) error {
	views, err := k.views(ctx, l)
	if err != nil {
		return err
	}
	for _, s := range l.v.Signals {
		if v := views[s.Name]; s.Requires() && !v.fresh {
			return types.Held([]types.Reason{{Code: v.problem, Subject: s.Name}})
		}
	}
	for _, i := range incidents {
		switch {
		case i.TargetState <= target || i.Kind == types.IncidentKind_INCIDENT_KIND_GUARDIAN:
			// The reconciliation and the approvals clear a guardian's trip.
		case i.Kind == types.IncidentKind_INCIDENT_KIND_CONFLICT:
			if !views[i.Signal].fresh {
				return types.Held([]types.Reason{{Code: types.ReasonSignalConflict, Subject: i.Signal}})
			}
		default:
			t, ok := l.v.Trigger(i.Trigger)
			if !ok {
				return errorsmod.Wrapf(pledgeway.ErrState, "trigger %s of incident %d no longer exists", i.Trigger, i.Id)
			}
			f, err := k.evaluate(ctx, l, t, views)
			if err != nil {
				return err
			}
			if !f.cleared {
				return types.Held([]types.Reason{{Code: types.ReasonTripped, Subject: t.Id}})
			}
		}
	}
	for _, t := range l.v.Triggers {
		if t.TargetState <= target {
			continue
		}
		f, err := k.evaluate(ctx, l, t, views)
		if err != nil {
			return err
		}
		if f.reached {
			return types.Held([]types.Reason{{Code: types.ReasonTrigger, Subject: t.Id}})
		}
	}
	return nil
}

// CancelRecovery ends an open request. The scope stays as restricted as it is.
func (k *Keeper) CancelRecovery(ctx sdk.Context, msg *types.MsgCancelRecovery) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if err := params.CheckReason(msg.Reason); err != nil {
		return err
	}
	l, r, err := k.pendingRecovery(ctx, msg.RecoveryId)
	if err != nil {
		return err
	}
	if msg.Signer != r.Requester && msg.Signer != l.v.Recovery.Guardian && !l.v.Recovery.IsAuthority(msg.Signer) {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q may not cancel a recovery of %s", msg.Signer, l.Id)
	}
	return k.closeRecovery(ctx, l, types.RecoveryState_RECOVERY_STATE_CANCELLED, msg.Signer, msg.Reason)
}

// closeRecovery ends the open request, saves the scope and keeps the record.
func (k *Keeper) closeRecovery(ctx sdk.Context, l *live, state types.RecoveryState, by, reason string) error {
	r, err := k.Recoveries.Get(ctx, l.PendingRecovery)
	if err != nil {
		return err
	}
	r.State, r.ClosedHeight, r.ClosedBy, r.ClosedReason = state, ctx.BlockHeight(), by, reason
	if err := k.Recoveries.Set(ctx, r.Id, r); err != nil {
		return err
	}
	l.PendingRecovery = 0
	if err := k.save(ctx, l); err != nil {
		return err
	}
	event := ""
	switch state {
	case types.RecoveryState_RECOVERY_STATE_CANCELLED:
		event = eventRecoveryCancelled
	case types.RecoveryState_RECOVERY_STATE_LAPSED:
		event = eventRecoveryLapsed
	default:
		return nil
	}
	emit(ctx, event, l, number("recovery_id", r.Id), attr("state", l.State.String()), attr("initiator", by), attr("reason", reason))
	return nil
}

// lapse ends an open request that has reached its expiry. A version that came
// later may have a shorter one.
func (k *Keeper) lapse(ctx sdk.Context, l *live) error {
	if l.PendingRecovery == 0 {
		return nil
	}
	r, err := k.Recoveries.Get(ctx, l.PendingRecovery)
	if err != nil {
		return err
	}
	if ctx.BlockHeight() < min(r.ExpiryHeight, r.RequestedHeight+int64(l.v.Recovery.ExpiryBlocks)) {
		return nil
	}
	return k.closeRecovery(ctx, l, types.RecoveryState_RECOVERY_STATE_LAPSED, "", "expired")
}
