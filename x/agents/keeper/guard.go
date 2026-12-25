package keeper

import (
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/agents/types"
	intentstypes "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

// delegatedKey carries, in the context a handler gets, the delegated intent
// being filled. Everything the handler calls gets the same context, so the
// guarded policy sees a payment however deep it is nested.
type delegatedKey struct{}

func withIntent(ctx sdk.Context, id string) sdk.Context { return ctx.WithValue(delegatedKey{}, id) }

// Guard wraps an intent handler, so that intents opened under a mandate obey
// it. The application registers the result with x/intents under the same
// name. It changes nothing for intents the principal signed.
func (k *Keeper) Guard(name string, h expected.IntentHandler) expected.IntentHandler {
	if name == "" || h == nil || k.guarded[name] {
		panic("agents: a guard needs an unused name and a handler, not " + name)
	}
	k.guarded[name] = true
	return guard{k: k, name: name, inner: h}
}

type guard struct {
	k     *Keeper
	name  string
	inner expected.IntentHandler
}

// standing returns the mandate of a delegated intent if it still covers the
// intent's handler.
func (k *Keeper) standing(ctx sdk.Context, d types.Delegation) (types.Mandate, error) {
	m, err := k.GetMandate(ctx, d.MandateId)
	if err != nil {
		return m, err
	}
	if err := m.Standing(ctx); err != nil {
		return m, err
	}
	if !slices.Contains(m.Scope.Handlers, d.Handler) {
		return m, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrUnauthorized, "the mandate does not cover handler %s", d.Handler))
	}
	return m, nil
}

func (g guard) Open(ctx sdk.Context, intent intentstypes.Intent) error {
	d, delegated, err := g.k.delegation(ctx, intent.Id)
	if err != nil {
		return err
	}
	if !delegated {
		return g.inner.Open(ctx, intent)
	}
	return atomically(ctx, func(ctx sdk.Context) error {
		d.Handler = g.name
		if _, err := g.k.standing(ctx, d); err != nil {
			return err
		}
		// Until the handler is recorded, nothing can be paid.
		if err := g.inner.Open(withIntent(ctx, intent.Id), intent); err != nil {
			return err
		}
		return g.k.Delegations.Set(ctx, d.IntentId, d)
	})
}

