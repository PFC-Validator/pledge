package keeper

import (
	"slices"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// view is a signal's latest observation as it stands in this block.
type view struct {
	types.Observation
	age uint64
	// fresh means that it can be used. Otherwise problem is the reason code.
	fresh   bool
	problem string
}

func newView(ctx sdk.Context, s types.Signal, o types.Observation) view {
	age := uint64(max(ctx.BlockTime().Unix()-o.ObservedUnixTime, 0))
	if age >= s.MaxAgeSeconds {
		return view{Observation: o, age: age, problem: types.ReasonSignalStale}
	}
	return view{Observation: o, age: age, fresh: true}
}

// views reads every signal of a scope. The map is only ever looked up.
func (k *Keeper) views(ctx sdk.Context, l *live) (map[string]view, error) {
	views := make(map[string]view, len(l.v.Signals))
	for _, s := range l.v.Signals {
		r, found, err := k.latest(ctx, l.Id, s)
		if err != nil {
			return nil, err
		}
		switch {
		case !found:
			views[s.Name] = view{problem: types.ReasonSignalMissing}
		case len(r.Digests) > 1:
			views[s.Name] = view{Observation: r.Observation, problem: types.ReasonSignalConflict}
		default:
			views[s.Name] = newView(ctx, s, r.Observation)
		}
	}
	return views, nil
}

// finding is what a trigger says about the current state.
type finding struct {
	reached, cleared bool
	measured         sdkmath.Int
	evidence         []types.Observation
}

var basisPoints = sdkmath.NewInt(10_000)

// evaluate judges one trigger. A signal that is missing, stale or in conflict
// neither reaches a bound nor clears one: its own stale_state applies, and a
// recovery needs it fresh. Only TRIGGER_KIND_AGE looks at an old one.
func (k *Keeper) evaluate(ctx sdk.Context, l *live, t types.Trigger, views map[string]view) (finding, error) {
	f := finding{measured: sdkmath.ZeroInt()}
	above := func(v sdkmath.Int) {
		f.measured, f.reached, f.cleared = v, v.GTE(t.Bound), v.LTE(t.ClearBound)
	}
	if t.Kind == types.TriggerKind_TRIGGER_KIND_BUDGET {
		b, _ := l.v.Budget(t.Budget)
		u, err := k.usage(ctx, l.Id, b)
		if err != nil {
			return f, err
		}
		above(u.Taken())
		mark, marked, err := lookup(ctx, k.Reached, collections.Join(l.Id, t.Id))
		if marked {
			f.measured, f.reached, f.cleared = mark.Measured, true, false
		}
		return f, err
	}
	s := views[t.Signal]
	if t.Kind == types.TriggerKind_TRIGGER_KIND_AGE {
		if s.fresh || s.problem == types.ReasonSignalStale {
			f.evidence = []types.Observation{s.Observation}
			above(sdkmath.NewIntFromUint64(s.age))
		}
		return f, nil
	}
	if !s.fresh {
		return f, nil
	}
	f.evidence = []types.Observation{s.Observation}
	switch t.Kind {
	case types.TriggerKind_TRIGGER_KIND_ABOVE:
		above(s.Value)
	case types.TriggerKind_TRIGGER_KIND_BELOW:
		f.measured, f.reached, f.cleared = s.Value, s.Value.LTE(t.Bound), s.Value.GTE(t.ClearBound)
	case types.TriggerKind_TRIGGER_KIND_DIVERGENCE:
		ref := views[t.Reference]
		if !ref.fresh {
			f.evidence = nil
			return f, nil
		}
		f.evidence = append(f.evidence, ref.Observation)
		distance, scale := s.Value.Sub(ref.Value).Abs(), ref.Value.Abs()
		f.measured = distance
		if scale.IsZero() {
			// Nothing but zero is close to zero.
			f.reached, f.cleared = !distance.IsZero(), distance.IsZero()
			return f, nil
		}
		// Rounding down cannot hide a whole-number bound that is reached, and
		// rounding up cannot clear one that is not.
		distance = distance.Mul(basisPoints)
		f.reached = distance.Quo(scale).GTE(t.Bound)
		f.cleared = ceilQuo(distance, scale).LTE(t.ClearBound)
	}
	return f, nil
}

// ceilQuo divides positive numbers and rounds up.
func ceilQuo(a, b sdkmath.Int) sdkmath.Int { return a.Add(b.SubRaw(1)).Quo(b) }

// active returns the trips that no recovery has cleared.
func (k *Keeper) active(ctx sdk.Context, l *live) ([]types.Incident, error) {
	incidents := make([]types.Incident, len(l.ActiveIncidents))
	for i, id := range l.ActiveIncidents {
		var err error
		if incidents[i], err = k.Incidents.Get(ctx, id); err != nil {
			return nil, err
		}
	}
	return incidents, nil
}

func subject(i types.Incident) string {
	switch i.Kind {
	case types.IncidentKind_INCIDENT_KIND_TRIGGER:
		return i.Trigger
	case types.IncidentKind_INCIDENT_KIND_CONFLICT:
		return i.Signal
	}
	return "guardian"
}

// own returns the state a scope is in by itself, with every reason. Besides
// the recorded trips it counts signals that cannot be used and triggers whose
// bound is reached, because an effect must not slip through before a trip is
// recorded.
func (k *Keeper) own(ctx sdk.Context, l *live) (types.State, []types.Reason, error) {
	state := types.State_STATE_NORMAL
	var reasons []types.Reason
	add := func(r types.Reason) {
		r.Scope, state = l.Id, max(state, r.State)
		reasons = append(reasons, r)
	}
	incidents, err := k.active(ctx, l)
	if err != nil {
		return state, nil, err
	}
	for _, i := range incidents {
		add(types.Reason{Code: types.ReasonTripped, Subject: subject(i), Incident: i.Id, State: i.TargetState})
	}
	if l.State > state {
		add(types.Reason{Code: types.ReasonRecovering, State: l.State})
	}
	views, err := k.views(ctx, l)
	if err != nil {
		return state, nil, err
	}
	for _, s := range l.v.Signals {
		if v := views[s.Name]; s.Requires() && !v.fresh {
			add(types.Reason{Code: v.problem, Subject: s.Name, State: s.StaleState})
		}
	}
	for _, t := range l.v.Triggers {
		if tripped(incidents, t.Id) {
			continue
		}
		f, err := k.evaluate(ctx, l, t, views)
		if err != nil {
			return state, nil, err
		}
		if f.reached {
			add(types.Reason{Code: types.ReasonTrigger, Subject: t.Id, State: t.TargetState})
		}
	}
	return state, reasons, nil
}

// reached reports whether any trigger calls for a trip that is not recorded.
func (k *Keeper) reached(ctx sdk.Context, l *live) (bool, error) {
	_, reasons, err := k.own(ctx, l)
	return slices.ContainsFunc(reasons, func(r types.Reason) bool { return r.Code == types.ReasonTrigger }), err
}

func tripped(incidents []types.Incident, trigger string) bool {
	for _, i := range incidents {
		if i.Kind == types.IncidentKind_INCIDENT_KIND_TRIGGER && i.Trigger == trigger {
			return true
		}
	}
	return false
}

// assess adds the scopes above. The most restrictive one wins.
func (k *Keeper) assess(ctx sdk.Context, l *live) (types.State, []types.Reason, error) {
	state, reasons, err := k.own(ctx, l)
	if err != nil {
		return state, nil, err
	}
	for depth, id := 1, l.v.Parent; id != ""; depth++ {
		if depth >= types.MaxDepth {
			return state, nil, errorsmod.Wrapf(pledgeway.ErrLimit, "scope %s has too many scopes above it", l.Id)
		}
		parent, err := k.load(ctx, id)
		if err != nil {
			return state, nil, err
		}
		s, r, err := k.own(ctx, parent)
		if err != nil {
			return state, nil, err
		}
		state, reasons, id = max(state, s), append(reasons, r...), parent.v.Parent
	}
	return state, reasons, nil
}

// usage returns a budget's use, with what no longer counts taken out.
func (k *Keeper) usage(ctx sdk.Context, scope string, b types.Budget) (types.BudgetUsage, error) {
	u, found, err := lookup(ctx, k.Usages, collections.Join(scope, b.Id))
	if err != nil {
		return u, err
	}
	if !found {
		return types.NewUsage(scope, b), nil
	}
	u.Prune(u.Unit.Now(ctx))
	return u, nil
}
