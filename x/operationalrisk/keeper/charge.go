package keeper

import (
	"bytes"
	"slices"
	"strings"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// demand is a charge with the use of its budget.
type demand struct {
	types.Charge
	budget types.Budget
	usage  types.BudgetUsage
}

// decide judges a request against the state, signals and budgets that apply
// now. blockers are the reasons that refuse it. The decision lists every
// reason, also those that restrict other actions only.
func (k *Keeper) decide(ctx sdk.Context, l *live, req types.Request) (d types.Decision, blockers []types.Reason, demands []demand, err error) {
	action, ok := l.v.Action(req.Action)
	if !ok {
		return d, nil, nil, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "scope %s has no action %s", l.Id, req.Action)
	}
	state, reasons, err := k.assess(ctx, l)
	if err != nil {
		return d, nil, nil, err
	}
	if !action.Permits(state) {
		if state == types.State_STATE_NORMAL {
			blockers = []types.Reason{{Code: types.ReasonNotPermitted, Scope: l.Id, Subject: action.Name, State: state}}
		}
		for _, r := range reasons {
			if !action.Permits(r.State) {
				blockers = append(blockers, r)
			}
		}
	}
	if demands, err = k.demands(ctx, l, action, req.Amounts); err != nil {
		return d, nil, nil, err
	}
	var short []types.Reason
	for _, c := range demands {
		if limit := c.budget.MaxPerOperation; limit.IsPositive() && c.Amount.GT(limit) {
			short = append(short, types.Reason{Code: types.ReasonOperationLimit, Scope: l.Id, Subject: c.Budget, State: state})
		}
		if c.Amount.GT(c.usage.Remaining(c.budget.Capacity)) {
			short = append(short, types.Reason{Code: types.ReasonCapacity, Scope: l.Id, Subject: c.Budget, State: state})
		}
	}
	all := append(slices.Clone(reasons), short...)
	if len(blockers) > 0 && len(reasons) == 0 {
		all = append(all, blockers...)
	}
	blockers = append(blockers, short...)
	return types.Decision{Registered: true, Allowed: len(blockers) == 0, ScopeVersion: l.Version, State: state, Reasons: all}, blockers, demands, nil
}

// demands matches the amounts of a request with the action's budgets. It fails
// closed: an amount that no budget covers would be an outflow the owner did
// not think of, and a missing measure would be a limit that nobody checks.
func (k *Keeper) demands(ctx sdk.Context, l *live, action types.Action, amounts []types.Amount) ([]demand, error) {
	if len(action.Budgets) == 0 {
		return nil, nil
	}
	var out []demand
	for _, id := range action.Budgets {
		b, _ := l.v.Budget(id)
		i := slices.IndexFunc(amounts, func(a types.Amount) bool { return a.Measure == b.Measure })
		if i < 0 {
			if b.ApplicationDefined {
				return nil, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "action %s must state its %s", action.Name, b.Measure)
			}
			continue
		}
		amount := amounts[i].Amount
		if amount.IsZero() && !b.ApplicationDefined {
			return nil, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the amount of %s must be positive", b.Measure)
		}
		u, err := k.usage(ctx, l.Id, b)
		if err != nil {
			return nil, err
		}
		out = append(out, demand{Charge: types.Charge{Budget: id, Measure: b.Measure, Amount: amount}, budget: b, usage: u})
	}
	for _, a := range amounts {
		if !slices.ContainsFunc(out, func(c demand) bool { return c.Measure == a.Measure }) {
			return nil, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "action %s of scope %s has no budget for %s", action.Name, l.Id, a.Measure)
		}
	}
	if len(out) == 0 {
		return nil, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "action %s has budgets, so a request must state amounts", action.Name)
	}
	return out, nil
}

// charging is how an effect uses its budgets.
type charging int

const (
	// consume spends capacity for an effect of this transaction.
	consume charging = iota
	// reserve holds it for an effect whose outcome comes later.
	reserve
	// record spends for an effect that happens whatever the scope says, also
	// more than there is.
	record
)

