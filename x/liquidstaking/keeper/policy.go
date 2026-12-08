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
