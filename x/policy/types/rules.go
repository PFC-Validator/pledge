package types

import (
	"regexp"
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// EveryAction in a pause covers all outbound actions. A grant has to name its
// actions.
const EveryAction = "*"

var actionPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

// Scopes returns the scopes that apply to a scope, the broadest first.
func Scopes(scope string) []string {
	if scope == pledgeway.ChainScope {
		return []string{scope}
	}
	if ns := pledgeway.Namespace(scope); ns != scope {
		return []string{pledgeway.ChainScope, ns, scope}
	}
	return []string{pledgeway.ChainScope, scope}
}

// ValidateScope checks "*", a namespace or an object ID.
func ValidateScope(scope string) error {
	if scope == pledgeway.ChainScope || pledgeway.ValidateID(scope, MaxIDLength) == nil {
		return nil
	}
	if _, _, err := pledgeway.ParseRef(scope, MaxIDLength); err != nil {
		return invalid("scope %.80q must be \"*\", a namespace or namespace/name", scope)
	}
	return nil
}

// ValidateActionName checks an action such as "collateral.consume".
func ValidateActionName(action string) error {
	if len(action) > maxActionLength || !actionPattern.MatchString(action) {
		return invalid("action %.80q must be 1 to %d lower-case letters, digits, '.', '_' or '-'", action, maxActionLength)
	}
	return nil
}

// ValidatePausable checks an action name or "*".
func ValidatePausable(action string) error {
	if action == EveryAction {
		return nil
	}
	return ValidateActionName(action)
}

func validateDenom(denom string) error {
	if err := sdk.ValidateDenom(denom); err != nil {
		return invalid("%v", err)
	}
	return nil
}

// CheckReason bounds a reason reference.
func (p Params) CheckReason(reason string) error {
	if len(reason) > int(p.MaxReasonLength) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "reason is longer than %d bytes", p.MaxReasonLength)
	}
	return nil
}

// CheckList bounds a list.
func (p Params) CheckList(name string, n int) error {
	if n > int(p.MaxListLength) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "%s has more than %d entries", name, p.MaxListLength)
	}
	return nil
}

// unique runs check on every item and refuses a repeated one.
func unique(p Params, name string, items []string, check func(string) error) error {
	if err := p.CheckList(name, len(items)); err != nil {
		return err
	}
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		if seen[item] {
			return invalid("%s names %.80q twice", name, item)
		}
		seen[item] = true
		if err := check(item); err != nil {
			return err
		}
	}
	return nil
}

func checkAddress(name string) func(string) error {
	return func(a string) error { _, err := pledgeway.Address(name, a); return err }
}

func checkRef(id string) error { _, _, err := pledgeway.ParseRef(id, MaxIDLength); return err }

// WithDefaults writes amounts that were left out as zero.
func (r Rules) WithDefaults() Rules {
	r.Grants, r.Budgets = slices.Clone(r.Grants), slices.Clone(r.Budgets)
	for i := range r.Grants {
		setZero(&r.Grants[i].MaxAmount)
	}
	for i := range r.Budgets {
		setZero(&r.Budgets[i].Capacity)
		setZero(&r.Budgets[i].RefillPerBlock)
	}
	return r
}

func setZero(i *sdkmath.Int) {
	if i.IsNil() {
		*i = sdkmath.ZeroInt()
	}
}

// Validate checks rules on their own, within the limits of p.
func (r Rules) Validate(p Params) error {
	if err := ValidateScope(r.Scope); err != nil {
		return err
	}
	if _, err := pledgeway.Address("admin", r.Admin); err != nil {
		return err
	}
	if r.Guardian != "" {
		if _, err := pledgeway.Address("guardian", r.Guardian); err != nil {
			return err
		}
		if slices.Contains(r.Recovery, r.Guardian) {
			return invalid("the guardian cannot be a recovery member, because it may not approve a relaxation")
		}
	}
	if err := unique(p, "recovery", r.Recovery, checkAddress("recovery")); err != nil {
		return err
	}
	if err := r.validateRecovery(); err != nil {
		return err
	}
	if err := p.CheckList("grants", len(r.Grants)); err != nil {
		return err
	}
	for _, g := range r.Grants {
		if err := g.validate(p); err != nil {
			return err
		}
	}
	denoms := make([]string, len(r.Budgets))
	for i, b := range r.Budgets {
		denoms[i] = b.Denom
		// Zero would be easy to mistake for "no limit". A pause stops everything.
		if !inRange(b.Capacity) || !b.Capacity.IsPositive() || !inRange(b.RefillPerBlock) {
			return invalid("budget for %s needs a positive capacity and a refill of zero or more, both at most 2^128", b.Denom)
		}
	}
	if err := unique(p, "budgets", denoms, validateDenom); err != nil {
		return err
	}
	if r.BeneficiaryCooldownBlocks > MaxBlocks {
		return invalid("beneficiary_cooldown_blocks is over %d", MaxBlocks)
	}
	if err := unique(p, "required_feeds", r.RequiredFeeds, checkRef); err != nil {
		return err
	}
	return p.CheckReason(r.Reason)
}