// charge judges an effect and takes its capacity. The caller discards its
// writes when it fails.
func (k *Keeper) charge(ctx sdk.Context, caller types.Handler, req types.Request, how charging) (types.Operation, bool, error) {
	fail := func(err error) (types.Operation, bool, error) { return types.Operation{}, false, err }
	if err := req.Validate(); err != nil {
		return fail(err)
	}
	if how == reserve {
		if err := req.ValidateAsync(); err != nil {
			return fail(err)
		}
	} else if req.Leg != "" || req.EvidenceRule != "" {
		return fail(errorsmod.Wrap(pledgeway.ErrNotAllowed, "only a reservation has a leg and an evidence rule"))
	}
	l, err := k.accepted(ctx, caller, req.Scope)
	if err != nil {
		return fail(err)
	}
	action, ok := l.v.Action(req.Action)
	if !ok {
		return fail(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "scope %s has no action %s", l.Id, req.Action))
	}
	digest, err := req.Digest(l.ChainId, action.Canonical)
	if err != nil {
		return fail(err)
	}
	key := collections.Join3(l.Id, action.Canonical, req.Operation)
	old, found, err := lookup(ctx, k.Operations, key)
	if err != nil {
		return fail(err)
	}
	if found {
		if !bytes.Equal(old.Digest, digest) || (how == reserve) == (old.State == types.OperationState_OPERATION_STATE_CONSUMED) {
			return fail(pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrConflict, "operation %s of scope %s", req.Operation, l.Id)))
		}
		return old, true, nil
	}
	if how == reserve {
		leg := collections.Join(l.Id, req.Leg)
		if taken, err := k.Legs.Has(ctx, leg); err != nil {
			return fail(err)
		} else if taken {
			return fail(pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrConflict, "leg %s of scope %s was reserved by another operation", req.Leg, l.Id)))
		}
		if err := k.Legs.Set(ctx, leg, collections.Join(action.Canonical, req.Operation)); err != nil {
			return fail(err)
		}
	}
	_, blockers, demands, err := k.decide(ctx, l, req)
	if err != nil {
		return fail(err)
	}
	if err := types.Held(blockers); err != nil && how != record {
		return fail(err)
	}
	op := types.Operation{
		Scope: l.Id, Action: action.Canonical, Operation: req.Operation, Leg: req.Leg, Digest: digest,
		State: types.OperationState_OPERATION_STATE_CONSUMED, Handler: caller, ScopeVersion: l.Version,
		Height: ctx.BlockHeight(), EvidenceRule: req.EvidenceRule,
	}
	event := eventRiskBudgetConsumed
	if how == reserve {
		op.State, event = types.OperationState_OPERATION_STATE_RESERVED, eventRiskReserved
	}
	for _, c := range demands {
		if how == reserve {
			c.usage.Reserved = c.usage.Reserved.Add(c.Amount)
		} else {
			c.usage.Add(c.budget.Unit.Now(ctx), c.Amount)
		}
		if err := k.Usages.Set(ctx, collections.Join(l.Id, c.Budget), c.usage); err != nil {
			return fail(err)
		}
		op.Charges = append(op.Charges, c.Charge)
		if err := k.watch(ctx, l, c.Budget, c.usage.Taken()); err != nil {
			return fail(err)
		}
	}
	if err := k.Operations.Set(ctx, key, op); err != nil {
		return fail(err)
	}
	if how == reserve {
		if err := k.setOpen(ctx, op, true); err != nil {
			return fail(err)
		}
		l.OpenReservations++
		if err := k.save(ctx, l); err != nil {
			return fail(err)
		}
	}
	emitOperation(ctx, event, l, op)
	return op, false, nil
}

// watch has the next block record the trip when a budget has reached a
// trigger's bound. This transaction may still fail and take its writes along.
func (k *Keeper) watch(ctx sdk.Context, l *live, budget string, taken sdkmath.Int) error {
	for _, t := range l.v.Triggers {
		if t.Kind != types.TriggerKind_TRIGGER_KIND_BUDGET || t.Budget != budget || taken.LT(t.Bound) {
			continue
		}
		incidents, err := k.active(ctx, l)
		if err != nil {
			return err
		}
		if tripped(incidents, t.Id) && l.PendingRecovery == 0 {
			continue
		}
		if err := k.Reached.Set(ctx, collections.Join(l.Id, t.Id), types.Reached{Scope: l.Id, Trigger: t.Id, Measured: taken}); err != nil {
			return err
		}
		if err := k.schedule(ctx, ctx.BlockHeight()+1, l.Id); err != nil {
			return err
		}
	}
	return nil
}

// accepted returns a scope to its current handler or a verifier.
func (k *Keeper) accepted(ctx sdk.Context, caller types.Handler, scope string) (*live, error) {
	l, err := k.load(ctx, scope)
	if err != nil {
		return nil, err
	}
	if !l.v.Accepts(caller) {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s running %q is neither the handler nor a verifier of scope %s version %d", caller.Address, caller.Code, scope, l.Version)
	}
	return l, nil
}

