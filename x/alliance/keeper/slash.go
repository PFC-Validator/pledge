package keeper

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"cosmossdk.io/math"

	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	"github.com/terra-money/core/v2/x/alliance/types"
)

// SlashValidator works by reducing the amount of validator shares for all alliance assets by a `fraction`
// This effectively reallocates tokens from slashed validators to good validators
// On top of slashing currently bonded delegations, we also slash re-delegations and un-delegations
// that are still in the progress of unbonding
func (k Keeper) SlashValidator(ctx context.Context, valAddr sdk.ValAddress, fraction math.LegacyDec) error {
	// Slashing must be checked otherwise we can end up slashing incorrect amounts
	if fraction.LTE(math.LegacyZeroDec()) || fraction.GT(math.LegacyOneDec()) {
		return fmt.Errorf("slashed fraction must be greater than 0 and less than or equal to 1: %d", fraction)
	}

	// Commit the share and balance updates together.
	slashCtx, writeSlash := sdk.UnwrapSDKContext(ctx).CacheContext()
	val, err := k.GetAllianceValidator(slashCtx, valAddr)
	if err != nil {
		return err
	}
	// slashedValidatorShares accumulates the final validator shares after slashing
	slashedValidatorShares := sdk.NewDecCoins()
	for _, share := range val.ValidatorShares {
		sharesToSlash := share.Amount.Mul(fraction)
		sharesAfterSlashing := sdk.NewDecCoinFromDec(share.Denom, share.Amount.Sub(sharesToSlash))
		slashedValidatorShares = slashedValidatorShares.Add(sharesAfterSlashing)
		asset, found := k.GetAssetByDenom(slashCtx, share.Denom)
		if !found {
			return types.ErrUnknownAsset
		}
		asset.TotalValidatorShares = asset.TotalValidatorShares.Sub(sharesToSlash)
		if err = k.SetAsset(slashCtx, asset); err != nil {
			return err
		}
	}
	val.ValidatorShares = slashedValidatorShares
	if err = k.SetValidator(slashCtx, val); err != nil {
		return err
	}

	err = k.slashRedelegations(slashCtx, valAddr, fraction)
	if err != nil {
		return err
	}

	err = k.slashUndelegations(slashCtx, valAddr, fraction)
	if err != nil {
		return err
	}
	writeSlash()
	return nil
}

// slashRedelegations slashes what was redelegated away from valAddr and has
// not matured. Each redelegation is slashed on its own branch of state: one
// that cannot be slashed is logged and skipped, because an error returned from
// here would discard the slash of every other delegation to valAddr.
func (k Keeper) slashRedelegations(ctx context.Context, valAddr sdk.ValAddress, fraction math.LegacyDec) error {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	type immature struct {
		key        []byte
		completion time.Time
	}
	var redelegations []immature
	redelegationIterator := k.IterateRedelegationsBySrcValidator(ctx, valAddr)
	for ; redelegationIterator.Valid(); redelegationIterator.Next() {
		redelegationKey, completion, err := types.ParseRedelegationIndexForRedelegationKey(redelegationIterator.Key())
		if err != nil {
			_ = redelegationIterator.Close()
			return err
		}
		// Skip if redelegation is already mature
		if completion.Before(sdkCtx.BlockTime()) {
			continue
		}
		redelegations = append(redelegations, immature{key: redelegationKey, completion: completion})
	}
	if err := redelegationIterator.Close(); err != nil {
		return err
	}

	// A destination's undelegations are read once, however many redelegations
	// point at it.
	unbondings := destinationUnbondings{}
	for _, redelegation := range redelegations {
		err := isolated(ctx, func(ctx context.Context) error {
			return k.slashRedelegation(ctx, redelegation.key, redelegation.completion, fraction, unbondings)
		})
		if err != nil {
			k.Logger(sdkCtx).Error("failed to slash an alliance redelegation",
				"validator", valAddr.String(), "completion", redelegation.completion, "error", err)
		}
	}
	return nil
}

// slashRedelegation takes the slash of one redelegation at its destination:
// first from what the delegator has since started unbonding there, then from
// what is still delegated, which is the order x/staking uses.
func (k Keeper) slashRedelegation(ctx context.Context, redelegationKey []byte, completion time.Time, fraction math.LegacyDec, unbondings destinationUnbondings) error {
	store := k.storeService.OpenKVStore(ctx)
	b, err := store.Get(redelegationKey)
	if err != nil {
		return err
	}
	if b == nil {
		return nil
	}
	var redelegation types.Redelegation
	k.cdc.MustUnmarshal(b, &redelegation)
	tokensToSlash := fraction.MulInt(redelegation.Balance.Amount).TruncateInt()
	if tokensToSlash.IsZero() {
		return nil
	}
	denom := redelegation.Balance.Denom

	delAddr, err := sdk.AccAddressFromBech32(redelegation.DelegatorAddress)
	if err != nil {
		return err
	}
	dstValAddr, err := sdk.ValAddressFromBech32(redelegation.DstValidatorAddress)
	if err != nil {
		return err
	}

	queued, err := k.unbondingsAtDestination(ctx, unbondings, dstValAddr, denom, delAddr)
	if err != nil {
		return err
	}
	remaining, err := k.slashUnbondingAtDestination(ctx, delAddr, dstValAddr, denom, completion, tokensToSlash, queued)
	if err != nil {
		return err
	}
	if remaining.IsPositive() {
		if err = k.slashDelegationAtDestination(ctx, delAddr, dstValAddr, sdk.NewCoin(denom, remaining)); err != nil {
			return err
		}
	}

	redelegation.Balance = redelegation.Balance.SubAmount(tokensToSlash)
	return store.Set(redelegationKey, k.cdc.MustMarshal(&redelegation))
}

