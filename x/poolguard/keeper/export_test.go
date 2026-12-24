package keeper

import (
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/poolguard/types"
)

// Check lets a test hand the guard a candidate that no message can make.
func (k *Keeper) Check(ctx sdk.Context, before, after types.Pool, r *types.Receipt) error {
	_, err := k.check(ctx, before, after, r)
	return err
}

// Proportional is the check of an operation that must not trade.
var Proportional = proportional
