package types

import (
	"slices"

	sdkmath "cosmossdk.io/math"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultGenesis is a module with parameters and no namespaces.
func DefaultGenesis() *GenesisState {
	return &GenesisState{Params: DefaultParams(), NextChangeId: 1}
}

type scoped struct{ scope, key string }

type blockedKey struct {
	scope, address string
	direction      Direction
}

// genesisIndex holds what the later parts of a genesis state refer to.
type genesisIndex struct {
	namespaces map[string]bool
	claims     map[string]bool
	// rules holds each scope's versions, the first one first.
	rules    map[string][]Rules
	feeds    map[string]bool
	reserved map[scoped]sdkmath.Int
}

// Validate checks every record and what the records say about each other.
// Records may be larger than the current parameters allow, since those may
// have been lowered, but not larger than the ceilings.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	x := genesisIndex{
		namespaces: map[string]bool{}, claims: map[string]bool{}, rules: map[string][]Rules{}, feeds: map[string]bool{}, reserved: map[scoped]sdkmath.Int{},
	}
	for _, n := range g.Namespaces {
		if err := pledgeway.ValidateID(n.Name, MaxIDLength); err != nil {
			return err
		}
		if _, err := pledgeway.Address("namespace owner", n.Owner); err != nil {
			return err
		}
		if x.namespaces[n.Name] || n.CreatedHeight < 0 {
			return invalid("namespace %s is repeated or has a negative height", n.Name)
		}
		x.namespaces[n.Name] = true
	}
	for _, check := range []func(*genesisIndex) error{
		g.validateClaims, g.validateFeeds, g.validateRules, g.validateRestrictions, g.validateBeneficiaries, g.validateChanges, g.validateBudgets,
	} {
		if err := check(&x); err != nil {
			return err
		}
	}
	return nil
}

func (g GenesisState) validateClaims(x *genesisIndex) error {
	for _, c := range g.ScopeClaims {
		if err := c.Validate(); err != nil {
			return err
		}
		if x.claims[c.Scope] || !x.namespaces[pledgeway.Namespace(c.Scope)] || c.Height < 0 {
			return invalid("claim of %s is repeated, has no namespace or has a negative height", c.Scope)
		}
		x.claims[c.Scope] = true
	}
	return nil
}

func (g GenesisState) validateFeeds(x *genesisIndex) error {
	for _, f := range g.Feeds {
		if err := f.Validate(); err != nil {
			return err
		}
		if x.feeds[f.Id] || !x.namespaces[pledgeway.Namespace(f.Id)] || f.UpdatedHeight < 0 {
			return invalid("feed %s is repeated, has no namespace or has a negative height", f.Id)
		}
		x.feeds[f.Id] = true
	}
	seen := map[scoped]bool{}
	for _, e := range g.FeedEntries {
		if err := e.Validate(Ceilings()); err != nil {
			return err
		}
		key := scoped{e.Feed, e.Address}
		if seen[key] || !x.feeds[e.Feed] {
			return invalid("entry %s of feed %.80q is repeated or has no feed", e.Address, e.Feed)
		}
		seen[key] = true
	}
	return nil
}

func (g GenesisState) validateRules(x *genesisIndex) error {
	for _, r := range g.Rules {
		if err := r.Validate(Ceilings()); err != nil {
			return err
		}
		if r.Scope != pledgeway.ChainScope && !x.namespaces[r.Scope] && !x.claims[r.Scope] {
			return invalid("rules for %s have no namespace or claimed object", r.Scope)
		}
		past := x.rules[r.Scope]
		if r.Version != uint64(len(past))+1 {
			return invalid("rules for %s must list versions 1, 2, 3 and so on in order, and %d is out of place", r.Scope, r.Version)
		}
		if r.EffectiveHeight < 0 || len(past) > 0 && r.EffectiveHeight < past[len(past)-1].EffectiveHeight {
			return invalid("rules for %s version %d take effect before the version they replace", r.Scope, r.Version)
		}
		x.rules[r.Scope] = append(past, r)
	}
	return nil
}