// validateRecovery accepts rules without recovery members. Nothing can ever
// relax those, so they have no threshold or delay, and no guardian whose
// pause would be permanent.
func (r Rules) validateRecovery() error {
	if len(r.Recovery) == 0 {
		if r.RecoveryThreshold != 0 || r.RelaxationDelayBlocks != 0 {
			return invalid("a recovery threshold or delay needs recovery members")
		}
		if r.Guardian != "" {
			return invalid("a guardian needs recovery members, who alone can lift its pauses")
		}
		return nil
	}
	if r.RecoveryThreshold == 0 || int(r.RecoveryThreshold) > len(r.Recovery) {
		return invalid("recovery_threshold must be 1 to %d", len(r.Recovery))
	}
	if r.RelaxationDelayBlocks == 0 || r.RelaxationDelayBlocks > MaxBlocks {
		return invalid("relaxation_delay_blocks must be 1 to %d", MaxBlocks)
	}
	return nil
}

func (g Grant) validate(p Params) error {
	if _, err := pledgeway.Address("grant principal", g.Principal); err != nil {
		return err
	}
	if len(g.Actions) == 0 {
		return invalid("a grant must name its actions")
	}
	if err := unique(p, "grant actions", g.Actions, ValidateActionName); err != nil {
		return err
	}
	if g.Denom != "" {
		if err := validateDenom(g.Denom); err != nil {
			return err
		}
	}
	if !inRange(g.MaxAmount) {
		return invalid("grant max_amount must be zero or more and at most 2^128")
	}
	return nil
}

// allows reports whether the grant covers one principal's action. An amount of
// zero asks for no bound at all, and an empty denom for every asset.
func (g Grant) allows(principal, action, denom string, amount sdkmath.Int) bool {
	return g.Principal == principal && slices.Contains(g.Actions, action) &&
		(g.Denom == "" || g.Denom == denom) &&
		(g.MaxAmount.IsZero() || amount.IsPositive() && amount.LTE(g.MaxAmount))
}

// GrantsAction reports whether some grant names the action's principal for it.
func (r Rules) GrantsAction(a Action) bool {
	return slices.ContainsFunc(r.Grants, func(g Grant) bool {
		return g.allows(a.Principal, a.Action, a.Denom, a.Amount)
	})
}

// Budget returns the budget for a denom.
func (r Rules) Budget(denom string) (Budget, bool) {
	i := slices.IndexFunc(r.Budgets, func(b Budget) bool { return b.Denom == denom })
	if i < 0 {
		return Budget{}, false
	}
	return r.Budgets[i], true
}

