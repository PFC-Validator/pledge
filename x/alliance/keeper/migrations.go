package keeper

import (
	"bytes"
	"context"
	"fmt"
	"time"

	"cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/alliance/types"
)

// MigrateV7State builds the validator-first delegation index and records the
// source slash provenance of pending undelegations. It refuses state in which
// an immature redelegation is not covered by either an attributable
// undelegation or the destination delegation; proceeding would silently end
// slash exposure.
func (k Keeper) MigrateV7State(ctx context.Context) error {
	if err := k.RebuildDelegationByValidatorIndex(ctx); err != nil {
		return fmt.Errorf("rebuild delegation validator index: %w", err)
	}
	if err := k.resetRedelegationUnbondingBalances(ctx); err != nil {
		return err
	}

	type queueRecord struct {
		key        []byte
		completion time.Time
		queue      types.QueuedUndelegation
	}
	store := k.storeService.OpenKVStore(ctx)
	iter := storetypes.KVStorePrefixIterator(runtime.KVStoreAdapter(store), types.UndelegationQueueKey)
	var queues []queueRecord
	for ; iter.Valid(); iter.Next() {
		completion, err := types.ParseUndelegationQueueKeyForCompletionTime(iter.Key())
		if err != nil {
			_ = iter.Close()
			return fmt.Errorf("parse undelegation queue key %x: %w", iter.Key(), err)
		}
		var queue types.QueuedUndelegation
		k.cdc.MustUnmarshal(iter.Value(), &queue)
		queues = append(queues, queueRecord{key: bytes.Clone(iter.Key()), completion: completion, queue: queue})
	}
	if err := iter.Close(); err != nil {
		return err
	}

	for i := range queues {
		for _, entry := range queues[i].queue.Entries {
			if entry == nil || !entry.Balance.IsValid() || entry.Balance.Amount.IsNegative() {
				return fmt.Errorf("invalid undelegation in queue %x", queues[i].key)
			}
			delAddr, err := sdk.AccAddressFromBech32(entry.DelegatorAddress)
			if err != nil {
				return err
			}
			dstVal, err := sdk.ValAddressFromBech32(entry.ValidatorAddress)
			if err != nil {
				return err
			}
			entry.RedelegationLiabilities, err = k.backfillRedelegationLiabilities(
				ctx, delAddr, dstVal, entry.Balance, queues[i].completion,
			)
			if err != nil {
				return err
			}
		}
		if err := store.Set(queues[i].key, k.cdc.MustMarshal(&queues[i].queue)); err != nil {
			return err
		}
	}
	return k.validateRedelegationCoverage(ctx)
}

func (k Keeper) resetRedelegationUnbondingBalances(ctx context.Context) error {
	store := k.storeService.OpenKVStore(ctx)
	iter := storetypes.KVStorePrefixIterator(runtime.KVStoreAdapter(store), types.RedelegationKey)
	type record struct {
		key   []byte
		value types.Redelegation
	}
	var records []record
	for ; iter.Valid(); iter.Next() {
		var value types.Redelegation
		k.cdc.MustUnmarshal(iter.Value(), &value)
		records = append(records, record{bytes.Clone(iter.Key()), value})
	}
	if err := iter.Close(); err != nil {
		return err
	}
	for _, record := range records {
		record.value.UnbondingBalance = sdk.NewCoin(record.value.Balance.Denom, math.ZeroInt())
		if err := store.Set(record.key, k.cdc.MustMarshal(&record.value)); err != nil {
			return err
		}
	}
	return nil
}

func (k Keeper) backfillRedelegationLiabilities(
	ctx context.Context,
	delAddr sdk.AccAddress,
	dstVal sdk.ValAddress,
	coin sdk.Coin,
	undelegationCompletion time.Time,
) ([]types.RedelegationLiability, error) {
	type record struct {
		key        []byte
		completion time.Time
		value      types.Redelegation
	}
	store := k.storeService.OpenKVStore(ctx)
	iter := storetypes.KVStorePrefixIterator(runtime.KVStoreAdapter(store), types.GetRedelegationsKey(delAddr, coin.Denom, dstVal))
	var records []record
	for ; iter.Valid(); iter.Next() {
		completion := types.ParseRedelegationKeyForCompletionTime(iter.Key())
		if completion.After(undelegationCompletion) || completion.Before(sdk.UnwrapSDKContext(ctx).BlockTime()) {
			continue
		}
		var value types.Redelegation
		k.cdc.MustUnmarshal(iter.Value(), &value)
		records = append(records, record{bytes.Clone(iter.Key()), completion, value})
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}

	remaining := coin.Amount
	liabilities := make([]types.RedelegationLiability, 0, len(records))
	for _, record := range records {
		if remaining.IsZero() {
			break
		}
		available := record.value.Balance.Amount.Sub(record.value.UnbondingBalance.Amount)
		allocated := math.MinInt(remaining, available)
		if !allocated.IsPositive() {
			continue
		}
		liabilities = append(liabilities, types.RedelegationLiability{
			SourceValidatorAddress:     record.value.SrcValidatorAddress,
			RedelegationCompletionTime: record.completion,
			Balance:                    sdk.NewCoin(coin.Denom, allocated),
		})
		record.value.UnbondingBalance = record.value.UnbondingBalance.AddAmount(allocated)
		if err := store.Set(record.key, k.cdc.MustMarshal(&record.value)); err != nil {
			return nil, err
		}
		remaining = remaining.Sub(allocated)
	}
	return liabilities, nil
}

