package keeper

import (
	"bytes"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/policy/types"
)

// Authorize decides and charges an effect that happens now.
//
// The operation ID must be unique across the chain. The same action under it
// is judged again and not charged again, and a different one is refused. The
// charge is a write like any other: a caller whose transfer fails has to
// return the error or drop its cached context.
func (k *Keeper) Authorize(ctx sdk.Context, action types.Action) (types.Decision, error) {
	return k.charge(ctx, action, types.HoldState_HOLD_STATE_COMMITTED)
}

// ReserveBudget decides and sets capacity aside for an effect that happens
// later. The caller must Evaluate the same action again when it does, since
// CommitBudget does not judge.
func (k *Keeper) ReserveBudget(ctx sdk.Context, action types.Action) (types.Decision, error) {
	return k.charge(ctx, action, types.HoldState_HOLD_STATE_RESERVED)
}

// CommitBudget spends what a pending operation reserved.
func (k *Keeper) CommitBudget(ctx sdk.Context, operation string) error {
	return k.settle(ctx, operation, types.HoldState_HOLD_STATE_COMMITTED)
}

// ReleaseBudget gives back what a pending operation reserved.
func (k *Keeper) ReleaseBudget(ctx sdk.Context, operation string) error {
	return k.settle(ctx, operation, types.HoldState_HOLD_STATE_RELEASED)
}

func (k *Keeper) charge(ctx sdk.Context, a types.Action, state types.HoldState) (types.Decision, error) {
	if err := types.ValidateOperation(a.Operation); err != nil {
		return types.Decision{}, err
	}
	if err := a.Validate(); err != nil {
		return types.Decision{}, err
	}
	hold, charged, err := find(ctx, k.Holds, a.Operation)
	if err != nil {
		return types.Decision{}, err
	}
	if charged {
		same, err := holds(hold, a)
		if err != nil {
			return types.Decision{}, err
		}
		if !same {
			return types.Decision{}, errorsmod.Wrapf(pledgeway.ErrConflict, "operation %s", a.Operation)
		}
		if hold.State != state {
			return types.Decision{}, errorsmod.Wrapf(pledgeway.ErrState, "operation %s is already %s", a.Operation, hold.State)
		}
	}
	d, err := k.decide(ctx, a, charged)
	if err != nil {
		return types.Decision{}, err
	}
	if err := d.Err(); err != nil || charged {
		return d, err
	}
	digest, err := a.Digest()
	if err != nil {
		return types.Decision{}, err
	}
	hold = types.BudgetHold{Operation: a.Operation, Denom: a.Denom, Amount: a.Amount, State: state, Digest: digest}
	for _, ref := range d.Rules {
		rules, err := k.rules(ctx, ref.Scope)
		if err != nil {
			return types.Decision{}, err
		}
		budget, ok := rules.Budget(a.Denom)
		if !ok {
			continue
		}
		bucket, err := k.bucket(ctx, ref.Scope, budget)
		if err != nil {
			return types.Decision{}, err
		}
		bucket.Available = bucket.Available.Sub(a.Amount)
		if state == types.HoldState_HOLD_STATE_RESERVED {
			bucket.Reserved = bucket.Reserved.Add(a.Amount)
		} else {
			emitConsumed(ctx, a.Operation, a.Amount, bucket)
		}
		if err := k.setBucket(ctx, bucket); err != nil {
			return types.Decision{}, err
		}
		hold.Scopes = append(hold.Scopes, ref.Scope)
	}
	return d, k.Holds.Set(ctx, hold.Operation, hold)
}

// settle ends a reservation, once.
func (k *Keeper) settle(ctx sdk.Context, operation string, state types.HoldState) error {
	hold, err := k.Holds.Get(ctx, operation)
	if err != nil {
		return notFound(err, "budget of operation %.80q", operation)
	}
	if hold.State != types.HoldState_HOLD_STATE_RESERVED {
		return errorsmod.Wrapf(pledgeway.ErrState, "operation %s is already %s", operation, hold.State)
	}
	for _, scope := range hold.Scopes {
		if err := k.settleScope(ctx, hold, scope, state); err != nil {
			return err
		}
	}
	hold.State = state
	return k.Holds.Set(ctx, operation, hold)
}

