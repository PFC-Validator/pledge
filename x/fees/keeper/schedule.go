package keeper

import (
	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/fees/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// latest returns the entry with the highest key that accept takes. There is
// at most one pending entry above the one in force, so this reads two.
func latest[V any](ctx sdk.Context, m collections.Map[uint64, V], accept func(V) bool) (v V, found bool, err error) {
	err = m.Walk(ctx, new(collections.Range[uint64]).Descending(), func(_ uint64, value V) (bool, error) {
		if accept(value) {
			v, found = value, true
		}
		return found, nil
	})
	return v, found, err
}

// schedules returns the schedule in force and the pending one. Before the
// first one takes effect the active schedule is empty, with revision 0.
func (k *Keeper) schedules(ctx sdk.Context) (active types.Schedule, pending *types.Schedule, err error) {
	inForce := func(s types.Schedule) bool { return s.EffectiveHeight <= ctx.BlockHeight() }
	last, found, err := latest(ctx, k.Schedules, func(types.Schedule) bool { return true })
	if err != nil || !found {
		return active, nil, err
	}
	if inForce(last) {
		return last, nil, nil
	}
	active, _, err = latest(ctx, k.Schedules, inForce)
	return active, &last, err
}

// SetSchedule stores the next revision of the prices.
func (k *Keeper) SetSchedule(ctx sdk.Context, s types.Schedule) (uint64, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return 0, err
	}
	active, pending, err := k.schedules(ctx)
	if err != nil {
		return 0, err
	}
	if pending != nil {
		return 0, errorsmod.Wrapf(pledgeway.ErrState, "schedule %d is pending: cancel it first", pending.Revision)
	}
	if s.Predecessor != active.Revision {
		return 0, errorsmod.Wrapf(pledgeway.ErrConflict, "schedule %d is in force, not %d", active.Revision, s.Predecessor)
	}
	last, _, err := item(ctx, k.LastRevision)
	if err != nil {
		return 0, err
	}
	if s.Revision, err = types.NextRevision(last); err != nil {
		return 0, err
	}
	if len(s.Rules) > int(params.MaxRules) {
		return 0, errorsmod.Wrapf(pledgeway.ErrLimit, "a schedule has at most %d rules", params.MaxRules)
	}
	if err := s.Validate(); err != nil {
		return 0, err
	}
	if earliest := ctx.BlockHeight() + int64(params.NoticeBlocks); s.EffectiveHeight < earliest {
		return 0, errorsmod.Wrapf(pledgeway.ErrExpired, "a schedule set now takes effect at %d or later", earliest)
	}
	for _, r := range s.Rules {
		// A price that no code asks for would look like coverage.
		if r.Formula != types.Formula_FORMULA_ZERO && !k.collectors[r.Module] {
			return 0, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "module %s does not collect fees in this version", r.Module)
		}
		if err := k.checkDestinations(r); err != nil {
			return 0, err
		}
	}
	if err := k.Schedules.Set(ctx, s.Revision, s); err != nil {
		return 0, err
	}
	if err := k.LastRevision.Set(ctx, s.Revision); err != nil {
		return 0, err
	}
	emit(ctx, "FeeScheduleSet", decimal(s.Revision), number("effective_height", s.EffectiveHeight), text("reference", s.Reference))
	return s.Revision, nil
}

func (k *Keeper) checkDestinations(r types.Rule) error {
	for _, share := range r.Shares {
		if share.Destination == "" {
			continue
		}
		to, err := pledgeway.Address("destination", share.Destination)
		if err != nil {
			return err
		}
		if k.bank.BlockedAddr(to) {
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "%s cannot receive fees", share.Destination)
		}
	}
	return nil
}

// CancelSchedule removes the pending schedule. Its revision is never used
// again, because someone may have signed for it.
func (k *Keeper) CancelSchedule(ctx sdk.Context, revision uint64) error {
	_, pending, err := k.schedules(ctx)
	if err != nil {
		return err
	}
	if pending == nil || pending.Revision != revision {
		return errorsmod.Wrapf(pledgeway.ErrState, "schedule %d is not pending", revision)
	}
	emit(ctx, "FeeScheduleCancelled", decimal(revision))
	return k.Schedules.Remove(ctx, revision)
}
