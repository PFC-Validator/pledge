package keeper

import (
	"slices"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/policy/types"
)

// createRules stores a scope's first rules, for the scope's owner. They cannot
// loosen a broader scope, because every scope that applies has to allow.
func (k *Keeper) createRules(ctx sdk.Context, signer string, rules types.Rules) (uint64, error) {
	owner, err := k.scopeOwner(ctx, rules.Scope)
	if err != nil {
		return 0, err
	}
	if signer != owner {
		return 0, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s can create rules for %s", owner, rules.Scope)
	}
	return k.replaceRules(ctx, signer, "rules_created", types.Rules{}, rules)
}

// tightenRules applies the admin's change at once when no part of it could
// loosen the rules.
func (k *Keeper) tightenRules(ctx sdk.Context, signer string, old, next types.Rules) (uint64, error) {
	if signer != old.Admin {
		return 0, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only the admin can change the rules for %s", old.Scope)
	}
	if part := old.Loosens(next); part != "" {
		return 0, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "changing %s this way may loosen the rules, so it needs a relaxation request", part)
	}
	return k.replaceRules(ctx, signer, "rules_tightened", old, next)
}

// replaceRules assigns the version and height and moves the budgets over.
func (k *Keeper) replaceRules(ctx sdk.Context, initiator, change string, old, next types.Rules) (uint64, error) {
	if err := k.requireFeeds(ctx, next); err != nil {
		return 0, err
	}
	if err := k.checkDelay(ctx, old, next); err != nil {
		return 0, err
	}
	if err := k.moveBudgets(ctx, old, next); err != nil {
		return 0, err
	}
	next.Version, next.EffectiveHeight = old.Version+1, ctx.BlockHeight()
	if err := k.Rules.Set(ctx, collections.Join(next.Scope, next.Version), next); err != nil {
		return 0, err
	}
	if err := k.RulesVersions.Set(ctx, next.Scope, next.Version); err != nil {
		return 0, err
	}
	emitChanged(ctx, change, next.Scope, next.Version, initiator, next.Reason)
	return next.Version, nil
}

// requireFeeds refuses rules that name a feed nobody publishes. It would hold
// every payment as stale.
func (k *Keeper) requireFeeds(ctx sdk.Context, rules types.Rules) error {
	for _, feed := range rules.RequiredFeeds {
		if _, err := k.feeds.Lookup(ctx, feed, rules.Admin); err != nil {
			return err
		}
	}
	return nil
}

// checkDelay bounds a delay when it is set. One that was set under a higher
// limit stays valid, so that the admin can still tighten those rules.
func (k *Keeper) checkDelay(ctx sdk.Context, old, next types.Rules) error {
	if next.RelaxationDelayBlocks == old.RelaxationDelayBlocks {
		return nil
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if next.RelaxationDelayBlocks > params.MaxRelaxationDelayBlocks {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "relaxation_delay_blocks is over %d", params.MaxRelaxationDelayBlocks)
	}
	return nil
}

// requestRelaxation starts the delay. It snapshots what is to be unblocked,
// so that a wallet blocked again meanwhile stays blocked.
func (k *Keeper) requestRelaxation(ctx sdk.Context, signer string, rules types.Rules, relaxation types.Relaxation) (types.PendingChange, error) {
	if signer != rules.Admin && !isRecovery(rules, signer) {
		return types.PendingChange{}, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only the admin or a recovery member of %s can request a relaxation", rules.Scope)
	}
	if len(rules.Recovery) == 0 {
		return types.PendingChange{}, errorsmod.Wrapf(pledgeway.ErrState, "%s has no recovery members, so nothing can relax it", rules.Scope)
	}
	for _, action := range relaxation.LiftPauses {
		if _, err := k.Pauses.Get(ctx, collections.Join(rules.Scope, action)); err != nil {
			return types.PendingChange{}, notFound(err, "pause of %s in %s", action, rules.Scope)
		}
	}
	unblock := make([]types.BlockedWallet, len(relaxation.Unblock))
	for i, w := range relaxation.Unblock {
		var err error
		if unblock[i], err = k.BlockedWallets.Get(ctx, blockedKey(w)); err != nil {
			return types.PendingChange{}, notFound(err, "block of %s in %s", w.Address, rules.Scope)
		}
	}
	relaxation.Unblock = unblock
	if relaxation.Rules != nil {
		// Both are assigned when the change is applied.
		next := *relaxation.Rules
		next.Version, next.EffectiveHeight = 0, 0
		relaxation.Rules = &next
		if len(next.Recovery) == 0 {
			return types.PendingChange{}, errorsmod.Wrapf(pledgeway.ErrState, "%s needs its recovery members, because nothing could relax it without them", rules.Scope)
		}
		if err := k.requireFeeds(ctx, next); err != nil {
			return types.PendingChange{}, err
		}
		if err := k.checkDelay(ctx, rules, next); err != nil {
			return types.PendingChange{}, err
		}
	}
	id, err := k.NextChange.Get(ctx)
	if err != nil {
		return types.PendingChange{}, err
	}
	if err := k.NextChange.Set(ctx, id+1); err != nil {
		return types.PendingChange{}, err
	}
	change := types.PendingChange{
		Id: id, Scope: rules.Scope, Relaxation: relaxation, RequestedBy: signer,
		RequestedHeight: ctx.BlockHeight(), EligibleHeight: ctx.BlockHeight() + int64(rules.RelaxationDelayBlocks),
		State: types.ChangeState_CHANGE_STATE_PENDING, RulesVersion: rules.Version,
	}
	return change, k.Changes.Set(ctx, id, change)
}

