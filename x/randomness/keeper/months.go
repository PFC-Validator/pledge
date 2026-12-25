package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/randomness/types"
)

// BeginBlocker records the first height of each month. It must run in every
// block. An obligation keeps only the height of its funding, and an audit
// needs the month.
func (k *Keeper) BeginBlocker(ctx sdk.Context) error {
	period := types.PeriodOf(ctx.BlockTime())
	if has, err := k.Months.Has(ctx, period); err != nil || has {
		return err
	}
	return k.Months.Set(ctx, period, ctx.BlockHeight())
}

// span is the heights of a month, both ends included.
type span struct{ first, last int64 }

// span returns the heights of a month that is over.
func (k *Keeper) span(ctx sdk.Context, period string) (span, error) {
	first, err := k.Months.Get(ctx, period)
	if errors.Is(err, collections.ErrNotFound) {
		return span{}, errorsmod.Wrapf(pledgeway.ErrState, "no block is known to be in %s", period)
	}
	if err != nil {
		return span{}, err
	}
	next := int64(0)
	err = k.Months.Walk(ctx, new(collections.Range[string]).StartExclusive(period), func(_ string, height int64) (bool, error) {
		next = height
		return true, nil
	})
	if err == nil && next == 0 {
		err = errorsmod.Wrapf(pledgeway.ErrState, "the last height of %s is not known", period)
	}
	return span{first, next - 1}, err
}
