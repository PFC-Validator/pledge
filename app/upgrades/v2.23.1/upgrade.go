package v2_23_1

import (
	"context"

	"github.com/cosmos/cosmos-sdk/types/module"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"

	"github.com/terra-money/core/v2/app/keepers"
	alliancev6 "github.com/terra-money/core/v2/x/alliance/migrations/v6"
)

// CreateUpgradeHandler serves a chain that already ran the v2.23 upgrade
// with the deposit-only liquid staking prototype. No store is added: the
// module store exists. Running the migrations takes liquid staking from
// consensus version 1 to 2, which imports the prototype's pool and roster.
//
// The prototype carried Alliance v0.5.1. Its migration to consensus version 6
// kept pending redelegations under key prefixes that this build no longer
// reads, and the module migration that clears them does not run again on a
// chain already at version 6. The handler clears them itself, which ends
// their slash exposure and redelegation locks as the module migration does.
//
// A chain coming from v2.22.1 does not need this upgrade. Its v2.23 upgrade
// installs the module at version 2 from the default genesis.
func CreateUpgradeHandler(mm *module.Manager, cfg module.Configurator, k keepers.TerraAppKeepers) upgradetypes.UpgradeHandler {
	return func(ctx context.Context, _ upgradetypes.Plan, vm module.VersionMap) (module.VersionMap, error) {
		if err := alliancev6.ClearLegacyRedelegations(ctx, k.AllianceKeeper.StoreService()); err != nil {
			return nil, err
		}
		return mm.RunMigrations(ctx, cfg, vm)
	}
}
