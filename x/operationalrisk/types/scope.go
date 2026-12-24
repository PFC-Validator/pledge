package types

import (
	"regexp"
	"slices"
	"strings"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// Scope types.
const (
	TypePool                = "pool"
	TypeMarket              = "market"
	TypeVault               = "vault"
	TypeRoute               = "route"
	TypeIntermediateAccount = "intermediate_account"
	TypeService             = "service"
)

var scopeTypes = []string{TypePool, TypeMarket, TypeVault, TypeRoute, TypeIntermediateAccount, TypeService}

const (
	// InboundPrefix starts the name of every action that only takes money in.
	// Nothing in this module can stop one.
	InboundPrefix = "inbound."
	// ActionReceive takes in a verified collection, repayment or refund.
	ActionReceive = InboundPrefix + "receive"
	// ActionRecord records the receipt of one.
	ActionRecord = InboundPrefix + "record"

	// EventVersion is the version of the module's events.
	EventVersion = 1
)

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// ScopeID joins a type and an object ID, "namespace/instance".
func ScopeID(scopeType, ref string) string { return scopeType + "/" + ref }

// ParseScope splits a scope ID into its type and object ID.
func ParseScope(id string) (scopeType, ref string, err error) {
	scopeType, ref, _ = strings.Cut(id, "/")
	if !slices.Contains(scopeTypes, scopeType) {
		return "", "", invalid("scope %.80q must be <type>/<namespace>/<instance> with one of the types %s", id, strings.Join(scopeTypes, ", "))
	}
	_, _, err = pledgeway.ParseRef(ref, MaxIDLength)
	return scopeType, ref, err
}

// checkName checks the name of an action, budget, signal, trigger or rule.
func checkName(field, name string) error {
	if len(name) > maxNameLength || !namePattern.MatchString(name) {
		return invalid("%s %.80q must be 1 to %d lower-case letters, digits, '.', '_' or '-'", field, name, maxNameLength)
	}
	return nil
}

// checkText checks an identifier that another system made.
func checkText(field, text string, limit int) error {
	if text == "" || len(text) > limit {
		return invalid("%s must be 1 to %d characters", field, limit)
	}
	for _, c := range []byte(text) {
		if c <= ' ' || c > '~' {
			return invalid("%s must be printable ASCII without spaces", field)
		}
	}
	return nil
}

func checkHash(field string, hash []byte) error {
	if len(hash) == 0 || len(hash) > MaxHashLength {
		return invalid("%s must be 1 to %d bytes", field, MaxHashLength)
	}
	return nil
}

func validState(s State) bool { return s >= State_STATE_NORMAL && s <= State_STATE_HALTED }

// Validate checks a handler's form.
func (h Handler) Validate() error {
	if _, err := pledgeway.Address("handler address", h.Address); err != nil {
		return err
	}
	return checkText("handler code", h.Code, MaxIDLength)
}

// Permits reports whether the action may run in a state.
func (a Action) Permits(s State) bool { return slices.Contains(a.Permitted, s) }

// Find helpers. The lists are short and bounded.

func (v ScopeVersion) Action(name string) (Action, bool) {
	return find(v.Actions, func(a Action) bool { return a.Name == name })
}

// Canonical is the name an action's records are kept under. An action that no
// longer exists keeps its own, so that its reservations can still end.
func (v ScopeVersion) Canonical(name string) string {
	if a, ok := v.Action(name); ok {
		return a.Canonical
	}
	return name
}

func (v ScopeVersion) Budget(id string) (Budget, bool) {
	return find(v.Budgets, func(b Budget) bool { return b.Id == id })
}

func (v ScopeVersion) Signal(name string) (Signal, bool) {
	return find(v.Signals, func(s Signal) bool { return s.Name == name })
}

func (v ScopeVersion) Trigger(id string) (Trigger, bool) {
	return find(v.Triggers, func(t Trigger) bool { return t.Id == id })
}

func find[T any](list []T, match func(T) bool) (T, bool) {
	if i := slices.IndexFunc(list, match); i >= 0 {
		return list[i], true
	}
	var none T
	return none, false
}

// Accepts reports whether a caller is the handler or a verifier, running the
// registered code.
func (v ScopeVersion) Accepts(caller Handler) bool {
	return caller.Code != "" && (caller == v.Handler || slices.Contains(v.Verifiers, caller))
}

// IsAuthority reports whether who may approve a recovery.
func (r RecoveryRule) IsAuthority(who string) bool { return slices.Contains(r.Authority, who) }

// Requires reports whether the scope depends on the signal.
func (s Signal) Requires() bool { return s.StaleState > State_STATE_NORMAL }

// sameStream reports whether two signals continue one stream.
func (s Signal) sameStream(o Signal) bool {
	return s.Name == o.Name && s.SchemaVersion == o.SchemaVersion && s.Unit == o.Unit && s.Producer == o.Producer && s.Source == o.Source
}

// Complete fills in what a request may leave out and overwrites what this
// module assigns. old is the version being replaced, or nil.
func (v ScopeVersion) Complete(old *ScopeVersion) ScopeVersion {
	v.Version = 1
	if old != nil {
		v.Version = old.Version + 1
	}
	v.Actions, v.Budgets = slices.Clone(v.Actions), slices.Clone(v.Budgets)
	v.Signals, v.Triggers = slices.Clone(v.Signals), slices.Clone(v.Triggers)
	for i := range v.Actions {
		a := &v.Actions[i]
		if a.Canonical == "" {
			a.Canonical = a.Name
		}
		a.Permitted = slices.Clone(a.Permitted)
		slices.Sort(a.Permitted)
	}
	for i := range v.Budgets {
		b := &v.Budgets[i]
		setZero(&b.Capacity)
		setZero(&b.MaxPerOperation)
		setZero(&b.MaxBoundaryBurst)
	}
	for i := range v.Triggers {
		setZero(&v.Triggers[i].Bound)
		setZero(&v.Triggers[i].ClearBound)
	}
	for i := range v.Signals {
		s := &v.Signals[i]
		s.Stream = v.Version
		if old == nil {
			continue
		}
		if was, ok := old.Signal(s.Name); ok && was.sameStream(*s) {
			s.Stream = was.Stream
		}
	}
	return v
}

func setZero(i *sdkmath.Int) {
	if i.IsNil() {
		*i = sdkmath.ZeroInt()
	}
}

// Validate checks a complete version on its own. owner is the scope's
// application owner.
func (v ScopeVersion) Validate(p Params, owner string) error {
	scopeType, _, err := ParseScope(v.Scope)
	if err != nil {
		return err
	}
	if v.EventVersion != EventVersion {
		return invalid("event_version must be %d", EventVersion)
	}
	if v.Parent != "" {
		if _, _, err := ParseScope(v.Parent); err != nil {
			return err
		}
	}
	for _, l := range []struct {
		name string
		n    int
	}{
		{"verifiers", len(v.Verifiers)}, {"actions", len(v.Actions)}, {"budgets", len(v.Budgets)},
		{"signals", len(v.Signals)}, {"triggers", len(v.Triggers)}, {"authority", len(v.Recovery.Authority)},
	} {
		if err := p.checkList(l.name, l.n); err != nil {
			return err
		}
	}
	for _, check := range []func(Params) error{v.validateBudgets, v.validateSignals, v.validateTriggers, v.validateActions} {
		if err := check(p); err != nil {
			return err
		}
	}
	if scopeType == TypeVault || scopeType == TypeRoute {
		for _, name := range []string{ActionReceive, ActionRecord} {
			if _, ok := v.Action(name); !ok {
				return invalid("a %s scope must permit %s in every state", scopeType, name)
			}
		}
	}
	return v.validateParties(p, owner)
}

func (v ScopeVersion) validateParties(p Params, owner string) error {
	handlers := append([]Handler{v.Handler}, v.Verifiers...)
	for i, h := range handlers {
		if err := h.Validate(); err != nil {
			return err
		}
		if slices.Contains(handlers[:i], h) {
			return invalid("handler %s is named twice", h.Address)
		}
	}
	r := v.Recovery
	for _, f := range []struct{ name, address string }{{"guardian", r.Guardian}, {"requester", r.Requester}, {"reconciler", r.Reconciler}} {
		if _, err := pledgeway.Address(f.name, f.address); err != nil {
			return err
		}
	}
	// The authority has to be independent of everyone whose work it judges.
	apart := []string{owner, r.Guardian, r.Requester, r.Reconciler}
	for _, h := range handlers {
		apart = append(apart, h.Address)
	}
	for i, a := range r.Authority {
		if _, err := pledgeway.Address("authority", a); err != nil {
			return err
		}
		if slices.Contains(r.Authority[:i], a) {
			return invalid("authority names %s twice", a)
		}
		if slices.Contains(apart, a) {
			return invalid("authority member %s is also the owner, guardian, requester, reconciler or handler", a)
		}
	}
	if r.Threshold == 0 || int(r.Threshold) > len(r.Authority) {
		return invalid("threshold must be 1 to the number of authority members, %d", len(r.Authority))
	}
	if r.DelayBlocks == 0 || r.ExpiryBlocks <= r.DelayBlocks || r.ExpiryBlocks > p.MaxDelayBlocks || r.MinBlocksSinceTrip > p.MaxDelayBlocks {
		return invalid("delay_blocks must be positive and below expiry_blocks, and no recovery time may be over %d", p.MaxDelayBlocks)
	}
	return nil
}

func (v ScopeVersion) validateActions(p Params) error {
	if len(v.Actions) == 0 {
		return invalid("a scope needs at least one action")
	}
	for i, a := range v.Actions {
		if err := checkName("action", a.Name); err != nil {
			return err
		}
		if err := checkName("canonical action", a.Canonical); err != nil {
			return err
		}
		for _, b := range v.Actions[:i] {
			if a.Name == b.Name || a.Canonical == b.Canonical {
				return invalid("action %s or its canonical name is used twice", a.Name)
			}
		}
		// Sorted, the states have to be the first ones without a gap.
		for j, s := range a.Permitted {
			if s != State(j)+State_STATE_NORMAL || !validState(s) {
				return invalid("action %s is permitted in %s, so it must be permitted once in every less restrictive state", a.Name, s)
			}
		}
		if err := p.checkList("action budgets", len(a.Budgets)); err != nil {
			return err
		}
		for j, id := range a.Budgets {
			if _, ok := v.Budget(id); !ok || slices.Contains(a.Budgets[:j], id) {
				return invalid("budget %.80q of action %s is unknown or named twice", id, a.Name)
			}
		}
		if inbound(a.Name) != inbound(a.Canonical) {
			return invalid("action %s and its canonical name must both be inbound or neither", a.Name)
		}
		if inbound(a.Name) && (!a.Permits(State_STATE_HALTED) || len(a.Budgets) > 0) {
			return invalid("inbound action %s must be permitted in every state and have no budget", a.Name)
		}
	}
	return nil
}

func inbound(action string) bool { return strings.HasPrefix(action, InboundPrefix) }

func (v ScopeVersion) validateBudgets(p Params) error {
	for i, b := range v.Budgets {
		if err := checkName("budget", b.Id); err != nil {
			return err
		}
		if slices.ContainsFunc(v.Budgets[:i], func(o Budget) bool { return o.Id == b.Id }) {
			return invalid("budget %s is defined twice", b.Id)
		}
		if err := b.validate(p); err != nil {
			return err
		}
	}
	return nil
}

func (b Budget) validate(p Params) error {
	if b.ApplicationDefined {
		if err := checkName("measure", b.Measure); err != nil {
			return err
		}
	} else if err := sdk.ValidateDenom(b.Measure); err != nil {
		return invalid("%v", err)
	}
	if !inRange(b.Capacity) || !b.Capacity.IsPositive() || !inRange(b.MaxPerOperation) {
		return invalid("budget %s needs a positive capacity and a max_per_operation of zero or more, both at most 2^128", b.Id)
	}
	if b.Refill != RefillRule_REFILL_RULE_EXPIRY {
		return invalid("budget %s has unknown refill rule %s", b.Id, b.Refill)
	}
	longest := uint64(MaxBlocks)
	switch b.Unit {
	case WindowUnit_WINDOW_UNIT_BLOCKS:
	case WindowUnit_WINDOW_UNIT_SECONDS:
		longest = MaxSeconds
	default:
		return invalid("budget %s has unknown window unit %s", b.Id, b.Unit)
	}
	if b.BucketWidth == 0 || b.Window == 0 || b.Window > longest || b.Window%b.BucketWidth != 0 {
		return invalid("the window of budget %s must be a multiple of its bucket width and at most %d", b.Id, longest)
	}
	burst := b.Capacity
	switch b.Algorithm {
	case WindowAlgorithm_WINDOW_ALGORITHM_ROLLING:
		if b.Window/b.BucketWidth+1 > uint64(p.MaxBuckets) {
			return invalid("the window of budget %s has more than %d buckets", b.Id, p.MaxBuckets)
		}
	case WindowAlgorithm_WINDOW_ALGORITHM_FIXED:
		if b.BucketWidth != b.Window {
			return invalid("the fixed window of budget %s must be one bucket", b.Id)
		}
		burst = burst.MulRaw(2)
	default:
		return invalid("budget %s has unknown window algorithm %s", b.Id, b.Algorithm)
	}
	if b.MaxBoundaryBurst.IsNil() || b.MaxBoundaryBurst.LT(burst) || b.MaxBoundaryBurst.GT(maxAmount.MulRaw(2)) {
		return invalid("budget %s can let %s pass within one window's length, which max_boundary_burst must accept", b.Id, burst)
	}
	return nil
}

func (v ScopeVersion) validateSignals(p Params) error {
	for i, s := range v.Signals {
		if err := checkName("signal", s.Name); err != nil {
			return err
		}
		if slices.ContainsFunc(v.Signals[:i], func(o Signal) bool { return o.Name == s.Name }) {
			return invalid("signal %s is defined twice", s.Name)
		}
		if _, err := pledgeway.Address("producer", s.Producer); err != nil {
			return err
		}
		if err := checkText("source", s.Source, MaxIDLength); err != nil {
			return err
		}
		if err := checkText("unit", s.Unit, MaxIDLength); err != nil {
			return err
		}
		if s.SchemaVersion == 0 || s.MaxAgeSeconds == 0 || s.MaxAgeSeconds > MaxSeconds || s.MaxFutureSkewSeconds > MaxSeconds {
			return invalid("signal %s needs a schema_version and a max_age_seconds, and no time may be over %d", s.Name, MaxSeconds)
		}
		if s.History == 0 || s.History > p.MaxHistory {
			return invalid("signal %s must keep 1 to %d observations", s.Name, p.MaxHistory)
		}
		if !validState(s.StaleState) || !validState(s.ConflictState) || s.ConflictState == State_STATE_NORMAL {
			return invalid("signal %s needs a stale_state and a restrictive conflict_state", s.Name)
		}
		if max(s.StaleState, s.ConflictState) == State_STATE_HALTED && !s.ExitsUnsafe {
			return invalid("signal %s can only halt the scope if exits_unsafe declares why", s.Name)
		}
	}
	return nil
}

func (v ScopeVersion) validateTriggers(Params) error {
	for i, t := range v.Triggers {
		if err := checkName("trigger", t.Id); err != nil {
			return err
		}
		if slices.ContainsFunc(v.Triggers[:i], func(o Trigger) bool { return o.Id == t.Id }) {
			return invalid("trigger %s is defined twice", t.Id)
		}
		if err := v.validateTrigger(t); err != nil {
			return err
		}
	}
	return nil
}

func (v ScopeVersion) validateTrigger(t Trigger) error {
	if t.TargetState <= State_STATE_NORMAL || !validState(t.TargetState) {
		return invalid("trigger %s needs a restrictive target_state", t.Id)
	}
	if t.TargetState == State_STATE_HALTED && !t.ExitsUnsafe {
		return invalid("trigger %s can only halt the scope if exits_unsafe declares why", t.Id)
	}
	needs := []string{t.Signal}
	switch t.Kind {
	case TriggerKind_TRIGGER_KIND_ABOVE, TriggerKind_TRIGGER_KIND_BELOW, TriggerKind_TRIGGER_KIND_AGE:
	case TriggerKind_TRIGGER_KIND_DIVERGENCE:
		needs = append(needs, t.Reference)
	case TriggerKind_TRIGGER_KIND_BUDGET:
		needs = nil
		if _, ok := v.Budget(t.Budget); !ok {
			return invalid("trigger %s names unknown budget %.80q", t.Id, t.Budget)
		}
	default:
		return invalid("trigger %s has unknown kind %s", t.Id, t.Kind)
	}
	if len(needs) < 2 && t.Reference != "" || needs == nil && t.Signal != "" || needs != nil && t.Budget != "" || len(needs) == 2 && t.Signal == t.Reference {
		return invalid("trigger %s names a signal or budget that its kind does not use, or one signal twice", t.Id)
	}
	for _, name := range needs {
		// Otherwise a producer could disable the trigger by falling silent.
		if s, ok := v.Signal(name); !ok || !s.Requires() {
			return invalid("trigger %s needs signal %.80q to exist and to restrict the scope when stale", t.Id, name)
		}
	}
	if t.Bound.IsNil() || t.ClearBound.IsNil() || t.Bound.Abs().GT(maxAmount) || t.ClearBound.Abs().GT(maxAmount) {
		return invalid("the bounds of trigger %s must be within 2^128", t.Id)
	}
	if t.Kind == TriggerKind_TRIGGER_KIND_BELOW {
		if !t.ClearBound.GT(t.Bound) {
			return invalid("the clear_bound of trigger %s must be above its bound", t.Id)
		}
		return nil
	}
	if !t.ClearBound.LT(t.Bound) {
		return invalid("the clear_bound of trigger %s must be below its bound", t.Id)
	}
	if t.Kind != TriggerKind_TRIGGER_KIND_ABOVE && t.ClearBound.IsNegative() {
		return invalid("the clear_bound of trigger %s cannot be negative, because it could never be reached", t.Id)
	}
	return nil
}
