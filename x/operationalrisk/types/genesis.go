package types

import (
	"bytes"
	"slices"

	sdkmath "cosmossdk.io/math"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultGenesis is a module with parameters and no scopes.
func DefaultGenesis() *GenesisState {
	return &GenesisState{Params: DefaultParams(), NextIncidentId: 1, NextRecoveryId: 1}
}

type named struct{ scope, name string }

// genesisIndex holds what the later parts of a genesis state refer to. Its
// maps are only looked up.
type genesisIndex struct {
	scopes   map[string]Scope
	versions map[string][]ScopeVersion
	// reserved and open sum up the reservations of the operations.
	reserved  map[named]sdkmath.Int
	open      map[string]uint64
	incidents map[uint64]Incident
}

func (x genesisIndex) current(scope string) ScopeVersion {
	return x.versions[scope][x.scopes[scope].Version-1]
}

// Validate checks every record and what the records say about each other.
// Records may be larger than the current parameters allow, since those may
// have been lowered, but not larger than the ceilings.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	x := genesisIndex{
		scopes: map[string]Scope{}, versions: map[string][]ScopeVersion{}, reserved: map[named]sdkmath.Int{},
		open: map[string]uint64{}, incidents: map[uint64]Incident{},
	}
	for _, check := range []func(*genesisIndex) error{
		g.validateScopes, g.validatePending, g.validateSignals, g.validateOperations, g.validateUsages,
		g.validateIncidents, g.validateRecoveries, g.validateDue,
	} {
		if err := check(&x); err != nil {
			return err
		}
	}
	return nil
}

// LatestHeight is the last height the state speaks of as past.
func (g GenesisState) LatestHeight() int64 {
	var h int64
	for _, s := range g.Scopes {
		h = max(h, s.StateHeight, s.LastTripHeight, s.CreatedHeight)
	}
	for _, v := range g.Versions {
		h = max(h, v.EffectiveHeight)
	}
	for _, p := range g.PendingVersions {
		h = max(h, p.ProposedHeight)
	}
	for _, r := range g.SignalRecords {
		h = max(h, r.AcceptedHeight)
	}
	for _, o := range g.Operations {
		h = max(h, o.Height, o.ClosedHeight)
	}
	for _, r := range g.Reconciliations {
		h = max(h, r.RecordedHeight)
	}
	for _, r := range g.Recoveries {
		h = max(h, r.RequestedHeight, r.ClosedHeight)
	}
	return h
}

func (g GenesisState) validateScopes(x *genesisIndex) error {
	for _, s := range g.Scopes {
		if _, _, err := ParseScope(s.Id); err != nil {
			return err
		}
		if _, err := pledgeway.Address("scope owner", s.Owner); err != nil {
			return err
		}
		if _, repeated := x.scopes[s.Id]; repeated || !validState(s.State) || s.Version == 0 ||
			s.Appointment < Appointment_APPOINTMENT_NAMESPACE || s.Appointment > Appointment_APPOINTMENT_GOVERNANCE ||
			min(s.CreatedHeight, s.StateHeight, s.LastTripHeight) < 0 {
			return invalid("scope %s is repeated or has an invalid state, version, appointment or height", s.Id)
		}
		x.scopes[s.Id] = s
	}
	for _, v := range g.Versions {
		s, ok := x.scopes[v.Scope]
		if !ok || v.Version != uint64(len(x.versions[v.Scope]))+1 || v.Version > s.Version || v.EffectiveHeight < 0 {
			return invalid("versions of scope %.80q must be 1, 2, 3 and so on in order up to the scope's own, and %d is out of place", v.Scope, v.Version)
		}
		if err := v.validateStored(s.Owner); err != nil {
			return err
		}
		x.versions[v.Scope] = append(x.versions[v.Scope], v)
	}
	for _, s := range g.Scopes {
		if uint64(len(x.versions[s.Id])) != s.Version {
			return invalid("scope %s has no version %d", s.Id, s.Version)
		}
	}
	for _, s := range g.Scopes {
		depth := 1
		for id := x.current(s.Id).Parent; id != ""; depth++ {
			if _, ok := x.scopes[id]; !ok || depth >= MaxDepth {
				return invalid("the parents of scope %s are missing, circular or too many", s.Id)
			}
			id = x.current(id).Parent
		}
	}
	return nil
}

