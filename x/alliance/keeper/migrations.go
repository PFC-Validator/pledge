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
// source slash provenance of pending undelegations. An immature redelegation
// that says more than an attributable undelegation and the destination
// delegation hold between them is lowered to what they hold.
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
			if len(entry.RedelegationLiabilities) > 0 {
				if err = k.setUndelegationLiabilityIndex(ctx, delAddr, entry.Balance.Denom, dstVal, queues[i].completion); err != nil {
					return err
				}
			}
		}
		if err := store.Set(queues[i].key, k.cdc.MustMarshal(&queues[i].queue)); err != nil {
			return err
		}
	}
	return k.capRedelegationsAtCoverage(ctx)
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

// capRedelegationsAtCoverage lowers what an immature redelegation is still
// liable for to what its destination holds.
//
// Alliance up to v0.5.1 slashed a redelegation by taking shares from the
// destination delegation and left the recorded balance as it was, and a slash
// of the destination or a take rate lowers the delegation in the same way. In
// each case the record says more than is there to slash. Nothing brings the
// difference back, and an upgrade that stopped on it would stop on state every
// earlier slash leaves behind, so the record is corrected instead.
func (k Keeper) capRedelegationsAtCoverage(ctx context.Context) error {
	type record struct {
		key   []byte
		value types.Redelegation
	}
	type group struct {
		delAddr sdk.AccAddress
		dstVal  sdk.ValAddress
		denom   string
		records []record
		sources map[string]struct{}
		// free is what the records say is still delegated at the destination.
		free math.Int
	}
	store := k.storeService.OpenKVStore(ctx)
	iter := storetypes.KVStorePrefixIterator(runtime.KVStoreAdapter(store), types.RedelegationKey)
	groups := map[string]*group{}
	// Groups are written in the order the store lists them, not in map order.
	var order []string
	for ; iter.Valid(); iter.Next() {
		var redelegation types.Redelegation
		k.cdc.MustUnmarshal(iter.Value(), &redelegation)
		delAddr, err := sdk.AccAddressFromBech32(redelegation.DelegatorAddress)
		if err != nil {
			_ = iter.Close()
			return fmt.Errorf("decode redelegation coverage address: %w", err)
		}
		dstVal, err := sdk.ValAddressFromBech32(redelegation.DstValidatorAddress)
		if err != nil {
			_ = iter.Close()
			return fmt.Errorf("decode redelegation coverage address: %w", err)
		}
		if redelegation.UnbondingBalance.Denom == "" {
			redelegation.UnbondingBalance = sdk.NewCoin(redelegation.Balance.Denom, math.ZeroInt())
		}
		id := delAddr.String() + "\x00" + dstVal.String() + "\x00" + redelegation.Balance.Denom
		g, found := groups[id]
		if !found {
			g = &group{
				delAddr: delAddr,
				dstVal:  dstVal,
				denom:   redelegation.Balance.Denom,
				sources: map[string]struct{}{},
				free:    math.ZeroInt(),
			}
			groups[id] = g
			order = append(order, id)
		}
		g.records = append(g.records, record{key: bytes.Clone(iter.Key()), value: redelegation})
		free := redelegation.Balance.Amount.Sub(redelegation.UnbondingBalance.Amount)
		if free.IsPositive() {
			g.sources[redelegation.SrcValidatorAddress] = struct{}{}
		}
		g.free = g.free.Add(free)
	}
	if err := iter.Close(); err != nil {
		return err
	}

	logger := k.Logger(sdk.UnwrapSDKContext(ctx))
	for _, id := range order {
		g := groups[id]
		delegated := math.ZeroInt()
		if delegation, found := k.GetDelegation(ctx, g.delAddr, g.dstVal, g.denom); found {
			// A delegation left behind by a deleted asset holds nothing.
			if asset, found := k.GetAssetByDenom(ctx, g.denom); found {
				validator := k.removedAllianceValidator(ctx, g.dstVal)
				delegated = types.GetDelegationTokens(delegation, validator, asset).Amount
			}
		}
		// Token and share rounding can leave a destination one token below
		// what was redelegated to it. That is not a loss to correct.
		if g.free.LTE(delegated.Add(math.OneInt())) {
			continue
		}
		// Destination coverage does not say which source caused a historic
		// shortfall. Dividing one source's slash across several source records
		// would silently end part of another source's slash exposure.
		if len(g.sources) > 1 {
			return fmt.Errorf(
				"redelegation coverage for %s at %s is ambiguous across %d source validators: %s remains but only %s is delegated",
				g.delAddr, g.dstVal, len(g.sources), g.free, delegated,
			)
		}
		for _, record := range g.records {
			free := record.value.Balance.Amount.Sub(record.value.UnbondingBalance.Amount)
			covered := free.Mul(delegated).Quo(g.free)
			if covered.Equal(free) {
				continue
			}
			lowered := record.value.UnbondingBalance.Amount.Add(covered)
			logger.Info("lowered an alliance redelegation to what its destination holds",
				"delegator", record.value.DelegatorAddress,
				"source", record.value.SrcValidatorAddress,
				"destination", record.value.DstValidatorAddress,
				"from", record.value.Balance.String(),
				"to", lowered.String())
			record.value.Balance = sdk.NewCoin(g.denom, lowered)
			if err := store.Set(record.key, k.cdc.MustMarshal(&record.value)); err != nil {
				return err
			}
		}
	}
	return nil
}