// settle ends a reservation, once. Nothing but the caller, the evidence rule
// and an earlier outcome can stop it: the effect has already happened, or
// provably never will.
func (k *Keeper) settle(ctx sdk.Context, caller types.Handler, s types.Settlement, release bool) (types.Operation, bool, error) {
	fail := func(err error) (types.Operation, bool, error) { return types.Operation{}, false, err }
	if err := s.Validate(release); err != nil {
		return fail(err)
	}
	l, err := k.accepted(ctx, caller, s.Scope)
	if err != nil {
		return fail(err)
	}
	key := collections.Join3(l.Id, l.v.Canonical(s.Action), s.Operation)
	op, err := k.Operations.Get(ctx, key)
	if err != nil {
		return fail(notFound(err, "operation %s of scope %s", s.Operation, l.Id))
	}
	outcome, event := types.OperationState_OPERATION_STATE_COMMITTED, eventRiskCommitted
	if release {
		outcome, event = types.OperationState_OPERATION_STATE_RELEASED, eventRiskReleased
	}
	switch {
	case op.State == types.OperationState_OPERATION_STATE_CONSUMED:
		return fail(errorsmod.Wrapf(pledgeway.ErrState, "operation %s was not a reservation", op.Operation))
	case op.EvidenceRule != s.EvidenceRule:
		return fail(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "operation %s must be proved under %s, not %.80q", op.Operation, op.EvidenceRule, s.EvidenceRule))
	case op.State == outcome && bytes.Equal(op.Evidence, s.Evidence) && op.Cause == s.Cause:
		return op, true, nil
	case op.State != types.OperationState_OPERATION_STATE_RESERVED:
		return fail(errorsmod.Wrapf(pledgeway.ErrConflict, "operation %s is already %s on other evidence", op.Operation, op.State))
	}
	for _, c := range op.Charges {
		at := collections.Join(l.Id, c.Budget)
		u, err := k.Usages.Get(ctx, at)
		if err != nil {
			return fail(err)
		}
		now := u.Unit.Now(ctx)
		u.Prune(now)
		u.Reserved = u.Reserved.Sub(c.Amount)
		if !release {
			// It counts from now, not from when it was reserved. The window
			// can only be fuller for it.
			u.Add(now, c.Amount)
		}
		if err := k.Usages.Set(ctx, at, u); err != nil {
			return fail(err)
		}
	}
	op.State, op.ClosedHeight, op.Evidence, op.Cause = outcome, ctx.BlockHeight(), s.Evidence, s.Cause
	if err := k.Operations.Set(ctx, key, op); err != nil {
		return fail(err)
	}
	if err := k.setOpen(ctx, op, false); err != nil {
		return fail(err)
	}
	l.OpenReservations--
	if err := k.save(ctx, l); err != nil {
		return fail(err)
	}
	attributes := []sdk.Attribute{hash("evidence", op.Evidence)}
	if release {
		attributes = append(attributes, attr("reason", strings.ToLower(strings.TrimPrefix(op.Cause.String(), "RELEASE_CAUSE_"))))
	}
	emitOperation(ctx, event, l, op, attributes...)
	return op, false, nil
}

// openPrefix is the scope, or one of its budgets. Names have no spaces.
func openPrefix(scope, budget string) string { return scope + " " + budget }

func openName(op types.Operation) string { return op.Action + " " + op.Operation }

// setOpen adds or removes a reservation in the list of open ones.
func (k *Keeper) setOpen(ctx sdk.Context, op types.Operation, open bool) error {
	prefixes := []string{openPrefix(op.Scope, "")}
	for _, c := range op.Charges {
		prefixes = append(prefixes, openPrefix(op.Scope, c.Budget))
	}
	for _, p := range prefixes {
		change := k.Open.Remove
		if open {
			change = k.Open.Set
		}
		if err := change(ctx, collections.Join3(p, uint64(op.Height), openName(op))); err != nil {
			return err
		}
	}
	return nil
}

// opened returns the operation of an entry in the list of open ones.
func (k *Keeper) opened(ctx sdk.Context, scope string, key openKey) (types.Operation, error) {
	action, operation, _ := strings.Cut(key.K3(), " ")
	return k.Operations.Get(ctx, collections.Join3(scope, action, operation))
}
