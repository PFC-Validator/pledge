package types

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"strings"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultGenesis has no sources.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

// Validate checks the sources and that the counters match the memberships.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	if len(g.Sources) > MaxSources {
		return invalid("there are at most %d sources", MaxSources)
	}
	sources := map[string]Source{}
	for _, s := range g.Sources {
		if err := s.Validate(); err != nil {
			return err
		}
		if _, ok := sources[s.Id]; ok {
			return invalid("source %s is repeated", s.Id)
		}
		sources[s.Id] = s
	}
	counted := map[string]SourceIndex{}
	for i, m := range g.Memberships {
		if err := m.validate(sources); err != nil {
			return err
		}
		var last *Membership
		if i > 0 {
			switch order := compareMemberships(g.Memberships[i-1], m); {
			case order > 0:
				return invalid("a membership of source %s is out of order", m.Source)
			case order == 0:
				last = &g.Memberships[i-1]
			}
		}
		n := counted[m.Source]
		n.Source, n.Index = m.Source, n.Index+1
		switch {
		case last == nil && !m.Listed:
			return invalid("record %s of source %s was removed before it was added", m.Record, m.Source)
		case last != nil && (m.AppliedHeight <= last.AppliedHeight || ComparePublications(m.Version, m.Publication, last.Version, last.Publication) <= 0):
			return invalid("record %s of source %s has changes out of order", m.Record, m.Source)
		case last != nil && last.Listed == m.Listed && last.Category == m.Category:
			return invalid("record %s of source %s has a change that changes nothing", m.Record, m.Source)
		}
		if m.Listed && (last == nil || !last.Listed) {
			n.Listed++
		} else if !m.Listed {
			n.Listed--
		}
		counted[m.Source] = n
	}
	seen := map[string]bool{}
	for _, n := range g.Indexes {
		if seen[n.Source] || n.Index == 0 || n != counted[n.Source] {
			return invalid("the index of source %.80q does not match its memberships", n.Source)
		}
		seen[n.Source] = true
	}
	if len(seen) != len(counted) {
		return invalid("a source with memberships has no index")
	}
	current := map[string]Checkpoint{}
	for i, c := range g.Checkpoints {
		s, ok := sources[c.Source]
		if !ok || c.Version == 0 || c.Version > s.Version || c.Publication == 0 || c.ConfirmedAt <= 0 || len(c.Evidence) != sha256.Size || c.Index > counted[c.Source].Index {
			return invalid("the checkpoint of source %.80q at %d does not fit its source", c.Source, c.AppliedHeight)
		}
		if err := validateVote(c.SignedHeight, c.AppliedHeight, c.Power, c.TotalPower); err != nil {
			return err
		}
		if !c.Updating && c.AppliedHeight != c.SignedHeight+1 {
			return invalid("the checkpoint of source %s signed at %d was applied at %d", c.Source, c.SignedHeight, c.AppliedHeight)
		}
		if i > 0 {
			if last := g.Checkpoints[i-1]; c.Source < last.Source ||
				c.Source == last.Source && (c.AppliedHeight <= last.AppliedHeight || ComparePublications(c.Version, c.Publication, last.Version, last.Publication) < 0 || c.Index < last.Index) {
				return invalid("the checkpoint of source %s at %d is repeated or out of order", c.Source, c.AppliedHeight)
			}
		}
		current[c.Source] = c
	}
	for i, l := range g.Loads {
		if err := l.validate(sources); err != nil {
			return err
		}
		if i > 0 && l.Source <= g.Loads[i-1].Source {
			return invalid("the load of source %s is repeated or out of order", l.Source)
		}
		if c, ok := current[l.Source]; ok && !c.Updating {
			return invalid("source %s cannot be complete while a batch is loading", l.Source)
		}
	}
	for _, s := range g.Sources {
		if c, ok := current[s.Id]; ok && !c.Updating && c.Index != counted[s.Id].Index {
			return invalid("source %s has changes that its last checkpoint does not cover", s.Id)
		}
	}
	return nil
}

// compareMemberships returns zero for two changes of the same membership.
func compareMemberships(a, b Membership) int {
	return cmp.Or(strings.Compare(a.Source, b.Source), strings.Compare(WalletKey(a.Network, a.Address), WalletKey(b.Network, b.Address)),
		strings.Compare(a.Record, b.Record))
}

func (m Membership) validate(sources map[string]Source) error {
	s, ok := sources[m.Source]
	if !ok || m.Version == 0 || m.Version > s.Version || m.Publication == 0 || len(m.Evidence) != sha256.Size || len(m.VoteDigest) != sha256.Size {
		return invalid("record %.80q of source %.80q has no source or no evidence", m.Record, m.Source)
	}
	if err := validateWallet(m.Network, m.Address); err != nil {
		return err
	}
	if err := pledgeway.ValidateID(m.Record, maxLabel); err != nil {
		return err
	}
	if m.Listed {
		if err := pledgeway.ValidateID(m.Category, maxLabel); err != nil {
			return err
		}
	} else if m.Category != "" {
		return invalid("the removal of record %s has a category", m.Record)
	}
	return validateVote(m.SignedHeight, m.AppliedHeight, m.Power, m.TotalPower)
}

func validateVote(signed, applied, power, total int64) error {
	if signed <= 0 || applied <= signed || power <= 0 || power > total {
		return invalid("heights %d and %d or powers %d and %d are inconsistent", signed, applied, power, total)
	}
	return nil
}

// Same reports whether a change would leave the membership as it is. The zero
// membership was never listed.
func (m Membership) Same(c Change) bool {
	if c.Operation == Operation_OPERATION_REMOVE {
		return !m.Listed
	}
	return m.Listed && m.Category == c.Category && bytes.Equal(m.Address, c.Address)
}