func (k Keeper) validateRedelegationCoverage(ctx context.Context) error {
	type group struct {
		delAddr     sdk.AccAddress
		dstVal      sdk.ValAddress
		denom       string
		unbonded    math.Int
		undelegated math.Int
	}
	groups := map[string]group{}
	var iterateErr error
	k.IterateRedelegations(ctx, func(redelegation types.Redelegation, _ time.Time) bool {
		delAddr, err := sdk.AccAddressFromBech32(redelegation.DelegatorAddress)
		if err != nil {
			iterateErr = err
			return true
		}
		dstVal, err := sdk.ValAddressFromBech32(redelegation.DstValidatorAddress)
		if err != nil {
			iterateErr = err
			return true
		}
		unbonding := redelegation.UnbondingBalance
		if unbonding.Denom == "" {
			unbonding = sdk.NewCoin(redelegation.Balance.Denom, math.ZeroInt())
		}
		key := delAddr.String() + "\x00" + dstVal.String() + "\x00" + redelegation.Balance.Denom
		g, found := groups[key]
		if !found {
			g.unbonded = math.ZeroInt()
			g.undelegated = math.ZeroInt()
		}
		g.delAddr, g.dstVal, g.denom = delAddr, dstVal, redelegation.Balance.Denom
		g.unbonded = g.unbonded.Add(redelegation.Balance.Amount.Sub(unbonding.Amount))
		g.undelegated = g.undelegated.Add(unbonding.Amount)
		groups[key] = g
		return false
	})
	if iterateErr != nil {
		return fmt.Errorf("decode redelegation coverage address: %w", iterateErr)
	}

	for _, g := range groups {
		delegated := math.ZeroInt()
		if delegation, found := k.GetDelegation(ctx, g.delAddr, g.dstVal, g.denom); found {
			asset, found := k.GetAssetByDenom(ctx, g.denom)
			if !found {
				return fmt.Errorf("redelegation coverage references unknown asset %s", g.denom)
			}
			validator := k.removedAllianceValidator(ctx, g.dstVal)
			delegated = types.GetDelegationTokens(delegation, validator, asset).Amount
		}
		// Token/share rounding can leave a destination one token below the
		// nominal redelegation balance. A slash of the destination validator
		// also lowers the destination's value without changing Balance; that is
		// normal state, not the ambiguous legacy shape this check refuses.
		// Allow the loss a destination slash can explain, and no more.
		shortfall := g.unbonded.Sub(delegated)
		if !shortfall.IsPositive() {
			continue
		}
		allowed := math.LegacyOneDec().
			Sub(k.destinationSlashRatio(ctx, g.dstVal, g.denom)).
			MulInt(g.unbonded).
			TruncateInt().
			Add(math.OneInt())
		if shortfall.GT(allowed) {
			return fmt.Errorf(
				"redelegation liability for %s at %s is not covered: %s remains but only %s is delegated (attributed unbonding: %s)",
				g.delAddr, g.dstVal, g.unbonded, delegated, g.undelegated,
			)
		}
	}
	return nil
}

// destinationSlashRatio returns the fraction of the destination validator's
// delegation shares that remain after slashing. SlashValidator reduces
// ValidatorShares but not delegator shares, so a ratio below one means the
// destination has been slashed and a nominal redelegation balance can
// legitimately exceed the destination's current value.
func (k Keeper) destinationSlashRatio(ctx context.Context, dstVal sdk.ValAddress, denom string) math.LegacyDec {
	info, found := k.GetAllianceValidatorInfo(ctx, dstVal)
	if !found {
		return math.LegacyOneDec()
	}
	total := sdk.DecCoins(info.TotalDelegatorShares).AmountOf(denom)
	if !total.IsPositive() {
		return math.LegacyOneDec()
	}
	ratio := sdk.DecCoins(info.ValidatorShares).AmountOf(denom).Quo(total)
	if ratio.IsNegative() {
		return math.LegacyZeroDec()
	}
	if ratio.GT(math.LegacyOneDec()) {
		return math.LegacyOneDec()
	}
	return ratio
}