// validateStored checks a version that this module has completed.
func (v ScopeVersion) validateStored(owner string) error {
	if err := v.Validate(Ceilings(), owner); err != nil {
		return err
	}
	for _, s := range v.Signals {
		if s.Stream == 0 || s.Stream > v.Version {
			return invalid("signal %s of scope %s version %d has no valid stream", s.Name, v.Scope, v.Version)
		}
	}
	return nil
}

func (g GenesisState) validatePending(x *genesisIndex) error {
	seen := map[string]bool{}
	for _, p := range g.PendingVersions {
		s, ok := x.scopes[p.Next.Scope]
		if !ok || seen[s.Id] || p.Next.Version != s.Version+1 || p.ProposedHeight < 0 || p.Next.EffectiveHeight < p.ProposedHeight {
			return invalid("the waiting version of scope %.80q is repeated or out of place", p.Next.Scope)
		}
		seen[s.Id] = true
		if err := p.Next.validateStored(s.Owner); err != nil {
			return err
		}
		commitment, err := p.Next.Commitment(s.ChainId)
		if err != nil {
			return err
		}
		current := x.current(s.Id)
		if !bytes.Equal(commitment, p.Commitment) || !slices.Equal(Loosens(current, p.Next), p.Loosens) || RolesChanged(current, p.Next) != p.RolesChanged {
			return invalid("the waiting version of scope %s does not match its commitment or its effect", s.Id)
		}
		for i, a := range p.Approvals {
			if !current.Recovery.IsAuthority(a) || slices.Contains(p.Approvals[:i], a) {
				return invalid("the waiting version of scope %s has an invalid approval by %.90q", s.Id, a)
			}
		}
	}
	return nil
}

func (g GenesisState) validateSignals(x *genesisIndex) error {
	type stream struct {
		named
		stream uint64
	}
	last, count := map[stream]uint64{}, map[stream]uint32{}
	for _, r := range g.SignalRecords {
		o := r.Observation
		s, ok := x.scopes[r.Scope]
		if !ok || r.Stream == 0 || r.Stream > s.Version {
			return invalid("an observation of %.80q belongs to no scope or stream", o.Signal)
		}
		if err := o.Validate(); err != nil {
			return err
		}
		signal, ok := x.versions[r.Scope][r.Stream-1].Signal(o.Signal)
		if !ok || signal.Producer != r.Producer || signal.Source != r.Source || signal.SchemaVersion != o.SchemaVersion || signal.Unit != o.Unit || r.AcceptedHeight < 0 {
			return invalid("an observation of %s in scope %s does not match its stream", o.Signal, r.Scope)
		}
		digest, err := o.Digest(s.ChainId, r.Scope, r.Stream)
		if err != nil {
			return err
		}
		found := false
		for i, d := range r.Digests {
			found = found || bytes.Equal(d, digest)
			if len(d) != len(digest) || i > 0 && bytes.Compare(r.Digests[i-1], d) >= 0 {
				return invalid("the digests of %s revision %d are not sorted hashes", o.Signal, o.Revision)
			}
		}
		if !found || len(r.Digests) > MaxConflicts {
			return invalid("the digests of %s revision %d do not name the observation", o.Signal, o.Revision)
		}
		key := stream{named{r.Scope, o.Signal}, r.Stream}
		if o.Revision <= last[key] {
			return invalid("revisions of %s in scope %s must be in order without repeats", o.Signal, r.Scope)
		}
		last[key] = o.Revision
		count[key]++
	}
	for _, s := range g.Streams {
		key := stream{named{s.Scope, s.Signal}, s.Stream}
		if s.Retained == 0 || last[key] != s.Revision || count[key] != s.Retained {
			return invalid("stream %s of scope %.80q does not match its observations", s.Signal, s.Scope)
		}
		delete(last, key)
	}
	if len(last) > 0 {
		return invalid("%d streams of observations are missing or repeated", len(last))
	}
	return nil
}

