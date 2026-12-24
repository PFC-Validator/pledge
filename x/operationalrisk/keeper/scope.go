package keeper

import (
	"bytes"
	"slices"
	"strings"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// approvedBinding checks the namespace owner's agreement to a scope's rules.
func (k *Keeper) approvedBinding(ctx sdk.Context, scope, namespaceOwner string) error {
	_, ref, err := types.ParseScope(scope)
	if err != nil {
		return err
	}
	owner, err := k.policy.NamespaceOwner(ctx, pledgeway.Namespace(ref))
	if err != nil {
		return err
	}
	if owner.String() != namespaceOwner {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own namespace %s", namespaceOwner, pledgeway.Namespace(ref))
	}
	return nil
}

// RegisterScope records a scope's first version. It gives no authority over
// the application, whose handler has to call this module for it to matter.
func (k *Keeper) RegisterScope(ctx sdk.Context, msg *types.MsgRegisterScope) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if _, err := pledgeway.Address("owner", msg.Owner); err != nil {
		return err
	}
	if msg.Appointment != types.Appointment_APPOINTMENT_NAMESPACE && msg.Appointment != types.Appointment_APPOINTMENT_GOVERNANCE {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "appointment must be the namespace or governance")
	}
	v := msg.Version.Complete(nil)
	if err := v.Validate(params, msg.Owner); err != nil {
		return err
	}
	if err := k.approvedBinding(ctx, v.Scope, msg.NamespaceOwner); err != nil {
		return err
	}
	scopeType, ref, err := types.ParseScope(v.Scope)
	if err != nil {
		return err
	}
	if subjects, ok := k.subjects[scopeType]; ok {
		owner, err := subjects.SubjectOwner(ctx, ref)
		if err != nil {
			return err
		}
		if owner.String() != msg.Owner {
			return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own %s", msg.Owner, ref)
		}
	}
	if exists, err := k.Scopes.Has(ctx, v.Scope); err != nil {
		return err
	} else if exists {
		return errorsmod.Wrapf(pledgeway.ErrConflict, "scope %s", v.Scope)
	}
	for _, h := range append([]types.Handler{v.Handler}, v.Verifiers...) {
		if err := k.known(ctx, h, true); err != nil {
			return err
		}
	}
	if err := k.adopt(ctx, params, v.Scope, "", v.Parent); err != nil {
		return err
	}
	v.EffectiveHeight = ctx.BlockHeight()
	if err := k.setVersion(ctx, v); err != nil {
		return err
	}
	l := &live{v: v, Scope: types.Scope{
		Id: v.Scope, ChainId: ctx.ChainID(), Owner: msg.Owner, Appointment: msg.Appointment, Version: v.Version,
		State: types.State_STATE_NORMAL, StateHeight: ctx.BlockHeight(), CreatedHeight: ctx.BlockHeight(),
	}}
	if err := k.save(ctx, l); err != nil {
		return err
	}
	emit(ctx, eventScopeRegistered, l, attr("owner", l.Owner), attr("handler", v.Handler.Address), attr("parent", v.Parent))
	return nil
}

// adopt puts a scope under a parent. It refuses a cycle and a chain that is
// too long.
func (k *Keeper) adopt(ctx sdk.Context, params types.Params, scope, old, parent string) error {
	if old == parent {
		return nil
	}
	// depth is how many scopes the chain has from this one up.
	depth := func(parent string) (int, error) {
		n := 1
		for id := parent; id != ""; n++ {
			if id == scope {
				return 0, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "scope %s would be above itself", scope)
			}
			s, err := k.Scopes.Get(ctx, id)
			if err != nil {
				return 0, notFound(err, "parent scope %s", id)
			}
			v, err := k.Versions.Get(ctx, collections.Join(id, s.Version))
			if err != nil {
				return 0, err
			}
			id = v.Parent
		}
		return n, nil
	}
	after, err := depth(parent)
	if err != nil {
		return err
	}
	if after > int(params.MaxDepth) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "scope %s would be the last of %d scopes, over %d", scope, after, params.MaxDepth)
	}
	before, err := depth(old)
	if err != nil {
		return err
	}
	if after > before {
		// The scopes below would move down as well, and nobody knows how deep
		// they go.
		children, err := k.Children.Iterate(ctx, collections.NewPrefixedPairRange[string, string](scope))
		if err != nil {
			return err
		}
		has := children.Valid()
		if err := children.Close(); err != nil {
			return err
		}
		if has {
			return errorsmod.Wrapf(pledgeway.ErrState, "scope %s is a parent and cannot move further down", scope)
		}
	}
	if old != "" {
		if err := k.Children.Remove(ctx, collections.Join(old, scope)); err != nil {
			return err
		}
	}
	if parent == "" {
		return nil
	}
	return k.Children.Set(ctx, collections.Join(parent, scope))
}

