package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/liquidstaking/types"
)

// arrivalPrune is how many expired entries one new arrival removes from the
// same validator, so a validator's entries cannot outgrow the blocks of one
// unbonding period.
const arrivalPrune = 2

func (k *Keeper) arrivalBase(ctx context.Context, operator string) (types.ArrivalBase, bool, error) {
	base, err := k.ArrivalBases.Get(ctx, operator)
	if errors.Is(err, collections.ErrNotFound) {
		return types.ArrivalBase{Validator: operator, Cumulative: math.ZeroInt()}, false, nil
	}
	return base, err == nil, err
}

// arrivedThrough is everything the module had added to the validator by the
// newest entry below height, or by the newest entry of all when height is
// nil. Without such an entry it is the base.
func (k *Keeper) arrivedThrough(ctx context.Context, base types.ArrivalBase, height *int64) (math.Int, error) {
	rng := collections.NewPrefixedPairRange[string, int64](base.Validator)
	if height != nil {
		rng = rng.EndExclusive(*height)
	}
	iter, err := k.Arrivals.Iterate(ctx, rng.Descending())
	if err != nil {
		return math.Int{}, err
	}
	defer iter.Close()
	if !iter.Valid() {
		return base.Cumulative, nil
	}
	entry, err := iter.Value()
	return entry.Cumulative, err
}

// arrivedSince is the stake the module added to the validator at or after
// height. It was not at the validator for an infraction at that height.
//
// The answer is never too large. Arrivals before the validator's floor are
// left out, and when entries at or after height have expired and been
// removed, what they held is left out as well.
func (k *Keeper) arrivedSince(ctx context.Context, addr sdk.ValAddress, height int64) (math.Int, error) {
	base, found, err := k.arrivalBase(ctx, addr.String())
	if err != nil || !found {
		return math.ZeroInt(), err
	}
	if base.FloorHeight > height {
		height = base.FloorHeight
	}
	total, err := k.arrivedThrough(ctx, base, nil)
	if err != nil {
		return math.Int{}, err
	}
	before, err := k.arrivedThrough(ctx, base, &height)
	if err != nil {
		return math.Int{}, err
	}
	return total.Sub(before), nil
}

// addArrival records stake the module added to a validator in this block,
// by deposit, compounding or redelegation.
func (k *Keeper) addArrival(goCtx context.Context, addr sdk.ValAddress, amount math.Int) error {
	if !amount.IsPositive() {
		return nil
	}
	ctx := sdk.UnwrapSDKContext(goCtx)
	operator := addr.String()
	base, found, err := k.arrivalBase(ctx, operator)
	if err != nil {
		return err
	}
	key := collections.Join(operator, ctx.BlockHeight())
	entry, err := k.Arrivals.Get(ctx, key)
	switch {
	case errors.Is(err, collections.ErrNotFound):
		total, err := k.arrivedThrough(ctx, base, nil)
		if err != nil {
			return err
		}
		unbonding, err := k.staking.UnbondingTime(ctx)
		if err != nil {
			return err
		}
		entry = types.ArrivalEntry{
			Validator: operator, Height: ctx.BlockHeight(), Cumulative: total, ExpiryTime: ctx.BlockTime().Add(unbonding),
		}
	case err != nil:
		return err
	}
	entry.Cumulative = entry.Cumulative.Add(amount)
	if err := k.Arrivals.Set(ctx, key, entry); err != nil {
		return err
	}

	// Remove the oldest expired entries and carry their total in the base.
	iter, err := k.Arrivals.Iterate(ctx, collections.NewPrefixedPairRange[string, int64](operator).EndExclusive(ctx.BlockHeight()))
	if err != nil {
		return err
	}
	var expired []types.ArrivalEntry
	for ; iter.Valid() && len(expired) < arrivalPrune; iter.Next() {
		old, err := iter.Value()
		if err != nil {
			iter.Close()
			return err
		}
		if old.ExpiryTime.After(ctx.BlockTime()) {
			break
		}
		expired = append(expired, old)
	}
	iter.Close()
	for _, old := range expired {
		if err := k.Arrivals.Remove(ctx, collections.Join(operator, old.Height)); err != nil {
			return err
		}
		base.Cumulative = old.Cumulative
	}
	if !found || len(expired) > 0 {
		return k.ArrivalBases.Set(ctx, operator, base)
	}
	return nil
}

// raiseArrivalFloor stops arrivals before height from counting. It is called
// when the validator is slashed: the slash shrank the stake those arrivals
// brought, and the recorded amounts would overstate it.
func (k *Keeper) raiseArrivalFloor(ctx context.Context, operator string, height int64) error {
	base, found, err := k.arrivalBase(ctx, operator)
	if err != nil || !found || base.FloorHeight >= height {
		return err
	}
	base.FloorHeight = height
	return k.ArrivalBases.Set(ctx, operator, base)
}
