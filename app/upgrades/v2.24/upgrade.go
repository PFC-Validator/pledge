// Package v2_24 installs the Pledgeway modules. A chain must have run v2.23
// with its own binary first: that plan does not add these stores.
package v2_24

import (
	"context"
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"

	"github.com/terra-money/core/v2/app/keepers"
)

// CreateUpgradeHandler starts the new modules from their default genesis and
// changes no existing state. The oracles stay off: they have no feeds or
// sources, and the consensus parameters ask for no vote extensions. Governance
// turns them on later.
func CreateUpgradeHandler(
	mm *module.Manager,
	cfg module.Configurator,
	k keepers.TerraAppKeepers,
) upgradetypes.UpgradeHandler {
	return func(ctx context.Context, _ upgradetypes.Plan, vm module.VersionMap) (module.VersionMap, error) {
		cacheCtx, write := sdk.UnwrapSDKContext(ctx).CacheContext()
		for _, name := range keepers.PledgewayAccounts {
			if err := claimModuleAccount(cacheCtx, k, name); err != nil {
				return nil, err
			}
		}
		after, err := mm.RunMigrations(cacheCtx, cfg, vm)
		if err != nil {
			return nil, err
		}
		write()
		return after, nil
	}
}

// claimModuleAccount makes the address of a new module a module account. The
// address is public and was open until this upgrade, so anyone may have
// created an ordinary account there by sending it a coin, and x/auth panics
// when a module account's address holds one. The account number is kept. Coins
// already there stay and belong to nobody.
func claimModuleAccount(ctx sdk.Context, k keepers.TerraAppKeepers, name string) error {
	addr, permissions := k.AccountKeeper.GetModuleAddressAndPermissions(name)
	acc := k.AccountKeeper.GetAccount(ctx, addr)
	if acc == nil {
		k.AccountKeeper.GetModuleAccount(ctx, name)
		return nil
	}
	if _, ok := acc.(sdk.ModuleAccountI); ok {
		return nil
	}
	// No key hashes to this address, so nobody has signed with the account.
	if acc.GetPubKey() != nil || acc.GetSequence() != 0 {
		return fmt.Errorf("the address %s of x/%s is in use", addr, name)
	}
	base := authtypes.NewBaseAccount(addr, nil, acc.GetAccountNumber(), 0)
	k.AccountKeeper.SetModuleAccount(ctx, authtypes.NewModuleAccount(base, name, permissions...))
	return nil
}
