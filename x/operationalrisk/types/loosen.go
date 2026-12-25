package types

import "slices"

// Loosens lists the fields in which next relaxes old. An empty list means
// that next only tightens or renames. A change that cannot be judged from the
// fields counts as relaxing.
//
// New code at the handler's own address is not relaxing by itself: the
// registered fields still bind it, and a tripped scope has to be able to take
// the repair that its recovery waits for. Another address is a new party.
func Loosens(old, next ScopeVersion) []string {
	var l list
	l.add(next.Handler.Address != old.Handler.Address, "handler")
	for _, h := range next.Verifiers {
		l.add(!slices.ContainsFunc(old.Verifiers, func(o Handler) bool { return o.Address == h.Address }), "verifiers")
	}
	l.add(next.Parent != old.Parent, "parent")
	l.add(next.EventVersion != old.EventVersion, "event_version")
	l.actions(old, next)
	l.budgets(old, next)
	l.signals(old, next)
	l.triggers(old, next)

	was, now := old.Recovery, next.Recovery
	l.add(RolesChanged(old, next), "recovery.roles")
	l.add(now.Reconciler != was.Reconciler, "recovery.reconciler")
	l.add(now.DelayBlocks < was.DelayBlocks, "recovery.delay_blocks")
	l.add(now.ExpiryBlocks > was.ExpiryBlocks, "recovery.expiry_blocks")
	l.add(now.MinBlocksSinceTrip < was.MinBlocksSinceTrip, "recovery.min_blocks_since_trip")
	return l
}

// RolesChanged reports a new guardian, recovery requester, authority or
// threshold, which the scope's appointment process has to agree to.
func RolesChanged(old, next ScopeVersion) bool {
	a, b := slices.Sorted(slices.Values(old.Recovery.Authority)), slices.Sorted(slices.Values(next.Recovery.Authority))
	return old.Recovery.Guardian != next.Recovery.Guardian || old.Recovery.Requester != next.Recovery.Requester ||
		old.Recovery.Threshold != next.Recovery.Threshold || !slices.Equal(a, b)
}

type list []string

func (l *list) add(loosens bool, field string) {
	if loosens && !slices.Contains(*l, field) {
		*l = append(*l, field)
	}
}

// actions are compared by canonical name, so a new name alone changes nothing.
// A name that moves to another action does, because the handler would get that
// action's permissions for the old name.
func (l *list) actions(old, next ScopeVersion) {
	byCanonical := func(v ScopeVersion, name string) (Action, bool) {
		return find(v.Actions, func(a Action) bool { return a.Canonical == name })
	}
	for _, was := range old.Actions {
		_, kept := byCanonical(next, was.Canonical)
		l.add(!kept, "actions."+was.Name+".removed")
	}
	for _, now := range next.Actions {
		namesake, ok := old.Action(now.Name)
		l.add(ok && namesake.Canonical != now.Canonical, "actions."+now.Name+".canonical")
		was, existed := byCanonical(old, now.Canonical)
		l.add(len(now.Permitted) > len(was.Permitted), "actions."+now.Name+".permitted")
		if !existed {
			continue
		}
		for _, id := range was.Budgets {
			l.add(!slices.Contains(now.Budgets, id), "actions."+now.Name+".budgets")
		}
		// An action with budgets refuses any measure that none of them
		// covers, so a budget for another measure lets that measure out.
		if len(was.Budgets) == 0 {
			continue
		}
		for _, id := range now.Budgets {
			budget, _ := next.Budget(id)
			covered := slices.ContainsFunc(was.Budgets, func(id string) bool {
				b, _ := old.Budget(id)
				return b.Measure == budget.Measure
			})
			l.add(!covered, "actions."+now.Name+".budgets")
		}
	}
}

func (l *list) budgets(old, next ScopeVersion) {
	for _, was := range old.Budgets {
		now, ok := next.Budget(was.Id)
		field := "budgets." + was.Id
		if !ok {
			l.add(true, field+".removed")
			continue
		}
		l.add(now.Measure != was.Measure || now.ApplicationDefined != was.ApplicationDefined, field+".measure")
		l.add(now.Algorithm != was.Algorithm || now.Unit != was.Unit || now.Refill != was.Refill, field+".algorithm")
		l.add(now.Capacity.GT(was.Capacity), field+".capacity")
		unbounded := now.MaxPerOperation.IsZero() && !was.MaxPerOperation.IsZero()
		raised := !was.MaxPerOperation.IsZero() && now.MaxPerOperation.GT(was.MaxPerOperation)
		l.add(unbounded || raised, field+".max_per_operation")
		l.add(now.Window < was.Window, field+".window")
		// Only a multiple of the old width ends no bucket earlier.
		l.add(now.BucketWidth%was.BucketWidth != 0, field+".bucket_width")
		l.add(now.MaxBoundaryBurst.GT(was.MaxBoundaryBurst), field+".max_boundary_burst")
	}
}

func (l *list) signals(old, next ScopeVersion) {
	for _, was := range old.Signals {
		now, ok := next.Signal(was.Name)
		field := "signals." + was.Name
		if !ok {
			l.add(true, field+".removed")
			continue
		}
		l.add(!now.sameStream(was), field+".source")
		l.add(now.MaxAgeSeconds > was.MaxAgeSeconds, field+".max_age_seconds")
		l.add(now.MaxFutureSkewSeconds > was.MaxFutureSkewSeconds, field+".max_future_skew_seconds")
		l.add(now.StaleState < was.StaleState, field+".stale_state")
		l.add(now.ConflictState < was.ConflictState, field+".conflict_state")
		l.add(now.History < was.History, field+".history")
	}
}

func (l *list) triggers(old, next ScopeVersion) {
	for _, was := range old.Triggers {
		now, ok := next.Trigger(was.Id)
		field := "triggers." + was.Id
		if !ok {
			l.add(true, field+".removed")
			continue
		}
		l.add(now.Kind != was.Kind || now.Signal != was.Signal || now.Reference != was.Reference || now.Budget != was.Budget, field+".predicate")
		l.add(now.TargetState < was.TargetState, field+".target_state")
		bound, clear := now.Bound.GT(was.Bound), now.ClearBound.GT(was.ClearBound)
		if was.Kind == TriggerKind_TRIGGER_KIND_BELOW {
			bound, clear = now.Bound.LT(was.Bound), now.ClearBound.LT(was.ClearBound)
		}
		l.add(bound, field+".bound")
		l.add(clear, field+".clear_bound")
	}
}