// queuedUnbonding locates the queue that holds a delegator's undelegations
// completing at one time.
type queuedUnbonding struct {
	completion time.Time
	queueKey   []byte
}

// destinationUnbondings holds, for each destination validator read so far, its
// index of undelegations grouped by denomination and delegator.
type destinationUnbondings map[string]map[string][]queuedUnbonding

// unbondingsAtDestination returns where the delegator's undelegations of denom
// from the validator are queued, in order of completion.
func (k Keeper) unbondingsAtDestination(
	ctx context.Context,
	read destinationUnbondings,
	valAddr sdk.ValAddress,
	denom string,
	delAddr sdk.AccAddress,
) ([]queuedUnbonding, error) {
	byDelegator, ok := read[string(valAddr)]
	if !ok {
		byDelegator = map[string][]queuedUnbonding{}
		prefix := types.GetUndelegationsIndexOrderedByValidatorKey(valAddr)
		iter := storetypes.KVStorePrefixIterator(runtime.KVStoreAdapter(k.storeService.OpenKVStore(ctx)), prefix)
		for ; iter.Valid(); iter.Next() {
			key := iter.Key()
			queueKey, completion, _, err := types.ParseUnbondingIndexKey(key)
			if err != nil {
				_ = iter.Close()
				return nil, err
			}
			// What follows the validator and the completion time is the
			// denomination and the delegator.
			rest := string(key[len(prefix)+1+int(key[len(prefix)]):])
			byDelegator[rest] = append(byDelegator[rest], queuedUnbonding{completion: completion, queueKey: queueKey})
		}
		if err := iter.Close(); err != nil {
			return nil, err
		}
		read[string(valAddr)] = byDelegator
	}
	return byDelegator[string(types.GetPartialUnbondingKeySuffix(denom, delAddr))], nil
}

// slashUnbondingAtDestination takes up to amount from what the delegator has
// unbonding at the destination of a redelegation and sends it to the fee
// collector, as slashUndelegations does. It returns what is left to take.
//
// An undelegation carries no record of where its tokens came from, so the
// redelegation's completion time stands in for that: both periods last the
// unbonding time, and an undelegation that completes before the redelegation
// does was started before it. That holds while the unbonding time stays the
// same. If governance shortens it between the two, the undelegation completes
// first and is not reached.
func (k Keeper) slashUnbondingAtDestination(
	ctx context.Context,
	delAddr sdk.AccAddress,
	dstValAddr sdk.ValAddress,
	denom string,
	redelegationCompletion time.Time,
	amount math.Int,
	queued []queuedUnbonding,
) (remaining math.Int, err error) {
	store := k.storeService.OpenKVStore(ctx)
	remaining = amount
	delegatorAddress, validatorAddress := delAddr.String(), dstValAddr.String()
	for _, unbonding := range queued {
		if remaining.IsZero() {
			break
		}
		if unbonding.completion.Before(redelegationCompletion) {
			continue
		}
		b, err := store.Get(unbonding.queueKey)
		if err != nil {
			return amount, err
		}
		if b == nil {
			continue
		}
		var queue types.QueuedUndelegation
		k.cdc.MustUnmarshal(b, &queue)
		taken := math.ZeroInt()
		for _, entry := range queue.Entries {
			if entry.Balance.Denom != denom ||
				!strings.EqualFold(entry.ValidatorAddress, validatorAddress) ||
				!strings.EqualFold(entry.DelegatorAddress, delegatorAddress) {
				continue
			}
			slashed := math.MinInt(remaining, entry.Balance.Amount)
			entry.Balance = entry.Balance.SubAmount(slashed)
			remaining = remaining.Sub(slashed)
			taken = taken.Add(slashed)
		}
		if taken.IsZero() {
			continue
		}
		if err = store.Set(unbonding.queueKey, k.cdc.MustMarshal(&queue)); err != nil {
			return amount, err
		}
		err = k.bankKeeper.SendCoinsFromModuleToModule(ctx, types.ModuleName, k.feeCollectorName, sdk.NewCoins(sdk.NewCoin(denom, taken)))
		if err != nil {
			return amount, err
		}
	}
	return remaining, nil
}