func (k *Keeper) settleScope(ctx sdk.Context, hold types.BudgetHold, scope string, state types.HoldState) error {
	rules, err := k.rules(ctx, scope)
	if err != nil {
		return err
	}
	budget, limited := rules.Budget(hold.Denom)
	var bucket types.BudgetState
	if limited {
		bucket, err = k.bucket(ctx, scope, budget)
	} else {
		// The rules dropped the budget while the operation was pending.
		bucket, err = k.Budgets.Get(ctx, collections.Join(scope, hold.Denom))
	}
	if err != nil {
		return err
	}
	bucket.Reserved = bucket.Reserved.Sub(hold.Amount)
	if limited && state == types.HoldState_HOLD_STATE_RELEASED {
		bucket.Available = sdkmath.MinInt(bucket.Available.Add(hold.Amount), room(budget.Capacity, bucket.Reserved))
	}
	if state == types.HoldState_HOLD_STATE_COMMITTED {
		emitConsumed(ctx, hold.Operation, hold.Amount, bucket)
	}
	if !limited && bucket.Reserved.IsZero() {
		return k.Budgets.Remove(ctx, collections.Join(scope, hold.Denom))
	}
	return k.setBucket(ctx, bucket)
}

// holds reports whether an operation was charged for this same action.
func holds(hold types.BudgetHold, a types.Action) (bool, error) {
	digest, err := a.Digest()
	return bytes.Equal(hold.Digest, digest), err
}

// room is what a budget can hold beside its reservations. A lowered capacity
// can be below what pending operations already reserved.
func room(capacity, used sdkmath.Int) sdkmath.Int {
	return sdkmath.MaxInt(capacity.Sub(used), sdkmath.ZeroInt())
}

// bucket returns a budget's state refilled to this block. Reserved capacity
// counts toward the limit, so that it and a full bucket cannot be spent
// together. Amounts are at most 2^128 and heights 2^63, so the refill fits.
func (k *Keeper) bucket(ctx sdk.Context, scope string, budget types.Budget) (types.BudgetState, error) {
	s, found, err := find(ctx, k.Budgets, collections.Join(scope, budget.Denom))
	if err != nil {
		return s, err
	}
	if !found {
		return types.BudgetState{
			Scope: scope, Denom: budget.Denom, Available: budget.Capacity, Reserved: sdkmath.ZeroInt(), UpdatedHeight: ctx.BlockHeight(),
		}, nil
	}
	if blocks := ctx.BlockHeight() - s.UpdatedHeight; blocks > 0 {
		refilled := s.Available.Add(budget.RefillPerBlock.MulRaw(blocks))
		s.Available = sdkmath.MinInt(refilled, room(budget.Capacity, s.Reserved))
		s.UpdatedHeight = ctx.BlockHeight()
	}
	return s, nil
}

func (k *Keeper) setBucket(ctx sdk.Context, s types.BudgetState) error {
	return k.Budgets.Set(ctx, collections.Join(s.Scope, s.Denom), s)
}

// moveBudgets carries what was spent and reserved over to new rules.
func (k *Keeper) moveBudgets(ctx sdk.Context, old, next types.Rules) error {
	for _, was := range old.Budgets {
		key := collections.Join(old.Scope, was.Denom)
		if used, err := k.Budgets.Has(ctx, key); err != nil {
			return err
		} else if !used {
			continue
		}
		s, err := k.bucket(ctx, old.Scope, was)
		if err != nil {
			return err
		}
		if now, ok := next.Budget(was.Denom); ok {
			spent := room(was.Capacity, s.Available.Add(s.Reserved))
			s.Available = room(now.Capacity, s.Reserved.Add(spent))
		} else if s.Reserved.IsZero() {
			if err := k.Budgets.Remove(ctx, key); err != nil {
				return err
			}
			continue
		} else {
			s.Available = sdkmath.ZeroInt()
		}
		if err := k.setBucket(ctx, s); err != nil {
			return err
		}
	}
	for _, now := range next.Budgets {
		if _, had := old.Budget(now.Denom); had {
			continue
		}
		// Operations may still hold a budget that was dropped and is back.
		s, held, err := find(ctx, k.Budgets, collections.Join(next.Scope, now.Denom))
		if err != nil {
			return err
		}
		if !held {
			continue
		}
		s.Available, s.UpdatedHeight = room(now.Capacity, s.Reserved), ctx.BlockHeight()
		if err := k.setBucket(ctx, s); err != nil {
			return err
		}
	}
	return nil
}
