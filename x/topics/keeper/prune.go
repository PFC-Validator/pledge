package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/topics/types"
)

// EndBlocker removes old entries. A failure is logged and undone rather than
// returned, because it would stop the chain over housekeeping.
func (k *Keeper) EndBlocker(ctx sdk.Context) error {
	cache, commit := ctx.CacheContext()
	if err := k.prune(cache); err != nil {
		k.logger(ctx).Error("pruning failed", "error", err)
		return nil
	}
	commit()
	return nil
}

// prune visits at most prune_per_block queued topics and removes at most that
// many entries from them together.
func (k *Keeper) prune(ctx sdk.Context) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	last, err := k.PruneCursor.Get(ctx)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	// The topics after the last one served, then from the start again.
	var ids []string
	for _, r := range []*collections.Range[string]{
		new(collections.Range[string]).StartExclusive(last),
		new(collections.Range[string]).EndInclusive(last),
	} {
		if err := k.PruneQueue.Walk(ctx, r, func(id string) (bool, error) {
			if len(ids) == int(params.PrunePerBlock) {
				return true, nil
			}
			ids = append(ids, id)
			return false, nil
		}); err != nil {
			return err
		}
	}
	budget := uint64(params.PrunePerBlock)
	for _, id := range ids {
		if budget == 0 {
			break
		}
		if budget, err = k.pruneTopic(ctx, id, budget); err != nil {
			return err
		}
		if err := k.PruneCursor.Set(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// pruneTopic removes the topic's oldest entries and returns the budget left.
// It stops before the oldest pending command, so that what remains has no
// hole and no waiting command loses its entry. The command's result, when it
// comes, queues the topic again.
func (k *Keeper) pruneTopic(ctx sdk.Context, id string, budget uint64) (uint64, error) {
	t, err := k.Topics.Get(ctx, id)
	if err != nil {
		return 0, err
	}
	end := t.FirstSequence
	if t.RetainEntries > 0 && t.NextSequence-t.FirstSequence > t.RetainEntries {
		end = t.NextSequence - t.RetainEntries
	}
	if err := k.ByState.Walk(ctx, collections.NewSuperPrefixedTripleRange[string, int32, uint64](id, int32(types.CommandState_COMMAND_STATE_PENDING)),
		func(key collections.Triple[string, int32, uint64], _ string) (bool, error) {
			end = min(end, key.K3())
			return true, nil
		}); err != nil {
		return 0, err
	}
	for ; t.FirstSequence < end && budget > 0; budget-- {
		if err := k.Entries.Remove(ctx, collections.Join(id, t.FirstSequence)); err != nil {
			return 0, err
		}
		t.FirstSequence++
	}
	if t.FirstSequence == end {
		if err := k.PruneQueue.Remove(ctx, id); err != nil {
			return 0, err
		}
	}
	return budget, k.Topics.Set(ctx, id, t)
}