// slashDelegationAtDestination removes the shares that stand for slashedCoin
// from what the delegator still has delegated at the destination of a
// redelegation, or all of them when there are fewer.
func (k Keeper) slashDelegationAtDestination(ctx context.Context, delAddr sdk.AccAddress, dstValAddr sdk.ValAddress, slashedCoin sdk.Coin) error {
	// A destination that has left the validator set holds nothing to slash.
	if _, err := k.stakingKeeper.GetValidator(ctx, dstValAddr); errors.Is(err, stakingtypes.ErrNoValidatorFound) {
		return nil
	}
	dstVal, err := k.GetAllianceValidator(ctx, dstValAddr)
	if err != nil {
		return err
	}
	asset, found := k.GetAssetByDenom(ctx, slashedCoin.Denom)
	if !found {
		return nil
	}
	// The delegator may have undelegated everything it moved here.
	if _, found = k.GetDelegation(ctx, delAddr, dstValAddr, asset.Denom); !found {
		return nil
	}
	if _, err = k.ClaimDelegationRewards(ctx, delAddr, dstVal, asset.Denom); err != nil {
		return err
	}
	// Claiming rewards rewrites the delegation.
	delegation, found := k.GetDelegation(ctx, delAddr, dstValAddr, asset.Denom)
	if !found {
		return nil
	}

	sharesToSlash, err := k.ValidateDelegatedAmount(delegation, slashedCoin, dstVal, asset)
	if errors.Is(err, stakingtypes.ErrInsufficientShares) {
		// Less is delegated here than the slash asks for. Take what there is.
		sharesToSlash, err = delegation.Shares, nil
	}
	if err != nil {
		return err
	}
	if !sharesToSlash.IsPositive() {
		return nil
	}

	// The validator gives up the same part of its share of the asset as the
	// delegator gives up of the validator, which moves the slashed tokens to
	// every holder of the asset, as SlashValidator does. Taking delegator
	// shares alone would hand the tokens to the other delegators of this
	// validator, and back to the delegator itself when it is the only one.
	validatorSharesToSlash := dstVal.ValidatorSharesWithDenom(asset.Denom).
		Mul(sharesToSlash).Quo(dstVal.TotalDelegationSharesWithDenom(asset.Denom))
	asset.TotalValidatorShares = asset.TotalValidatorShares.Sub(validatorSharesToSlash)
	if err = k.SetAsset(ctx, asset); err != nil {
		return err
	}
	dstVal.ReduceShares(
		sdk.NewDecCoins(sdk.NewDecCoinFromDec(asset.Denom, sharesToSlash)),
		sdk.NewDecCoins(sdk.NewDecCoinFromDec(asset.Denom, validatorSharesToSlash)),
	)
	if err = k.SetValidator(ctx, dstVal); err != nil {
		return err
	}

	delegation.Shares = delegation.Shares.Sub(sharesToSlash)
	return k.SetDelegation(ctx, delAddr, dstValAddr, asset.Denom, delegation)
}

func (k Keeper) slashUndelegations(ctx context.Context, valAddr sdk.ValAddress, fraction math.LegacyDec) error {
	store := k.storeService.OpenKVStore(ctx)
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	validatorAddress := valAddr.String()
	undelegationIterator := k.IterateUndelegationsBySrcValidator(ctx, valAddr)
	defer undelegationIterator.Close()
	for ; undelegationIterator.Valid(); undelegationIterator.Next() {
		undelegationKey, completion, denom, err := types.ParseUnbondingIndexKey(undelegationIterator.Key())
		if err != nil {
			return err
		}
		// Skip if undelegation is already mature
		if completion.Before(sdkCtx.BlockTime()) {
			continue
		}
		b, err := store.Get(undelegationKey)
		if err != nil {
			return err
		}
		var undelegations types.QueuedUndelegation
		k.cdc.MustUnmarshal(b, &undelegations)

		// Slash undelegations by sending slashed tokens to fee pool
		for _, entry := range undelegations.Entries {
			if entry.Balance.Denom != denom || !strings.EqualFold(entry.ValidatorAddress, validatorAddress) {
				continue
			}
			tokensToSlash := fraction.MulInt(entry.Balance.Amount).TruncateInt()
			entry.Balance = sdk.NewCoin(entry.Balance.Denom, entry.Balance.Amount.Sub(tokensToSlash))
			coinToSlash := sdk.NewCoin(entry.Balance.Denom, tokensToSlash)
			err = k.bankKeeper.SendCoinsFromModuleToModule(ctx, types.ModuleName, k.feeCollectorName, sdk.NewCoins(coinToSlash))
			if err != nil {
				return err
			}
		}
		b = k.cdc.MustMarshal(&undelegations)
		err = store.Set(undelegationKey, b)
		if err != nil {
			return err
		}
	}
	return nil
}