func (g GenesisState) validateOperations(x *genesisIndex) error {
	type id struct{ scope, action, operation string }
	seen, legs := map[id]bool{}, map[named]bool{}
	for _, o := range g.Operations {
		s, ok := x.scopes[o.Scope]
		if !ok || seen[id{o.Scope, o.Action, o.Operation}] || o.ScopeVersion == 0 || o.ScopeVersion > s.Version || len(o.Digest) != 32 || o.Height < 0 {
			return invalid("operation %.80q is repeated or has no valid scope, version, digest or height", o.Operation)
		}
		seen[id{o.Scope, o.Action, o.Operation}] = true
		if err := checkName("action", o.Action); err != nil {
			return err
		}
		if err := checkText("operation", o.Operation, MaxOperationLength); err != nil {
			return err
		}
		if err := o.Handler.Validate(); err != nil {
			return err
		}
		if err := o.validateOutcome(); err != nil {
			return err
		}
		if o.Leg != "" {
			if legs[named{o.Scope, o.Leg}] {
				return invalid("leg %s of scope %s is reserved twice", o.Leg, o.Scope)
			}
			legs[named{o.Scope, o.Leg}] = true
		}
		open := o.State == OperationState_OPERATION_STATE_RESERVED
		if open {
			x.open[o.Scope]++
		}
		for i, c := range o.Charges {
			if slices.ContainsFunc(o.Charges[:i], func(p Charge) bool { return p.Budget == c.Budget }) || !inRange(c.Amount) {
				return invalid("operation %s charges budget %s twice or an invalid amount", o.Operation, c.Budget)
			}
			key := named{o.Scope, c.Budget}
			total, ok := x.reserved[key]
			if !ok {
				total = sdkmath.ZeroInt()
			}
			if open {
				total = total.Add(c.Amount)
			}
			x.reserved[key] = total
		}
	}
	for _, s := range g.Scopes {
		if s.OpenReservations != x.open[s.Id] {
			return invalid("scope %s counts %d open reservations and has %d", s.Id, s.OpenReservations, x.open[s.Id])
		}
	}
	return nil
}

func (o Operation) validateOutcome() error {
	async := o.State != OperationState_OPERATION_STATE_CONSUMED
	closed := o.State == OperationState_OPERATION_STATE_COMMITTED || o.State == OperationState_OPERATION_STATE_RELEASED
	released := o.State == OperationState_OPERATION_STATE_RELEASED
	if o.State < OperationState_OPERATION_STATE_CONSUMED || o.State > OperationState_OPERATION_STATE_RELEASED {
		return invalid("operation %s has unknown state %s", o.Operation, o.State)
	}
	if async {
		if err := (Request{Leg: o.Leg, EvidenceRule: o.EvidenceRule}).ValidateAsync(); err != nil {
			return err
		}
	} else if o.Leg != "" || o.EvidenceRule != "" {
		return invalid("operation %s was not a reservation and has a leg or an evidence rule", o.Operation)
	}
	if closed {
		s := Settlement{Scope: o.Scope, Action: o.Action, Operation: o.Operation, Evidence: o.Evidence, Cause: o.Cause}
		if err := s.Validate(released); err != nil {
			return err
		}
		if o.ClosedHeight < o.Height {
			return invalid("operation %s ended before it began", o.Operation)
		}
	} else if len(o.Evidence) > 0 || o.Cause != 0 || o.ClosedHeight != 0 {
		return invalid("operation %s has an outcome in state %s", o.Operation, o.State)
	}
	return nil
}

