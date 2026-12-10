package keeper

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"cosmossdk.io/math"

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

func (k Keeper) slashRedelegations(ctx context.Context, valAddr sdk.ValAddress, fraction math.LegacyDec) error {
	store := k.storeService.OpenKVStore(ctx)
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	// Slash all immature re-delegations
	redelegationIterator := k.IterateRedelegationsBySrcValidator(ctx, valAddr)
	defer redelegationIterator.Close()
	for ; redelegationIterator.Valid(); redelegationIterator.Next() {
		redelegationKey, completion, err := types.ParseRedelegationIndexForRedelegationKey(redelegationIterator.Key())
		if err != nil {
			return err
		}
		// Skip if redelegation is already mature
		if completion.Before(sdkCtx.BlockTime()) {
			continue
		}
		b, err := store.Get(redelegationKey)
		if err != nil {
			return err
		}
		if b == nil {
			continue
		}
		var redelegation types.Redelegation
		k.cdc.MustUnmarshal(b, &redelegation)
		tokensToSlash := fraction.MulInt(redelegation.Balance.Amount).TruncateInt()
		if tokensToSlash.IsZero() {
			continue
		}

		delAddr, err := sdk.AccAddressFromBech32(redelegation.DelegatorAddress)
		if err != nil {
			return err
		}
		dstValAddr, err := sdk.ValAddressFromBech32(redelegation.DstValidatorAddress)
		if err != nil {
			return err
		}
		// A destination that has left the validator set holds nothing to slash.
		// Returning an error here would discard the slash of every other
		// delegation to the source validator.
		if _, err = k.stakingKeeper.GetValidator(ctx, dstValAddr); errors.Is(err, stakingtypes.ErrNoValidatorFound) {
			continue
		}
		dstVal, err := k.GetAllianceValidator(ctx, dstValAddr)
		if err != nil {
			return err
		}

		_, err = k.ClaimDelegationRewards(ctx, delAddr, dstVal, redelegation.Balance.Denom)
		if err != nil {
			return err
		}

		delegation, found := k.GetDelegation(ctx, delAddr, dstValAddr, redelegation.Balance.Denom)
		if !found {
			continue
		}

		asset, found := k.GetAssetByDenom(ctx, redelegation.Balance.Denom)
		if !found {
			continue
		}

		// Slash delegation shares
		slashedCoin := sdk.NewCoin(redelegation.Balance.Denom, tokensToSlash)
		sharesToSlash, err := k.ValidateDelegatedAmount(delegation, slashedCoin, dstVal, asset)
		if errors.Is(err, stakingtypes.ErrInsufficientShares) {
			// The delegator has undelegated part of what it moved here. Slash
			// what is left, as x/staking does, so that the slash of the source
			// validator still goes through.
			sharesToSlash, err = delegation.Shares, nil
		}
		if err != nil {
			return err
		}
		dstVal.TotalDelegatorShares = sdk.DecCoins(dstVal.TotalDelegatorShares).Sub(sdk.NewDecCoins(sdk.NewDecCoinFromDec(asset.Denom, sharesToSlash)))
		if err = k.SetValidator(ctx, dstVal); err != nil {
			return err
		}

		delegation.Shares = delegation.Shares.Sub(sharesToSlash)
		if err = k.SetDelegation(ctx, delAddr, dstValAddr, asset.Denom, delegation); err != nil {
			return err
		}
		redelegation.Balance = redelegation.Balance.Sub(slashedCoin)
		if err = store.Set(redelegationKey, k.cdc.MustMarshal(&redelegation)); err != nil {
			return err
		}
	}
	return nil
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
