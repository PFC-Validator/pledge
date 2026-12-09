package v6

import (
	"bytes"
	"context"
	"fmt"

	storetypes "cosmossdk.io/core/store"
	"cosmossdk.io/math"
	kvtypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	"github.com/terra-money/core/v2/x/alliance/types"
)

// Migrate reconciles the staking pools and moves pending v5 redelegations to
// their source-aware keys without ending slash exposure or transitive locks.
func Migrate(storeService storetypes.KVStoreService, sk types.StakingKeeper, bk types.BankKeeper) func(ctx sdk.Context) error {
	return func(ctx sdk.Context) error {
		cacheCtx, write := ctx.CacheContext()
		if err := migrateLegacyRedelegations(cacheCtx, storeService); err != nil {
			return err
		}
		if err := reconcileBondedPool(cacheCtx, sk, bk); err != nil {
			return fmt.Errorf("reconcile staking pools: %w", err)
		}
		write()
		return nil
	}
}

// MigrateLegacyRedelegations moves the v5 primary records, completion queue and
// source-validator index into their source-aware v6 keyspaces. Keeping the
// records is security critical: deleting an immature redelegation would let it
// evade a later slash of its source validator and remove its transitive lock.
//
// The v5 primary key omitted the source validator and therefore merged records
// from multiple sources. Its queue retained each source, so the queue is the
// authoritative input used to reconstruct the v6 primary records. The old
// primary balance and index are checked before any old key is removed.
func MigrateLegacyRedelegations(ctx context.Context, storeService storetypes.KVStoreService) error {
	cacheCtx, write := sdk.UnwrapSDKContext(ctx).CacheContext()
	if err := migrateLegacyRedelegations(cacheCtx, storeService); err != nil {
		return err
	}
	write()
	return nil
}

func migrateLegacyRedelegations(ctx context.Context, storeService storetypes.KVStoreService) error {
	store := storeService.OpenKVStore(ctx)
	legacyPrimaryPrefix := []byte{0x22}
	legacyQueuePrefix := []byte{0x23}
	legacyIndexPrefix := []byte{0x31}

	type primaryTotal struct {
		key    []byte
		amount math.Int
		denom  string
	}
	primaryTotals := map[string]primaryTotal{}
	var primaryOrder []string
	expectedIndexes := map[string]struct{}{}
	migratedPrimary := map[string]struct{}{}
	migratedIndexes := map[string]struct{}{}

	iter, err := store.Iterator(legacyQueuePrefix, kvtypes.PrefixEndBytes(legacyQueuePrefix))
	if err != nil {
		return err
	}
	for ; iter.Valid(); iter.Next() {
		completion, err := sdk.ParseTimeBytes(iter.Key()[len(legacyQueuePrefix):])
		if err != nil {
			_ = iter.Close()
			return fmt.Errorf("parse legacy redelegation completion: %w", err)
		}
		var queued types.QueuedRedelegation
		if err := queued.Unmarshal(iter.Value()); err != nil {
			_ = iter.Close()
			return fmt.Errorf("decode legacy redelegation queue: %w", err)
		}
		if len(queued.Entries) == 0 {
			_ = iter.Close()
			return fmt.Errorf("legacy redelegation queue at %s is empty", completion)
		}
		newQueueKey := types.GetRedelegationQueueKey(completion)
		b, err := store.Get(newQueueKey)
		if err != nil {
			_ = iter.Close()
			return err
		}
		if b != nil {
			_ = iter.Close()
			return fmt.Errorf("redelegation queue key collision at %x", newQueueKey)
		}

		for _, entry := range queued.Entries {
			if entry == nil || !entry.Balance.IsValid() || !entry.Balance.IsPositive() {
				_ = iter.Close()
				return fmt.Errorf("legacy redelegation queue at %s has an invalid entry", completion)
			}
			delAddr, err := sdk.AccAddressFromBech32(entry.DelegatorAddress)
			if err != nil {
				_ = iter.Close()
				return fmt.Errorf("decode legacy redelegation delegator: %w", err)
			}
			srcVal, err := sdk.ValAddressFromBech32(entry.SrcValidatorAddress)
			if err != nil {
				_ = iter.Close()
				return fmt.Errorf("decode legacy redelegation source: %w", err)
			}
			dstVal, err := sdk.ValAddressFromBech32(entry.DstValidatorAddress)
			if err != nil {
				_ = iter.Close()
				return fmt.Errorf("decode legacy redelegation destination: %w", err)
			}

			legacyPrimary := append(types.GetRedelegationsKey(delAddr, entry.Balance.Denom, dstVal), sdk.FormatTimeBytes(completion)...)
			legacyPrimary[0] = legacyPrimaryPrefix[0]
			total := primaryTotals[string(legacyPrimary)]
			if total.key == nil {
				total = primaryTotal{key: bytes.Clone(legacyPrimary), amount: math.ZeroInt(), denom: entry.Balance.Denom}
				primaryOrder = append(primaryOrder, string(legacyPrimary))
			}
			total.amount = total.amount.Add(entry.Balance.Amount)
			primaryTotals[string(legacyPrimary)] = total

			legacyIndex := types.GetRedelegationIndexKey(srcVal, completion, entry.Balance.Denom, dstVal, delAddr)
			legacyIndex[0] = legacyIndexPrefix[0]
			hasIndex, err := store.Has(legacyIndex)
			if err != nil {
				_ = iter.Close()
				return err
			}
			if !hasIndex {
				_ = iter.Close()
				return fmt.Errorf("legacy redelegation index %x is missing", legacyIndex)
			}
			expectedIndexes[string(legacyIndex)] = struct{}{}

			newKey := types.GetRedelegationKey(delAddr, entry.Balance.Denom, srcVal, dstVal, completion)
			b, err := store.Get(newKey)
			if err != nil {
				_ = iter.Close()
				return err
			}
			if b != nil {
				if _, created := migratedPrimary[string(newKey)]; !created {
					_ = iter.Close()
					return fmt.Errorf("redelegation primary key collision at %x", newKey)
				}
			}
			migrated := types.Redelegation{
				DelegatorAddress: entry.DelegatorAddress, SrcValidatorAddress: entry.SrcValidatorAddress,
				DstValidatorAddress: entry.DstValidatorAddress, Balance: entry.Balance,
			}
			if b != nil {
				if err := migrated.Unmarshal(b); err != nil {
					_ = iter.Close()
					return fmt.Errorf("decode migrated redelegation: %w", err)
				}
				if migrated.DelegatorAddress != entry.DelegatorAddress || migrated.SrcValidatorAddress != entry.SrcValidatorAddress ||
					migrated.DstValidatorAddress != entry.DstValidatorAddress || migrated.Balance.Denom != entry.Balance.Denom {
					_ = iter.Close()
					return fmt.Errorf("migrated redelegation key collision at %x", newKey)
				}
				migrated.Balance = migrated.Balance.Add(entry.Balance)
			}
			b, err = migrated.Marshal()
			if err != nil {
				_ = iter.Close()
				return err
			}
			if err := store.Set(newKey, b); err != nil {
				_ = iter.Close()
				return err
			}
			migratedPrimary[string(newKey)] = struct{}{}
			newIndex := types.GetRedelegationIndexKey(srcVal, completion, entry.Balance.Denom, dstVal, delAddr)
			hasNewIndex, err := store.Has(newIndex)
			if err != nil {
				_ = iter.Close()
				return err
			}
			if hasNewIndex {
				if _, created := migratedIndexes[string(newIndex)]; !created {
					_ = iter.Close()
					return fmt.Errorf("redelegation index key collision at %x", newIndex)
				}
			}
			if err := store.Set(newIndex, []byte{}); err != nil {
				_ = iter.Close()
				return err
			}
			migratedIndexes[string(newIndex)] = struct{}{}
		}
		if err := store.Set(newQueueKey, bytes.Clone(iter.Value())); err != nil {
			_ = iter.Close()
			return err
		}
	}
	if err := iter.Close(); err != nil {
		return err
	}

	for _, key := range primaryOrder {
		total := primaryTotals[key]
		b, err := store.Get(total.key)
		if err != nil {
			return err
		}
		if b == nil {
			return fmt.Errorf("legacy redelegation primary %x is missing", total.key)
		}
		var primary types.Redelegation
		if err := primary.Unmarshal(b); err != nil {
			return fmt.Errorf("decode legacy redelegation primary: %w", err)
		}
		if primary.Balance.Denom != total.denom || !primary.Balance.Amount.Equal(total.amount) {
			return fmt.Errorf("legacy redelegation primary %x disagrees with its queue", total.key)
		}
	}
	if err := rejectUnexpectedKeys(store, legacyPrimaryPrefix, primaryTotals); err != nil {
		return err
	}
	if err := rejectUnexpectedKeys(store, legacyIndexPrefix, expectedIndexes); err != nil {
		return err
	}

	for _, prefix := range [][]byte{legacyPrimaryPrefix, legacyQueuePrefix, legacyIndexPrefix} {
		if err := clearPrefix(store, prefix); err != nil {
			return fmt.Errorf("clear legacy redelegations at prefix 0x%02x: %w", prefix[0], err)
		}
	}
	return nil
}