func (g GenesisState) validateUsages(x *genesisIndex) error {
	seen := map[named]bool{}
	for _, u := range g.Usages {
		key := named{u.Scope, u.Budget}
		if _, ok := x.scopes[u.Scope]; !ok || seen[key] || u.BucketWidth == 0 || u.Window == 0 || u.Window > MaxSeconds || !inRange(u.Reserved) ||
			u.Algorithm < WindowAlgorithm_WINDOW_ALGORITHM_ROLLING || u.Algorithm > WindowAlgorithm_WINDOW_ALGORITHM_FIXED ||
			u.Unit < WindowUnit_WINDOW_UNIT_BLOCKS || u.Unit > WindowUnit_WINDOW_UNIT_SECONDS {
			return invalid("the use of budget %.80q in scope %.80q is repeated or invalid", u.Budget, u.Scope)
		}
		seen[key] = true
		if len(u.Buckets) > ceilBuckets {
			return invalid("budget %s of scope %s has too many buckets", u.Budget, u.Scope)
		}
		for i, b := range u.Buckets {
			if b.Used.IsNil() || !b.Used.IsPositive() || b.Used.GT(maxTaken) || i > 0 && b.Index <= u.Buckets[i-1].Index {
				return invalid("the buckets of budget %s in scope %s are not in order or not positive", u.Budget, u.Scope)
			}
		}
		// The current version must describe the window the use is counted in.
		if b, ok := x.current(u.Scope).Budget(u.Budget); ok &&
			(b.Algorithm != u.Algorithm || b.Unit != u.Unit || b.Window != u.Window || b.BucketWidth != u.BucketWidth) {
			return invalid("the use of budget %s in scope %s is counted in another window", u.Budget, u.Scope)
		}
		reserved, charged := x.reserved[key]
		if !charged || !reserved.Equal(u.Reserved) {
			return invalid("budget %s of scope %s holds %s, which its reservations do not explain", u.Budget, u.Scope, u.Reserved)
		}
		delete(x.reserved, key)
	}
	if len(x.reserved) > 0 {
		return invalid("%d budgets were charged and have no record of use", len(x.reserved))
	}
	marked := map[named]bool{}
	for _, r := range g.Reached {
		key := named{r.Scope, r.Trigger}
		_, ok := x.scopes[r.Scope]
		if !ok || marked[key] || r.Measured.IsNil() || r.Measured.IsNegative() || r.Measured.GT(maxTaken) {
			return invalid("the mark of trigger %.80q is repeated or invalid", r.Trigger)
		}
		if t, ok := x.current(r.Scope).Trigger(r.Trigger); !ok || t.Kind != TriggerKind_TRIGGER_KIND_BUDGET {
			return invalid("scope %s has no budget trigger %.80q", r.Scope, r.Trigger)
		}
		marked[key] = true
	}
	return nil
}

func (g GenesisState) validateIncidents(x *genesisIndex) error {
	last := map[string]uint64{}
	for _, i := range g.Incidents {
		s, ok := x.scopes[i.Scope]
		if !ok || i.Id == 0 || i.Id >= g.NextIncidentId || x.incidents[i.Id].Id != 0 || i.Id <= last[i.Scope] || i.Height < 0 || i.Height > s.LastTripHeight {
			return invalid("incident %d is repeated or out of order, or has no scope", i.Id)
		}
		if i.Kind < IncidentKind_INCIDENT_KIND_TRIGGER || i.Kind > IncidentKind_INCIDENT_KIND_GUARDIAN || !validState(i.PriorState) ||
			!validState(i.TargetState) || i.TargetState == State_STATE_NORMAL || i.ScopeVersion == 0 || i.ScopeVersion > s.Version || i.Measured.IsNil() {
			return invalid("incident %d has an invalid kind, state or version", i.Id)
		}
		active := slices.Contains(s.ActiveIncidents, i.Id)
		if active == (i.ClearedHeight != 0) || active && i.TargetState > s.State {
			return invalid("incident %d of scope %s contradicts the scope's state", i.Id, s.Id)
		}
		x.incidents[i.Id], last[i.Scope] = i, i.Id
	}
	for _, s := range g.Scopes {
		if s.LastIncident != last[s.Id] || s.State != State_STATE_NORMAL && s.LastIncident == 0 {
			return invalid("scope %s does not match its incidents", s.Id)
		}
		for i, id := range s.ActiveIncidents {
			if x.incidents[id].Scope != s.Id || i > 0 && id <= s.ActiveIncidents[i-1] {
				return invalid("scope %s names incident %d, which is unknown or out of order", s.Id, id)
			}
		}
	}
	return nil
}

