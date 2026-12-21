package v2_23_2

import (
	"context"

	"github.com/cosmos/cosmos-sdk/types/module"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
)

// CreateUpgradeHandler serves a chain that already runs v2.23 or v2.23.1.
// It changes no state. The upgrade exists so that every node switches binary
// at the same height, because the binary changes what contracts may do:
//
//   - contracts may query /phoenix.liquidstaking.v1.Query/Pool through
//     QueryRequest::Stargate and QueryRequest::Grpc;
//   - code built for CosmWasm 2.0, 2.1 and 2.2 may be stored.
//
// A chain coming from v2.22.1 takes the v2.23 upgrade into this binary and
// does not need this one.
func CreateUpgradeHandler(mm *module.Manager, cfg module.Configurator) upgradetypes.UpgradeHandler {
	return func(ctx context.Context, _ upgradetypes.Plan, vm module.VersionMap) (module.VersionMap, error) {
		return mm.RunMigrations(ctx, cfg, vm)
	}
}
