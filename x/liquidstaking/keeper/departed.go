package keeper

import (
	"context"
	"fmt"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	"github.com/terra-money/core/v2/x/liquidstaking/types"
)

var _ stakingtypes.DepartedStakeBiller = (*Keeper)(nil)

// SlashDepartedStake is called by x/staking while it slashes a validator.
// It bills the stake the module redelegated away from that validator at or
// after the infraction and returns the amount x/staking deducts from the
// validator's remaining slash.
//
// It never fails the slash. If the bill cannot be settled, nothing of it is
// kept, the module pauses with the reason, and the slash proceeds as it
// would without this module.
func (k *Keeper) SlashDepartedStake(
	goCtx context.Context, valAddr sdk.ValAddress, infractionHeight int64, slashFactor math.LegacyDec, infraction stakingtypes.Infraction,
) (charged math.Int, err error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	failed := func(reason string) {
		charged, err = math.ZeroInt(), nil
		if pauseErr := k.setPause(ctx, "departed stake could not be billed for a slash of "+valAddr.String()+": "+reason); pauseErr != nil {
			k.Logger(ctx).Error("cannot record the pause", "error", pauseErr)
		}
	}
	defer func() {
		if r := recover(); r != nil {
			failed(fmt.Sprintf("panic: %v", r))
		}
	}()
	cache, commit := ctx.CacheContext()
	charged, billErr := k.billDeparted(cache, valAddr, infractionHeight, slashFactor, infraction)
	if billErr != nil {
		failed(billErr.Error())
		return charged, nil
	}
	commit()
	return charged, nil
}

func (k *Keeper) billDeparted(
	ctx sdk.Context, valAddr sdk.ValAddress, infractionHeight int64, slashFactor math.LegacyDec, infraction stakingtypes.Infraction,
) (math.Int, error) {
	zero := math.ZeroInt()
	if err := k.faultAt("departed:bill"); err != nil {
		return zero, err
	}
	source := valAddr.String()
	// One charge per source, infraction height and reason.
	chargeKey := collections.Join(source, collections.Join(infractionHeight, int64(infraction)))
	if has, err := k.Charged.Has(ctx, chargeKey); err != nil || has {
		return zero, err
	}
	now := ctx.BlockTime()
	type update struct {
		key   departedKey
		entry types.DepartedEntry
	}
	var updates []update
	theoretical, actual := zero, zero
	if err := k.Departed.Walk(ctx, collections.NewPrefixedPairRange[string, collections.Pair[int64, uint64]](source),
		func(key departedKey, e types.DepartedEntry) (bool, error) {
			// Stake that left before the infraction was not there to commit
			// it, and an expired entry is no longer liable.
			if e.CreationHeight < infractionHeight || !e.ExpiryTime.After(now) {
				return false, nil
			}
			charge := slashFactor.MulInt(e.InitialBalance).TruncateInt()
			burn := math.MinInt(charge, e.RemainingBalance)
			e.RemainingBalance = e.RemainingBalance.Sub(burn)
			theoretical, actual = theoretical.Add(charge), actual.Add(burn)
			updates = append(updates, update{key, e})
			return false, nil
		}); err != nil {
		return zero, err
	}
	if len(updates) == 0 {
		return zero, nil
	}
	for _, u := range updates {
		if err := k.Departed.Set(ctx, u.key, u.entry); err != nil {
			return zero, err
		}
	}

	// Burn the charge from the module's current delegations in
	// validator-address order. The path the stake took is not tracked.
	b, err := k.readBacking(ctx)
	if err != nil {
		return zero, err
	}
	left, burned := actual, zero
	for _, p := range b.positions {
		take := math.MinInt(left, p.tokens)
		if !take.IsPositive() {
			continue
		}
		got, shares, err := k.staking.BurnDelegation(ctx, k.delegator, p.addr, take)
		if err != nil {
			return zero, err
		}
		if err := k.recordShares(ctx, p.addr, shares.Neg()); err != nil {
			return zero, err
		}
		left, burned = left.Sub(got), burned.Add(got)
	}
	if err := k.adjust(ctx, func(a *types.Accounting) { a.DepartedStake = a.DepartedStake.Sub(actual) }); err != nil {
		return zero, err
	}
	unbonding, err := k.staking.UnbondingTime(ctx)
	if err != nil {
		return zero, err
	}
	if err := k.Charged.Set(ctx, chargeKey, types.ChargedInfraction{
		Validator: source, InfractionHeight: infractionHeight, Reason: int32(infraction),
		ExpiryTime: now.Add(unbonding), Charged: theoretical, Burned: burned,
	}); err != nil {
		return zero, err
	}
	ctx.EventManager().EmitEvent(sdk.NewEvent("liquidstaking_departed_slash",
		sdk.NewAttribute("validator", source), sdk.NewAttribute("infraction_height", fmt.Sprint(infractionHeight)),
		sdk.NewAttribute("charged", theoretical.String()), sdk.NewAttribute("burned", burned.String())))
	if left.GT(math.NewInt(int64(len(b.positions)))) {
		k.Logger(ctx).Error("the module's delegations did not cover a departed-stake charge", "validator", source, "short", left.String())
	}
	return theoretical, nil
}
