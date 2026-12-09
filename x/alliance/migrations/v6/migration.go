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

// Migrate reconciles the staking pools and clears pending v5 redelegations.
// Clearing those records ends their slash exposure and transitive redelegation locks.
func Migrate(storeService storetypes.KVStoreService, sk types.StakingKeeper, bk types.BankKeeper) func(ctx sdk.Context) error {
	return func(ctx sdk.Context) error {
		cacheCtx, write := ctx.CacheContext()
		if err := ClearLegacyRedelegations(cacheCtx, storeService); err != nil {
			return err
		}
		if err := reconcileBondedPool(cacheCtx, sk, bk); err != nil {
			return fmt.Errorf("reconcile staking pools: %w", err)
		}
		write()
		return nil
	}
}

// ClearLegacyRedelegations deletes the redelegation records, queue and index
// kept under the key prefixes that Alliance v0.5.2 retired. A chain whose
// 5 to 6 migration ran under v0.5.1 never had them cleared, so its upgrade
// calls this directly.
func ClearLegacyRedelegations(ctx context.Context, storeService storetypes.KVStoreService) error {
	store := storeService.OpenKVStore(ctx)
	for _, prefix := range []byte{0x22, 0x23, 0x31} {
		if err := clearPrefix(store, []byte{prefix}); err != nil {
			return fmt.Errorf("clear legacy redelegations at prefix 0x%02x: %w", prefix, err)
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