// validateRestrictions refuses a block in a scope without rules, and a pause
// in one without recovery members, because nobody could ever lift it.
func (g GenesisState) validateRestrictions(x *genesisIndex) error {
	pauses := map[scoped]bool{}
	for _, p := range g.Pauses {
		if err := ValidatePausable(p.Action); err != nil {
			return err
		}
		if _, err := pledgeway.Address("paused_by", p.PausedBy); err != nil {
			return err
		}
		if err := Ceilings().CheckReason(p.Reason); err != nil {
			return err
		}
		key := scoped{p.Scope, p.Action}
		versions := x.rules[p.Scope]
		if pauses[key] || len(versions) == 0 || len(versions[len(versions)-1].Recovery) == 0 || p.Height < 0 {
			return invalid("pause of %s in %.80q is repeated, has no recovery members or has a negative height", p.Action, p.Scope)
		}
		pauses[key] = true
	}
	blocked := map[blockedKey]bool{}
	for _, w := range g.BlockedWallets {
		if err := w.ValidateTarget(); err != nil {
			return err
		}
		if _, err := pledgeway.Address("blocked_by", w.BlockedBy); err != nil {
			return err
		}
		if err := Ceilings().CheckReason(w.Reason); err != nil {
			return err
		}
		key := blockedKey{w.Scope, w.Address, w.Direction}
		if blocked[key] || len(x.rules[w.Scope]) == 0 || w.Height < 0 || w.ReviewUnixTime < 0 {
			return invalid("block of %s in %.80q is repeated, has no rules or has a negative height or time", w.Address, w.Scope)
		}
		blocked[key] = true
	}
	return nil
}

func (g GenesisState) validateBeneficiaries(x *genesisIndex) error {
	seen := map[scoped]bool{}
	for _, b := range g.Beneficiaries {
		if _, err := pledgeway.Address("beneficiary", b.Address); err != nil {
			return err
		}
		key := scoped{b.Scope, b.Address}
		if seen[key] || len(x.rules[b.Scope]) == 0 {
			return invalid("beneficiary %s of %.80q is repeated or has no rules", b.Address, b.Scope)
		}
		if b.Generation == 0 || b.AddedHeight < 0 || b.EligibleHeight < b.AddedHeight {
			return invalid("beneficiary %s of %s has inconsistent heights or no generation", b.Address, b.Scope)
		}
		seen[key] = true
	}
	return nil
}

func (g GenesisState) validateChanges(x *genesisIndex) error {
	if g.NextChangeId == 0 {
		return invalid("next_change_id starts at 1")
	}
	seen := map[uint64]bool{}
	for _, c := range g.Changes {
		if c.Id == 0 || c.Id >= g.NextChangeId || seen[c.Id] {
			return invalid("change %d is repeated or not below next_change_id", c.Id)
		}
		seen[c.Id] = true
		versions := x.rules[c.Scope]
		if c.RulesVersion == 0 || c.RulesVersion > uint64(len(versions)) {
			return invalid("change %d was written against rules that do not exist", c.Id)
		}
		if err := c.validate(versions[c.RulesVersion-1]); err != nil {
			return err
		}
	}
	return nil
}

// validate checks a change against the rules it was requested under.
func (c PendingChange) validate(rules Rules) error {
	if err := c.Relaxation.Validate(c.Scope, Ceilings()); err != nil {
		return err
	}
	if _, err := pledgeway.Address("requested_by", c.RequestedBy); err != nil {
		return err
	}
	if c.RequestedHeight < 0 || c.EligibleHeight != c.RequestedHeight+int64(rules.RelaxationDelayBlocks) {
		return invalid("change %d has inconsistent heights", c.Id)
	}
	if err := unique(Ceilings(), "approvals", c.Approvals, func(a string) error {
		if !slices.Contains(rules.Recovery, a) {
			return invalid("change %d is approved by %.80q, who is not a recovery member", c.Id, a)
		}
		return nil
	}); err != nil {
		return err
	}
	switch c.State {
	case ChangeState_CHANGE_STATE_PENDING, ChangeState_CHANGE_STATE_CANCELLED:
	case ChangeState_CHANGE_STATE_APPLIED:
		if len(c.Approvals) < int(rules.RecoveryThreshold) {
			return invalid("change %d was applied without its quorum", c.Id)
		}
	default:
		return invalid("change %d has no state", c.Id)
	}
	return nil
}

