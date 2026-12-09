package keeper

import (
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/liquidstaking/types"
)

// SchedulePolicyRevision stores a weight table that takes effect at the
// boundary opening its first epoch. A revision is never retroactive and its
// version must be newer than every stored one.
func (k *Keeper) SchedulePolicyRevision(ctx sdk.Context, revision types.PolicyRevision) error {
	if err := revision.Validate(); err != nil {
		return err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if uint32(len(revision.Weights)) > params.MaxTrackedValidators {
		return types.ErrInvalidRevision.Wrapf("%d validators exceed the limit of %d", len(revision.Weights), params.MaxTrackedValidators)
	}
	epoch, err := k.Epoch.Get(ctx)
	if err != nil {
		return err
	}
	// The limit is on every validator the module has to follow, not only
	// on those one table names. A revision that names no new validator is
	// accepted even over the limit, so a roster can always shrink.
	tracked, err := k.trackedValidators(ctx, epoch)
	if err != nil {
		return err
	}
	added := 0
	for _, w := range revision.Weights {
		if !tracked[w.Validator] {
			added++
		}
	}
	if added > 0 && uint32(len(tracked)+added) > params.MaxTrackedValidators {
		return types.ErrInvalidRevision.Wrapf(
			"the module follows %d validators and the revision adds %d; the limit is %d",
			len(tracked), added, params.MaxTrackedValidators)
	}
	if revision.FirstEpoch <= epoch.Number {
		return types.ErrInvalidRevision.Wrapf("first epoch %d is not after the current epoch %d", revision.FirstEpoch, epoch.Number)
	}
	latest := epoch.ActiveRevision
	if err := k.Revisions.Walk(ctx, nil, func(version uint64, _ types.PolicyRevision) (bool, error) {
		if version > latest {
			latest = version
		}
		return false, nil
	}); err != nil {
		return err
	}
	if revision.Version <= latest {
		return types.ErrInvalidRevision.Wrapf("version %d is not newer than %d", revision.Version, latest)
	}
	if err := k.Revisions.Set(ctx, revision.Version, revision.Canonical()); err != nil {
		return err
	}
	ctx.EventManager().EmitEvent(sdk.NewEvent("liquidstaking_policy_scheduled",
		sdk.NewAttribute("version", fmt.Sprint(revision.Version)),
		sdk.NewAttribute("first_epoch", fmt.Sprint(revision.FirstEpoch))))
	return nil
}

// trackedValidators is every validator the module has to follow: one with a
// target now or in a stored revision, a delegation, an unbonding entry of a
// batch, or a departed-stake entry that has not expired. The per-block
// check, a boundary and a slash each do work for some of them.
func (k *Keeper) trackedValidators(ctx sdk.Context, epoch types.EpochState) (map[string]bool, error) {
	tracked := make(map[string]bool)
	for _, w := range epoch.Eligible {
		tracked[w.Validator] = true
	}
	if err := k.Revisions.Walk(ctx, nil, func(_ uint64, r types.PolicyRevision) (bool, error) {
		for _, w := range r.Weights {
			tracked[w.Validator] = true
		}
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.Positions.Walk(ctx, nil, func(validator string, _ types.Position) (bool, error) {
		tracked[validator] = true
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.Entries.Walk(ctx, nil, func(_ uint64, e types.UnbondingEntry) (bool, error) {
		tracked[e.Validator] = true
		return false, nil
	}); err != nil {
		return nil, err
	}
	now := ctx.BlockTime()
	if err := k.Departed.Walk(ctx, nil, func(_ departedKey, e types.DepartedEntry) (bool, error) {
		if e.ExpiryTime.After(now) {
			tracked[e.Validator] = true
		}
		return false, nil
	}); err != nil {
		return nil, err
	}
	return tracked, nil
}

// retarget is the cutoff of the epoch being opened. It activates the newest
// revision whose first epoch has arrived, drops the revisions it supersedes
// and fixes the table of validators that are eligible for a target.
func (k *Keeper) retarget(ctx sdk.Context, number uint64) error {
	epoch, err := k.Epoch.Get(ctx)
	if err != nil {
		return err
	}
	var superseded []uint64
	if err := k.Revisions.Walk(ctx, nil, func(version uint64, r types.PolicyRevision) (bool, error) {
		if r.FirstEpoch <= number && version > epoch.ActiveRevision {
			if epoch.ActiveRevision != 0 {
				superseded = append(superseded, epoch.ActiveRevision)
			}
			epoch.ActiveRevision = version
		}
		return false, nil
	}); err != nil {
		return err
	}
	for _, version := range superseded {
		if err := k.Revisions.Remove(ctx, version); err != nil {
			return err
		}
	}
	hadTarget := make(map[string]bool, len(epoch.Eligible))
	for _, w := range epoch.Eligible {
		hadTarget[w.Validator] = true
	}
	epoch.Eligible = nil
	if epoch.ActiveRevision != 0 {
		active, err := k.Revisions.Get(ctx, epoch.ActiveRevision)
		if err != nil {
			return err
		}
		b, err := k.readBacking(ctx)
		if err != nil {
			return err
		}
		g, err := k.readGates(ctx, active, b)
		if err != nil {
			return err
		}
		params, err := k.Params.Get(ctx)
		if err != nil {
			return err
		}
		// A validator without a target must rank inside the entry margin.
		// One that has a target keeps it while it ranks within the set size.
		entry := g.size - int(params.EntryMargin)
		for _, w := range active.Weights {
			addr, err := sdk.ValAddressFromBech32(w.Validator)
			if err != nil {
				return err
			}
			v, err := k.staking.GetValidator(ctx, addr)
			if err != nil {
				continue
			}
			limit := entry
			if hadTarget[w.Validator] {
				limit = g.size
			}
			if g.refuse(v, limit) == "" {
				epoch.Eligible = append(epoch.Eligible, w)
			}
		}
	}
	return k.Epoch.Set(ctx, epoch)
}