// UpdateScopeVersion proposes new rules. A version that loosens nothing takes
// effect at its height. Any other one waits for the recovery authority, the
// delay and a scope in STATE_NORMAL.
func (k *Keeper) UpdateScopeVersion(ctx sdk.Context, msg *types.MsgUpdateScopeVersion) (*types.MsgUpdateScopeVersionResponse, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	l, err := k.load(ctx, msg.Version.Scope)
	if err != nil {
		return nil, err
	}
	if msg.Owner != l.Owner {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own scope %s", msg.Owner, l.Id)
	}
	if err := k.approvedBinding(ctx, l.Id, msg.NamespaceOwner); err != nil {
		return nil, err
	}
	next, now := msg.Version.Complete(&l.v), ctx.BlockHeight()
	if err := next.Validate(params, l.Owner); err != nil {
		return nil, err
	}
	next.EffectiveHeight = max(next.EffectiveHeight, now)
	if next.EffectiveHeight-now > int64(params.MaxDelayBlocks) {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "effective_height is over %d blocks away", params.MaxDelayBlocks)
	}
	for _, h := range append([]types.Handler{next.Handler}, next.Verifiers...) {
		if err := k.known(ctx, h, false); err != nil {
			return nil, err
		}
	}
	// The parent is checked now and, since others may move, again later.
	if err := atomicCheck(ctx, func(ctx sdk.Context) error { return k.adopt(ctx, params, l.Id, l.v.Parent, next.Parent) }); err != nil {
		return nil, err
	}
	commitment, err := next.Commitment(l.ChainId)
	if err != nil {
		return nil, err
	}
	p := types.PendingVersion{
		Next: next, Commitment: commitment, ProposedHeight: now,
		Loosens: types.Loosens(l.v, next), RolesChanged: types.RolesChanged(l.v, next),
	}
	res := &types.MsgUpdateScopeVersionResponse{Commitment: commitment, Loosens: p.Loosens}
	immediate := len(p.Loosens) == 0 && next.EffectiveHeight == now
	old, waiting, err := lookup(ctx, k.Pending, l.Id)
	if err != nil {
		return nil, err
	}
	switch {
	case waiting && bytes.Equal(old.Commitment, commitment):
		return res, nil
	case waiting && !immediate:
		return nil, errorsmod.Wrapf(pledgeway.ErrState, "scope %s already has a version waiting: cancel it first", l.Id)
	case waiting:
		// It was written and approved against rules that are now replaced.
		if err := k.dropPending(ctx, l, old, "", "superseded"); err != nil {
			return nil, err
		}
	}
	if immediate {
		res.Active = true
		return res, k.activate(ctx, l, p)
	}
	if err := k.Pending.Set(ctx, l.Id, p); err != nil {
		return nil, err
	}
	if err := k.schedule(ctx, k.readyHeight(l, p), l.Id); err != nil {
		return nil, err
	}
	emit(ctx, eventScopeVersionProposed, l, number("next_version", next.Version), hash("commitment", commitment),
		number("earliest_height", k.readyHeight(l, p)), attr("loosens", strings.Join(p.Loosens, ",")))
	return res, nil
}

// atomicCheck runs do on a copy and keeps nothing.
func atomicCheck(ctx sdk.Context, do func(sdk.Context) error) error {
	cached, _ := ctx.CacheContext()
	return do(cached)
}

// readyHeight is the first height a waiting version can take effect at.
func (k *Keeper) readyHeight(l *live, p types.PendingVersion) int64 {
	if len(p.Loosens) == 0 {
		return p.Next.EffectiveHeight
	}
	return max(p.Next.EffectiveHeight, p.ProposedHeight+int64(l.v.Recovery.DelayBlocks))
}

// ready reports whether a waiting version takes effect now. A looser one must
// not get ahead of a trip that is still to be recorded. It may replace a
// signal that went silent, since nothing else could.
func (k *Keeper) ready(ctx sdk.Context, l *live, p types.PendingVersion) (bool, error) {
	if ctx.BlockHeight() < k.readyHeight(l, p) {
		return false, nil
	}
	if len(p.Loosens) == 0 {
		return true, nil
	}
	if p.RolesChanged && l.Appointment == types.Appointment_APPOINTMENT_GOVERNANCE && !p.Appointed {
		return false, nil
	}
	if len(p.Approvals) < int(l.v.Recovery.Threshold) || l.State != types.State_STATE_NORMAL {
		return false, nil
	}
	reached, err := k.reached(ctx, l)
	return !reached, err
}

// activateDue applies a waiting version whose conditions hold.
func (k *Keeper) activateDue(ctx sdk.Context, l *live) error {
	p, waiting, err := lookup(ctx, k.Pending, l.Id)
	if err != nil || !waiting {
		return err
	}
	if ready, err := k.ready(ctx, l, p); err != nil || !ready {
		return err
	}
	before := *l
	if err := atomic(ctx, func(ctx sdk.Context) error {
		if err := k.Pending.Remove(ctx, l.Id); err != nil {
			return err
		}
		return k.activate(ctx, l, p)
	}); err == nil {
		return nil
	}
	// Its parent has moved in the meantime. Keeping it would make every call
	// for this scope try again.
	*l = before
	return k.dropPending(ctx, l, p, "", "not_applicable")
}

