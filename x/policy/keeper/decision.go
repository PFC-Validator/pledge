package keeper

import (
	"errors"
	"slices"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/policy/types"
)

// Evaluate answers whether an action may run, without changing anything.
//
// Every scope that applies must allow: "*", the namespace, and the object. A
// scope without rules imposes nothing. Grants work like this:
//
//   - The action is denied as missing_grant when the most specific scope that
//     has rules lists grants, none of them covers the action, and the
//     principal is not that scope's admin.
//   - Decision.Granted is true when the rules of the action's own scope have
//     a grant that covers it, and every broader scope that lists grants has
//     one too or is administered by the principal.
//
// So only a vault's own rules hand out authority over it, and a broader scope
// can only narrow that. Otherwise whoever takes over the namespace could
// grant themselves another owner's vault. An allowed action with Granted false only means that no rule objects.
// Administering a scope is not a grant: the caller must know the principal's
// authority from elsewhere, such as owning the vault, or refuse.
func (k *Keeper) Evaluate(ctx sdk.Context, action types.Action) (types.Decision, error) {
	if err := action.Validate(); err != nil {
		return types.Decision{}, err
	}
	charged := false
	if action.Operation != "" {
		hold, found, err := find(ctx, k.Holds, action.Operation)
		if err != nil {
			return types.Decision{}, err
		}
		if found && hold.State != types.HoldState_HOLD_STATE_RELEASED {
			if charged, err = holds(hold, action); err != nil {
				return types.Decision{}, err
			}
		}
	}
	return k.decide(ctx, action, charged)
}

// decide judges a valid action. An operation that was already charged needs no
// further capacity.
func (k *Keeper) decide(ctx sdk.Context, a types.Action, charged bool) (types.Decision, error) {
	d := types.Decision{Outcome: types.Outcome_OUTCOME_ALLOW}
	var refused, missing bool
	for _, scope := range types.Scopes(a.Scope) {
		rules, err := k.rules(ctx, scope)
		if errors.Is(err, pledgeway.ErrNotFound) {
			continue
		} else if err != nil {
			return types.Decision{}, err
		}
		d.Rules = append(d.Rules, types.RuleRef{Scope: scope, Version: rules.Version})
		for _, check := range []func(sdk.Context, types.Rules, types.Action, *types.Decision) error{
			k.checkRestrictions, k.checkFeeds, k.checkBeneficiary,
		} {
			if err := check(ctx, rules, a, &d); err != nil {
				return types.Decision{}, err
			}
		}
		if budget, ok := rules.Budget(a.Denom); ok && !charged {
			state, err := k.bucket(ctx, scope, budget)
			if err != nil {
				return types.Decision{}, err
			}
			if state.Available.LT(a.Amount) {
				d.Add(types.Outcome_OUTCOME_HOLD, types.ReasonBudgetExhausted)
			}
		}
		// The last scope with rules is the most specific, so its answer stays.
		covered := rules.GrantsAction(a)
		missing = len(rules.Grants) > 0 && !covered && a.Principal != rules.Admin
		d.Granted = covered && scope == a.Scope
		refused = refused || missing
	}
	if missing {
		d.Add(types.Outcome_OUTCOME_DENY, types.ReasonMissingGrant)
	}
	d.Granted = d.Granted && !refused
	return d, nil
}

// checkRestrictions applies the scope's pauses, freezes and blocks.
func (k *Keeper) checkRestrictions(ctx sdk.Context, rules types.Rules, a types.Action, d *types.Decision) error {
	for _, action := range []string{types.EveryAction, a.Action} {
		if paused, err := k.Pauses.Has(ctx, collections.Join(rules.Scope, action)); err != nil {
			return err
		} else if paused {
			d.Add(types.Outcome_OUTCOME_HOLD, types.ReasonPaused)
		}
	}
	for _, side := range []struct {
		address   string
		direction types.Direction
		reason    string
	}{
		{a.Principal, types.Direction_DIRECTION_SOURCE, types.ReasonSourceFrozen},
		{a.Signer, types.Direction_DIRECTION_SOURCE, types.ReasonSourceFrozen},
		{a.Recipient, types.Direction_DIRECTION_DESTINATION, types.ReasonDestinationBlocked},
	} {
		if blocked, err := k.BlockedWallets.Has(ctx, collections.Join3(rules.Scope, side.address, int32(side.direction))); err != nil {
			return err
		} else if blocked {
			d.Add(types.Outcome_OUTCOME_DENY, side.reason)
		}
	}
	return nil
}

// checkFeeds looks up everyone who takes part. A feed that no longer exists
// counts as stale.
func (k *Keeper) checkFeeds(ctx sdk.Context, rules types.Rules, a types.Action, d *types.Decision) error {
	wallets := []string{a.Principal, a.Signer, a.Recipient}
	slices.Sort(wallets)
	wallets = slices.Compact(wallets)
	for _, feed := range rules.RequiredFeeds {
		for _, wallet := range wallets {
			finding, err := k.feeds.Lookup(ctx, feed, wallet)
			if err != nil && !errors.Is(err, pledgeway.ErrNotFound) {
				return err
			}
			if err != nil || !finding.Fresh {
				d.Add(types.Outcome_OUTCOME_HOLD, types.ReasonFeedStale)
			}
			switch finding.Verdict {
			case types.Verdict_VERDICT_BLOCK:
				d.Add(types.Outcome_OUTCOME_DENY, types.ReasonFeedBlocked)
			case types.Verdict_VERDICT_REVIEW:
				d.Add(types.Outcome_OUTCOME_HOLD, types.ReasonFeedReview)
			}
		}
	}
	return nil
}

// checkBeneficiary denies a recipient the scope never listed, like a missing
// grant, and holds one that is still cooling down.
func (k *Keeper) checkBeneficiary(ctx sdk.Context, rules types.Rules, a types.Action, d *types.Decision) error {
	if !rules.RequireBeneficiary {
		return nil
	}
	b, found, err := find(ctx, k.Beneficiaries, collections.Join(rules.Scope, a.Recipient))
	switch {
	case err != nil:
		return err
	case !found || b.Removed:
		d.Add(types.Outcome_OUTCOME_DENY, types.ReasonBeneficiaryNotListed)
	case ctx.BlockHeight() < b.EligibleHeight:
		d.Add(types.Outcome_OUTCOME_HOLD, types.ReasonBeneficiaryCooldown)
	}
	return nil
}