// pendingChange returns an open change and its scope's current rules.
func (k *Keeper) pendingChange(ctx sdk.Context, id uint64) (types.PendingChange, types.Rules, error) {
	change, err := k.Changes.Get(ctx, id)
	if err != nil {
		return change, types.Rules{}, notFound(err, "change %d", id)
	}
	if change.State != types.ChangeState_CHANGE_STATE_PENDING {
		return change, types.Rules{}, errorsmod.Wrapf(pledgeway.ErrState, "change %d is already %s", id, change.State)
	}
	rules, err := k.rules(ctx, change.Scope)
	return change, rules, err
}

// approve records a recovery member's approval, and applies the change once it
// has both its quorum and its delay.
//
// The recovery quorum outranks the admin. What an admin does after a recovery
// member's request, by rules, pause or block, cannot stop that change, or a
// stolen admin key could hold off its own replacement for ever. The terms of
// recovery are the same in both versions, because only a relaxation moves them.
func (k *Keeper) approve(ctx sdk.Context, signer string, change types.PendingChange, rules types.Rules) (bool, error) {
	if signer == rules.Guardian || !isRecovery(rules, signer) {
		return false, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only a recovery member of %s can approve a relaxation", change.Scope)
	}
	base, err := k.Rules.Get(ctx, collections.Join(change.Scope, change.RulesVersion))
	if err != nil {
		return false, err
	}
	// The admin can only tighten, so rules that loosen the base mean that the
	// quorum has decided something else since.
	fromRecovery := requestedByRecovery(base, change)
	if rules.Version != base.Version && (!fromRecovery || base.Loosens(rules) != "") {
		return false, errorsmod.Wrapf(pledgeway.ErrState, "change %d was written against rules version %d, and version %d is in force", change.Id, base.Version, rules.Version)
	}
	if !slices.Contains(change.Approvals, signer) {
		change.Approvals = append(change.Approvals, signer)
	}
	ready := len(change.Approvals) >= int(rules.RecoveryThreshold) && ctx.BlockHeight() >= change.EligibleHeight
	if ready {
		if err := k.apply(ctx, signer, change, rules, fromRecovery); err != nil {
			return false, err
		}
		change.State = types.ChangeState_CHANGE_STATE_APPLIED
	}
	return ready, k.Changes.Set(ctx, change.Id, change)
}

// requestedByRecovery reports whether a recovery member who was not also the
// admin requested the change, under the rules it was written against.
func requestedByRecovery(base types.Rules, change types.PendingChange) bool {
	return change.RequestedBy != base.Admin && isRecovery(base, change.RequestedBy)
}

// apply lifts, unblocks and replaces rules together. What another change
// already lifted is skipped. What was imposed again after the request fails
// the change, because the quorum did not agree to lift that. Only the guardian
// can do so to a change that came from recovery.
func (k *Keeper) apply(ctx sdk.Context, initiator string, change types.PendingChange, rules types.Rules, fromRecovery bool) error {
	counts := func(by string) bool { return !fromRecovery || by == rules.Guardian }
	for _, action := range change.Relaxation.LiftPauses {
		key := collections.Join(change.Scope, action)
		pause, found, err := find(ctx, k.Pauses, key)
		if err != nil {
			return err
		}
		if found && pause.Height > change.RequestedHeight && counts(pause.PausedBy) {
			return errorsmod.Wrapf(pledgeway.ErrState, "%s was paused again after change %d was requested", action, change.Id)
		}
		if err := k.Pauses.Remove(ctx, key); err != nil {
			return err
		}
	}
	for _, w := range change.Relaxation.Unblock {
		current, found, err := find(ctx, k.BlockedWallets, blockedKey(w))
		if err != nil {
			return err
		}
		if found && current != w && counts(current.BlockedBy) {
			return errorsmod.Wrapf(pledgeway.ErrState, "%s was blocked again after change %d was requested", w.Address, change.Id)
		}
		if err := k.BlockedWallets.Remove(ctx, blockedKey(w)); err != nil {
			return err
		}
	}
	if change.Relaxation.Rules == nil {
		return nil
	}
	_, err := k.replaceRules(ctx, initiator, "rules_relaxed", rules, *change.Relaxation.Rules)
	return err
}

// blockedWalletKey is scope, address and direction.
type blockedWalletKey = collections.Triple[string, string, int32]

func blockedKey(w types.BlockedWallet) blockedWalletKey {
	return collections.Join3(w.Scope, w.Address, int32(w.Direction))
}