// activate makes a version the current one. The state, incidents, operations,
// reservations and what the budgets have used all stay. Approvals of an open
// recovery were given under the old version and no longer count.
func (k *Keeper) activate(ctx sdk.Context, l *live, p types.PendingVersion) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if err := k.adopt(ctx, params, l.Id, l.v.Parent, p.Next.Parent); err != nil {
		return err
	}
	for _, b := range p.Next.Budgets {
		key := collections.Join(l.Id, b.Id)
		u, used, err := lookup(ctx, k.Usages, key)
		if err != nil {
			return err
		}
		if !used {
			continue
		}
		if err := k.Usages.Set(ctx, key, u.Rebase(ctx, b)); err != nil {
			return err
		}
	}
	l.v = p.Next
	l.v.EffectiveHeight = ctx.BlockHeight()
	l.Version = l.v.Version
	if err := k.setVersion(ctx, l.v); err != nil {
		return err
	}
	if err := k.save(ctx, l); err != nil {
		return err
	}
	emit(ctx, eventScopeVersionUpdated, l, hash("commitment", p.Commitment), attr("handler", l.v.Handler.Address), attr("code", l.v.Handler.Code))
	// A tighter trigger may be reached already.
	return k.schedule(ctx, ctx.BlockHeight()+1, l.Id)
}

func (k *Keeper) setVersion(ctx sdk.Context, v types.ScopeVersion) error {
	return k.Versions.Set(ctx, collections.Join(v.Scope, v.Version), v)
}

// pendingVersion returns a scope's waiting version if it is the named one.
func (k *Keeper) pendingVersion(ctx sdk.Context, scope string, commitment []byte) (*live, types.PendingVersion, error) {
	l, err := k.load(ctx, scope)
	if err != nil {
		return nil, types.PendingVersion{}, err
	}
	p, err := k.Pending.Get(ctx, l.Id)
	if err != nil {
		return nil, p, notFound(err, "waiting version of scope %s", l.Id)
	}
	if !bytes.Equal(p.Commitment, commitment) {
		return nil, p, errorsmod.Wrapf(pledgeway.ErrConflict, "a different version of scope %s is waiting", l.Id)
	}
	return l, p, nil
}

// ApproveScopeVersion adds a member's approval, or governance's agreement to
// new roles.
func (k *Keeper) ApproveScopeVersion(ctx sdk.Context, msg *types.MsgApproveScopeVersion) error {
	l, p, err := k.pendingVersion(ctx, msg.Scope, msg.Commitment)
	if err != nil {
		return err
	}
	if len(p.Loosens) == 0 {
		return errorsmod.Wrapf(pledgeway.ErrState, "version %d of %s needs no approval", p.Next.Version, l.Id)
	}
	appoints := msg.Signer == k.authority && p.RolesChanged && l.Appointment == types.Appointment_APPOINTMENT_GOVERNANCE
	member := l.v.Recovery.IsAuthority(msg.Signer)
	if !appoints && !member {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q may not approve a version of %s", msg.Signer, l.Id)
	}
	if appoints {
		p.Appointed = true
	}
	if member && !slices.Contains(p.Approvals, msg.Signer) {
		p.Approvals = append(p.Approvals, msg.Signer)
	}
	if err := k.Pending.Set(ctx, l.Id, p); err != nil {
		return err
	}
	emit(ctx, eventScopeVersionApproved, l, number("next_version", p.Next.Version), hash("commitment", p.Commitment), attr("member", msg.Signer))
	return k.schedule(ctx, max(k.readyHeight(l, p), ctx.BlockHeight()+1), l.Id)
}

// CancelScopeVersion drops a waiting version for the guardian or the owner.
func (k *Keeper) CancelScopeVersion(ctx sdk.Context, msg *types.MsgCancelScopeVersion) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if err := params.CheckReason(msg.Reason); err != nil {
		return err
	}
	l, p, err := k.pendingVersion(ctx, msg.Scope, msg.Commitment)
	if err != nil {
		return err
	}
	if msg.Signer != l.v.Recovery.Guardian && msg.Signer != l.Owner {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q may not cancel a version of %s", msg.Signer, l.Id)
	}
	return k.dropPending(ctx, l, p, msg.Signer, msg.Reason)
}

func (k *Keeper) dropPending(ctx sdk.Context, l *live, p types.PendingVersion, by, reason string) error {
	emit(ctx, eventScopeVersionCancelled, l, number("next_version", p.Next.Version), hash("commitment", p.Commitment), attr("initiator", by), attr("reason", reason))
	return k.Pending.Remove(ctx, l.Id)
}
