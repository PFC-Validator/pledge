package v2_23_1

import (
	"context"

	"github.com/cosmos/cosmos-sdk/types/module"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
)

// CreateUpgradeHandler serves a chain that already ran the v2.23 upgrade
// with the deposit-only liquid staking prototype. No store is added: the
// module store exists. Running the migrations takes liquid staking from
// consensus version 1 to 2, which imports the prototype's pool and roster.
//
// A chain coming from v2.22.1 does not need this upgrade. Its v2.23 upgrade
// installs the module at version 2 from the default genesis.
func CreateUpgradeHandler(mm *module.Manager, cfg module.Configurator) upgradetypes.UpgradeHandler {
	return func(ctx context.Context, _ upgradetypes.Plan, vm module.VersionMap) (module.VersionMap, error) {
		return mm.RunMigrations(ctx, cfg, vm)
	}
}