func rejectUnexpectedKeys[T any](store storetypes.KVStore, prefix []byte, expected map[string]T) error {
	iter, err := store.Iterator(prefix, kvtypes.PrefixEndBytes(prefix))
	if err != nil {
		return err
	}
	defer iter.Close() //nolint:errcheck
	for ; iter.Valid(); iter.Next() {
		if _, ok := expected[string(iter.Key())]; !ok {
			return fmt.Errorf("legacy redelegation key %x is not represented in its completion queue", iter.Key())
		}
	}
	return nil
}

func reconcileBondedPool(ctx sdk.Context, sk types.StakingKeeper, bk types.BankKeeper) error {
	validators, err := sk.GetAllValidators(ctx)
	if err != nil {
		return err
	}
	bondedValidatorTokens := math.ZeroInt()
	for _, validator := range validators {
		if validator.IsBonded() {
			bondedValidatorTokens = bondedValidatorTokens.Add(validator.Tokens)
		}
	}

	bondedPoolTokens, err := sk.TotalValidatorPower(ctx)
	if err != nil {
		return err
	}
	difference := bondedValidatorTokens.Sub(bondedPoolTokens)
	if difference.IsZero() {
		return nil
	}

	bondDenom, err := sk.BondDenom(ctx)
	if err != nil {
		return err
	}
	from, to := stakingtypes.NotBondedPoolName, stakingtypes.BondedPoolName
	if difference.IsNegative() {
		from, to = to, from
	}
	return bk.SendCoinsFromModuleToModule(ctx, from, to, sdk.NewCoins(sdk.NewCoin(bondDenom, difference.Abs())))
}

func clearPrefix(store storetypes.KVStore, prefix []byte) error {
	iter, err := store.Iterator(prefix, kvtypes.PrefixEndBytes(prefix))
	if err != nil {
		return err
	}
	var keys [][]byte
	for ; iter.Valid(); iter.Next() {
		keys = append(keys, bytes.Clone(iter.Key()))
	}
	if err := iter.Close(); err != nil {
		return err
	}
	for _, key := range keys {
		if err := store.Delete(key); err != nil {
			return err
		}
	}
	return nil
}