// Fill checks the mandate as it is now, and that what the handler paid at
// the guarded policy is exactly what this fill authorizes. A handler that
// moves money any other way gives no such proof, and cannot serve delegates.
func (g guard) Fill(ctx sdk.Context, intent intentstypes.Intent, req expected.FillRequest) (effects []pledgeway.EffectRef, err error) {
	before, delegated, err := g.k.delegation(ctx, intent.Id)
	if err != nil {
		return nil, err
	}
	if !delegated {
		return g.inner.Fill(ctx, intent, req)
	}
	err = atomically(ctx, func(ctx sdk.Context) error {
		if _, err := g.k.standing(ctx, before); err != nil {
			return err
		}
		if effects, err = g.inner.Fill(withIntent(ctx, intent.Id), intent, req); err != nil {
			return err
		}
		after, _, err := g.k.delegation(ctx, intent.Id)
		if err != nil {
			return err
		}
		if paid := after.Spent.Sub(before.Spent); !paid.Equal(req.Quantity) {
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "handler %s accounted for %s of a fill of %s", g.name, paid, req.Quantity)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return effects, nil
}

// Closed gives back what the intent did not use, whatever became of the
// mandate.
func (g guard) Closed(ctx sdk.Context, intent intentstypes.Intent) error {
	d, delegated, err := g.k.delegation(ctx, intent.Id)
	if err != nil {
		return err
	}
	if !delegated {
		return g.inner.Closed(ctx, intent)
	}
	return atomically(ctx, func(ctx sdk.Context) error {
		if left := d.Reserved; left.IsPositive() {
			u, err := g.k.change(ctx, d, sdkmath.ZeroInt(), left.Neg())
			if err != nil {
				return err
			}
			emitUsage(ctx, types.EventMandateReturned, d.IntentId, left, u)
		}
		return g.inner.Closed(withIntent(ctx, intent.Id), intent)
	})
}

// GuardPolicy wraps x/policy for the modules that pay. A payment inside a
// delegated fill must also pass its mandate, and is charged to it in the same
// write as to the vault's budget. The mandate only adds conditions: x/policy
// is asked as it would be for the principal.
func (k *Keeper) GuardPolicy(policy expected.Policy) expected.Policy {
	return guardedPolicy{Policy: policy, k: k}
}

type guardedPolicy struct {
	expected.Policy
	k *Keeper
}

func (p guardedPolicy) Authorize(ctx sdk.Context, a policytypes.Action) (policytypes.Decision, error) {
	return p.charge(ctx, a, false, p.Policy.Authorize)
}

// ReserveBudget charges the mandate now. The amount comes back only if the
// payment is released, so an uncertain one keeps its allowance.
func (p guardedPolicy) ReserveBudget(ctx sdk.Context, a policytypes.Action) (policytypes.Decision, error) {
	return p.charge(ctx, a, true, p.Policy.ReserveBudget)
}

func (p guardedPolicy) charge(ctx sdk.Context, a policytypes.Action, remote bool,
	inner func(sdk.Context, policytypes.Action) (policytypes.Decision, error),
) (decision policytypes.Decision, err error) {
	intent, delegated := ctx.Value(delegatedKey{}).(string)
	if !delegated {
		return inner(ctx, a)
	}
	err = atomically(ctx, func(ctx sdk.Context) error {
		m, err := p.k.spend(ctx, intent, a, remote)
		if err != nil {
			return err
		}
		// The signer of the payment is whoever filled the intent. A frozen
		// delegate must not be able to pay through another executor.
		asDelegate := a
		asDelegate.Signer = m.Terms.Delegate
		if decision, err = p.Evaluate(ctx, asDelegate); err != nil {
			return err
		}
		if err := decision.Err(); err != nil {
			return err
		}
		decision, err = inner(ctx, a)
		return err
	})
	return decision, err
}

// spend checks one payment against the mandate and charges it.
func (k *Keeper) spend(ctx sdk.Context, intent string, a policytypes.Action, remote bool) (types.Mandate, error) {
	if err := a.Validate(); err != nil {
		return types.Mandate{}, err
	}
	d, err := k.Delegations.Get(ctx, intent)
	if err != nil {
		return types.Mandate{}, err
	}
	m, err := k.standing(ctx, d)
	if err != nil {
		return m, err
	}
	if err := m.CheckPayment(a); err != nil {
		return m, err
	}
	if a.Denom != d.Denom || a.Amount.GT(d.Reserved) {
		return m, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrUnauthorized, "the intent has %s%s left, not %s%s", d.Reserved, d.Denom, a.Amount, a.Denom))
	}
	u, err := k.change(ctx, d, a.Amount, a.Amount.Neg())
	if err != nil {
		return m, err
	}
	// The amount was set aside when the intent opened, but the limit may have
	// been reduced since.
	limit, err := m.Scope.Limit(a.Denom)
	if err != nil {
		return m, err
	}
	if u.Spent.GT(limit.MaxTotal) {
		return m, errorsmod.Wrapf(pledgeway.ErrInsufficient, "mandate %s would have spent %s of %s%s", m.Id, u.Spent, limit.MaxTotal, a.Denom)
	}
	if remote {
		if has, err := k.RemotePayments.Has(ctx, a.Operation); err != nil {
			return m, err
		} else if has {
			return m, errorsmod.Wrapf(pledgeway.ErrConflict, "operation %s", a.Operation)
		}
		if err := k.RemotePayments.Set(ctx, a.Operation, types.RemotePayment{Operation: a.Operation, IntentId: intent, Amount: a.Amount}); err != nil {
			return m, err
		}
	}
	emitUsage(ctx, types.EventMandateUsed, intent, a.Amount, u,
		sdk.NewAttribute(types.AttributeOperationID, a.Operation),
		sdk.NewAttribute(types.AttributeVault, a.Scope),
		sdk.NewAttribute(types.AttributeRecipient, a.Recipient))
	return m, nil
}

// CommitBudget makes a remote payment final. It is no longer part of a fill,
// so the payment is found by its operation.
func (p guardedPolicy) CommitBudget(ctx sdk.Context, operation string) error {
	return atomically(ctx, func(ctx sdk.Context) error {
		if err := p.Policy.CommitBudget(ctx, operation); err != nil {
			return err
		}
		return p.k.RemotePayments.Remove(ctx, operation)
	})
}

// ReleaseBudget gives a remote payment that did not happen back to the
// mandate, even one that has ended.
func (p guardedPolicy) ReleaseBudget(ctx sdk.Context, operation string) error {
	return atomically(ctx, func(ctx sdk.Context) error {
		if err := p.Policy.ReleaseBudget(ctx, operation); err != nil {
			return err
		}
		has, err := p.k.RemotePayments.Has(ctx, operation)
		if err != nil || !has {
			return err
		}
		r, err := p.k.RemotePayments.Get(ctx, operation)
		if err != nil {
			return err
		}
		if err := p.k.RemotePayments.Remove(ctx, operation); err != nil {
			return err
		}
		d, err := p.k.Delegations.Get(ctx, r.IntentId)
		if err != nil {
			return err
		}
		u, err := p.k.change(ctx, d, r.Amount.Neg(), sdkmath.ZeroInt())
		if err != nil {
			return err
		}
		emitUsage(ctx, types.EventMandateReturned, d.IntentId, r.Amount, u, sdk.NewAttribute(types.AttributeOperationID, operation))
		return nil
	})
}
