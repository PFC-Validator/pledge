package v2_23_2

import (
	"context"
	"fmt"
	"sort"

	"github.com/cosmos/cosmos-sdk/types/module"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
)

// CreateUpgradeHandler serves a chain that already runs v2.23, whose modules
// are at this binary's versions. It runs no migration, so it refuses any other
// version map rather than advance a module without its migration. It changes
// no state. The upgrade exists so that every node switches binary at the same
// height, because the binary changes what contracts may do:
//
//   - contracts may query /phoenix.liquidstaking.v1.Query/Pool through
//     QueryRequest::Stargate and QueryRequest::Grpc;
//   - code built for CosmWasm 2.0, 2.1 and 2.2 may be stored.
//
// A chain coming from v2.22.1 takes the v2.23 upgrade into this binary and
// does not need this one.
func CreateUpgradeHandler(mm *module.Manager) upgradetypes.UpgradeHandler {
	return func(_ context.Context, _ upgradetypes.Plan, vm module.VersionMap) (module.VersionMap, error) {
		current := mm.GetVersionMap()
		names := make([]string, 0, len(current))
		for name := range current {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if vm[name] != current[name] {
				return nil, fmt.Errorf("v2.23.2 requires %s at version %d, found %d; apply prerequisite upgrades first", name, current[name], vm[name])
			}
		}
		return vm, nil
	}
}