func (g GenesisState) validateRecoveries(x *genesisIndex) error {
	reconciled := map[string]bool{}
	for _, r := range g.Reconciliations {
		s, ok := x.scopes[r.Scope]
		if !ok || reconciled[r.Scope] || r.LastIncident > s.LastIncident || r.SnapshotHeight < 0 || r.SnapshotHeight > r.RecordedHeight {
			return invalid("the reconciliation of scope %.80q is repeated or invalid", r.Scope)
		}
		if err := CheckCommitment(r.Commitment); err != nil {
			return err
		}
		reconciled[r.Scope] = true
	}
	pending, last := map[string]uint64{}, uint64(0)
	recovered := map[uint64]string{}
	for _, r := range g.Recoveries {
		s, ok := x.scopes[r.Scope]
		if !ok || r.Id <= last || r.Id >= g.NextRecoveryId || !validState(r.FromState) || !validState(r.TargetState) || r.TargetState >= r.FromState ||
			r.RequestedHeight < 0 || r.EarliestHeight <= r.RequestedHeight || r.ExpiryHeight <= r.EarliestHeight ||
			r.State < RecoveryState_RECOVERY_STATE_PENDING || r.State > RecoveryState_RECOVERY_STATE_LAPSED || r.ScopeVersion == 0 || r.ScopeVersion > s.Version {
			return invalid("recovery %d is out of order or invalid", r.Id)
		}
		last = r.Id
		for i, a := range r.Approvals {
			if a.ScopeVersion == 0 || a.ScopeVersion > s.Version || !x.versions[r.Scope][a.ScopeVersion-1].Recovery.IsAuthority(a.Member) ||
				slices.ContainsFunc(r.Approvals[:i], func(o Approval) bool { return o.Member == a.Member }) {
				return invalid("recovery %d has an invalid approval by %.90q", r.Id, a.Member)
			}
		}
		switch r.State {
		case RecoveryState_RECOVERY_STATE_PENDING:
			if pending[r.Scope] != 0 || r.FromState != s.State || r.ClosedHeight != 0 {
				return invalid("scope %s has two open recoveries, or one from another state", s.Id)
			}
			pending[r.Scope] = r.Id
		case RecoveryState_RECOVERY_STATE_FINALIZED:
			recovered[r.Id] = r.Scope
		}
	}
	for _, s := range g.Scopes {
		if s.PendingRecovery != pending[s.Id] {
			return invalid("scope %s names open recovery %d, not %d", s.Id, s.PendingRecovery, pending[s.Id])
		}
	}
	for _, i := range g.Incidents {
		if i.ClearedHeight != 0 && recovered[i.Recovery] != i.Scope {
			return invalid("incident %d was cleared by no recovery", i.Id)
		}
	}
	return nil
}

func (g GenesisState) validateDue(x *genesisIndex) error {
	for _, d := range g.Due {
		if _, ok := x.scopes[d.Scope]; !ok || d.Height < 0 {
			return invalid("scope %.80q is due at height %d and does not exist", d.Scope, d.Height)
		}
	}
	return nil
}
