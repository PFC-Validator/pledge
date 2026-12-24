package types

import (
	sdkmath "cosmossdk.io/math"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

type usageKey struct{ mandate, denom string }

// DefaultGenesis is an empty module.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

// Validate checks every record and that the records agree with each other.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	administered := make(map[string]bool, len(g.Administrators))
	for _, a := range g.Administrators {
		if err := a.Validate(); err != nil {
			return err
		}
		if administered[a.Principal] {
			return invalid("%s has two administrators", a.Principal)
		}
		administered[a.Principal] = true
	}
	mandates := make(map[string]Mandate, len(g.Mandates))
	for _, m := range g.Mandates {
		if err := m.validate(); err != nil {
			return err
		}
		if _, ok := mandates[m.Id]; ok {
			return invalid("mandate %s appears twice", m.Id)
		}
		mandates[m.Id] = m
	}
	if err := g.validateVersions(mandates); err != nil {
		return err
	}
	return g.validateUsage(mandates)
}

// Validate checks that two accounts are named.
func (a Administrator) Validate() error {
	if _, err := pledgeway.Address("principal", a.Principal); err != nil {
		return err
	}
	if _, err := pledgeway.Address("administrator", a.Address); err != nil {
		return err
	}
	if a.Principal == a.Address {
		return invalid("a principal needs no entry to administer its own mandates")
	}
	return nil
}

func (m Mandate) validate() error {
	limits := Ceilings()
	if err := m.Terms.Validate(limits); err != nil {
		return err
	}
	_, id, err := m.Terms.SigningBytes()
	if err != nil {
		return err
	}
	if m.Id != id {
		return invalid("mandate %.80q does not match its terms, whose ID is %s", m.Id, id)
	}
	if _, err := pledgeway.Address("granted_by", m.GrantedBy); err != nil {
		return err
	}
	if m.GrantedHeight < 0 {
		return invalid("mandate %s has a negative height", id)
	}
	if !m.IsRevoked() {
		if m.RevokedHeight != 0 || m.RevokedReason != "" {
			return invalid("mandate %s stands and has a revocation", id)
		}
		return nil
	}
	if _, err := pledgeway.Address("revoked_by", m.RevokedBy); err != nil {
		return err
	}
	if m.RevokedHeight < m.GrantedHeight {
		return invalid("mandate %s was revoked before it was granted", id)
	}
	return limits.CheckReason(m.RevokedReason)
}

// validateVersions checks that each mandate's scopes only ever got narrower,
// from the granted one to the present one. Versions are listed in order.
func (g GenesisState) validateVersions(mandates map[string]Mandate) error {
	last := make(map[string]MandateVersion, len(mandates))
	for _, v := range g.Versions {
		m, ok := mandates[v.MandateId]
		if !ok {
			return invalid("version %d belongs to no mandate", v.Version)
		}
		if err := v.Scope.Validate(Ceilings()); err != nil {
			return err
		}
		if _, err := pledgeway.Address("changed_by", v.ChangedBy); err != nil {
			return err
		}
		was, ok := last[m.Id]
		if !ok {
			was = MandateVersion{Scope: m.Terms.Scope, Height: m.GrantedHeight}
		}
		if v.Version != was.Version+1 || v.Height < was.Height || v.Version == 1 && (!v.Scope.Equals(m.Terms.Scope) || v.ChangedBy != m.GrantedBy) {
			return invalid("the versions of mandate %s are not consecutive", m.Id)
		}
		if err := v.Scope.NarrowerThan(was.Scope); err != nil {
			return err
		}
		last[m.Id] = v
	}
	for _, m := range g.Mandates {
		if v := last[m.Id]; m.Version == 0 || v.Version != m.Version || !v.Scope.Equals(m.Scope) {
			return invalid("the scope of mandate %s is not its latest version", m.Id)
		}
	}
	return nil
}

// validateUsage adds up the intents of each mandate and asset.
func (g GenesisState) validateUsage(mandates map[string]Mandate) error {
	type sums struct{ spent, reserved sdkmath.Int }
	used := map[usageKey]sums{}
	delegations := make(map[string]Delegation, len(g.Delegations))
	for _, d := range g.Delegations {
		if err := intents.ValidateIntentID(d.IntentId); err != nil {
			return err
		}
		if _, ok := delegations[d.IntentId]; ok {
			return invalid("intent %s is delegated twice", d.IntentId)
		}
		delegations[d.IntentId] = d
		m, ok := mandates[d.MandateId]
		if !ok || m.Terms.Scope.limit(d.Denom).Denom == "" {
			return invalid("intent %s has no mandate for its asset", d.IntentId)
		}
		if d.Handler == "" || d.OpenedHeight < m.GrantedHeight || !inRange(d.Spent) || !inRange(d.Reserved) {
			return invalid("the delegation of intent %s is inconsistent", d.IntentId)
		}
		key := usageKey{d.MandateId, d.Denom}
		s, ok := used[key]
		if !ok {
			s = sums{sdkmath.ZeroInt(), sdkmath.ZeroInt()}
		}
		s.spent, s.reserved = s.spent.Add(d.Spent), s.reserved.Add(d.Reserved)
		// Checked at each step, so a long list cannot overflow the sums.
		if s.spent.Add(s.reserved).GT(m.Terms.Scope.limit(d.Denom).MaxTotal) {
			return invalid("mandate %s has used more than it allows", m.Id)
		}
		used[key] = s
	}
	seen := make(map[usageKey]bool, len(g.Usages))
	for _, u := range g.Usages {
		key := usageKey{u.MandateId, u.Denom}
		s, ok := used[key]
		if !ok || seen[key] || u.Spent.IsNil() || u.Reserved.IsNil() || !u.Spent.Equal(s.spent) || !u.Reserved.Equal(s.reserved) {
			return invalid("the usage of mandate %.80q does not match its intents", u.MandateId)
		}
		seen[key] = true
	}
	if len(seen) != len(used) {
		return invalid("a mandate's usage is missing")
	}
	return g.validateRemote(delegations)
}

func (g GenesisState) validateRemote(delegations map[string]Delegation) error {
	seen := make(map[string]bool, len(g.RemotePayments))
	for _, r := range g.RemotePayments {
		if err := policy.ValidateOperation(r.Operation); err != nil {
			return err
		}
		if seen[r.Operation] {
			return invalid("remote payment %s appears twice", r.Operation)
		}
		seen[r.Operation] = true
		d, ok := delegations[r.IntentId]
		if !ok || intents.ValidateQuantity(r.Amount) != nil || r.Amount.GT(d.Spent) {
			return invalid("remote payment %s is not part of an intent", r.Operation)
		}
		d.Spent = d.Spent.Sub(r.Amount)
		delegations[r.IntentId] = d
	}
	return nil
}

func inRange(i sdkmath.Int) bool { return !i.IsNil() && !i.IsNegative() && i.LTE(intents.MaxQuantity) }