// validateBudgets checks that each bucket's reserved amount is exactly what
// its pending operations hold.
func (g GenesisState) validateBudgets(x *genesisIndex) error {
	operations := map[string]bool{}
	for _, h := range g.BudgetHolds {
		if err := h.validate(); err != nil {
			return err
		}
		if operations[h.Operation] {
			return invalid("budget hold %s is repeated", h.Operation)
		}
		operations[h.Operation] = true
		for _, scope := range h.Scopes {
			if len(x.rules[scope]) == 0 {
				return invalid("budget hold %s names %.80q, which has no rules", h.Operation, scope)
			}
			if h.State != HoldState_HOLD_STATE_RESERVED {
				continue
			}
			key := scoped{scope, h.Denom}
			sum, ok := x.reserved[key]
			if !ok {
				sum = sdkmath.ZeroInt()
			}
			x.reserved[key] = sum.Add(h.Amount)
		}
	}
	seen := map[scoped]bool{}
	for _, b := range g.Budgets {
		key := scoped{b.Scope, b.Denom}
		if seen[key] {
			return invalid("budget %s of %.80q is repeated", b.Denom, b.Scope)
		}
		seen[key] = true
		held, ok := x.reserved[key]
		if !ok {
			held = sdkmath.ZeroInt()
		}
		delete(x.reserved, key)
		if b.Available.IsNil() || b.Available.IsNegative() || b.Reserved.IsNil() || !b.Reserved.Equal(held) || b.UpdatedHeight < 0 {
			return invalid("budget %s of %.80q does not match its holds", b.Denom, b.Scope)
		}
		versions := x.rules[b.Scope]
		if len(versions) == 0 {
			return invalid("budget %s of %.80q has no rules", b.Denom, b.Scope)
		}
		// A budget the rules dropped is kept only while operations hold it.
		limit := sdkmath.ZeroInt()
		if budget, ok := versions[len(versions)-1].Budget(b.Denom); ok {
			limit = budget.Capacity
		} else if held.IsZero() {
			return invalid("budget %s of %s is not in its rules", b.Denom, b.Scope)
		}
		if b.Available.IsPositive() && b.Available.Add(b.Reserved).GT(limit) {
			return invalid("budget %s of %.80q is over its capacity", b.Denom, b.Scope)
		}
	}
	if len(x.reserved) > 0 {
		return invalid("%d budgets that pending operations hold are missing", len(x.reserved))
	}
	return nil
}

func (h BudgetHold) validate() error {
	if err := ValidateOperation(h.Operation); err != nil {
		return err
	}
	if err := validateAsset(h.Denom, h.Amount); err != nil {
		return err
	}
	if len(h.Digest) != 32 {
		return invalid("budget hold %s has no digest", h.Operation)
	}
	if h.State < HoldState_HOLD_STATE_RESERVED || h.State > HoldState_HOLD_STATE_RELEASED {
		return invalid("budget hold %s has no state", h.Operation)
	}
	if len(h.Scopes) == 0 {
		return nil
	}
	// An operation charges only scopes that contain each other.
	applicable := Scopes(h.Scopes[len(h.Scopes)-1])
	return unique(Ceilings(), "budget hold scopes", h.Scopes, func(scope string) error {
		if !slices.Contains(applicable, scope) {
			return invalid("budget hold %s names unrelated scopes", h.Operation)
		}
		return nil
	})
}