// Loosens names the first part of next that is not provably equal to or
// tighter than r. It returns "" when all of it is.
//
//   - The admin and the terms of recovery cannot change at all. Dropping a
//     member removes someone who could cancel a relaxation. A longer delay or
//     a higher threshold would let a stolen admin key put recovery out of
//     reach, and a limit on each step would not help, since steps can repeat.
//   - Nor can the guardian, not even where there was none. It can cancel any
//     relaxation, so a stolen admin key would name its own.
//   - Grants can shrink, but not to an empty list: a scope that lists none
//     stops objecting to principals without a grant.
func (r Rules) Loosens(next Rules) string {
	switch {
	case next.Scope != r.Scope:
		return "scope"
	case next.Admin != r.Admin:
		return "admin"
	case next.Guardian != r.Guardian:
		return "guardian"
	case !sameSet(r.Recovery, next.Recovery):
		return "recovery"
	case next.RecoveryThreshold != r.RecoveryThreshold:
		return "recovery_threshold"
	case next.RelaxationDelayBlocks != r.RelaxationDelayBlocks:
		return "relaxation_delay_blocks"
	case len(r.Grants) > 0 && len(next.Grants) == 0:
		return "grants"
	case r.RequireBeneficiary && !next.RequireBeneficiary:
		return "require_beneficiary"
	case next.BeneficiaryCooldownBlocks < r.BeneficiaryCooldownBlocks:
		return "beneficiary_cooldown_blocks"
	}
	for _, g := range next.Grants {
		for _, action := range g.Actions {
			if !slices.ContainsFunc(r.Grants, func(old Grant) bool {
				return old.allows(g.Principal, action, g.Denom, g.MaxAmount)
			}) {
				return "grants"
			}
		}
	}
	for _, old := range r.Budgets {
		b, ok := next.Budget(old.Denom)
		if !ok || b.Capacity.GT(old.Capacity) || b.RefillPerBlock.GT(old.RefillPerBlock) {
			return "budgets"
		}
	}
	for _, feed := range r.RequiredFeeds {
		if !slices.Contains(next.RequiredFeeds, feed) {
			return "required_feeds"
		}
	}
	return ""
}

// sameSet compares two lists without repeated items.
func sameSet(a, b []string) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(s string) bool { return !slices.Contains(b, s) })
}

// Validate checks a requested relaxation of a scope.
func (r Relaxation) Validate(scope string, p Params) error {
	if r.Rules == nil && len(r.LiftPauses) == 0 && len(r.Unblock) == 0 {
		return invalid("the relaxation changes nothing")
	}
	if r.Rules != nil {
		if r.Rules.Scope != scope {
			return invalid("the relaxed rules are for scope %.80q", r.Rules.Scope)
		}
		if err := r.Rules.Validate(p); err != nil {
			return err
		}
	}
	if err := unique(p, "lift_pauses", r.LiftPauses, ValidatePausable); err != nil {
		return err
	}
	if err := p.CheckList("unblock", len(r.Unblock)); err != nil {
		return err
	}
	for i, w := range r.Unblock {
		if w.Scope != scope {
			return invalid("unblock names scope %.80q", w.Scope)
		}
		if err := w.ValidateTarget(); err != nil {
			return err
		}
		if slices.ContainsFunc(r.Unblock[:i], func(o BlockedWallet) bool { return o.Address == w.Address && o.Direction == w.Direction }) {
			return invalid("unblock names %s twice", w.Address)
		}
	}
	return nil
}

// Validate checks that an object has an owner.
func (c ScopeClaim) Validate() error {
	if err := checkRef(c.Scope); err != nil {
		return err
	}
	_, err := pledgeway.Address("scope owner", c.Owner)
	return err
}

// ValidateTarget checks the wallet and the side it is blocked on.
func (w BlockedWallet) ValidateTarget() error {
	if _, err := pledgeway.Address("wallet", w.Address); err != nil {
		return err
	}
	if w.Direction != Direction_DIRECTION_SOURCE && w.Direction != Direction_DIRECTION_DESTINATION {
		return invalid("direction must be source or destination")
	}
	return nil
}

// Validate checks one wallet of a feed.
func (e FeedEntry) Validate(p Params) error {
	if _, err := pledgeway.Address("feed entry", e.Address); err != nil {
		return err
	}
	if e.Verdict != Verdict_VERDICT_BLOCK && e.Verdict != Verdict_VERDICT_REVIEW {
		return invalid("verdict must be block or review")
	}
	return p.CheckReason(e.Reason)
}

// Validate checks a feed's fixed terms.
func (f Feed) Validate() error {
	if err := checkRef(f.Id); err != nil {
		return err
	}
	if _, err := pledgeway.Address("publisher", f.Publisher); err != nil {
		return err
	}
	if f.StaleAfterBlocks == 0 || f.StaleAfterBlocks > MaxBlocks {
		return invalid("stale_after_blocks must be 1 to %d", MaxBlocks)
	}
	return nil
}

// FreshAt reports whether the feed was refreshed recently enough. It is stale
// before its first update, at the exact limit, and when its last update lies
// in the future, which only an import at a lower height can cause.
func (f Feed) FreshAt(height int64) bool {
	return f.Sequence > 0 && height >= f.UpdatedHeight && height < f.UpdatedHeight+int64(f.StaleAfterBlocks)
}
