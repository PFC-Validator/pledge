// Package v3_0 registers the Pledge hybrid consensus transition.
package v3_0

import (
	"context"
	"encoding/json"
	"fmt"
	"math"

	cmttypes "github.com/cometbft/cometbft/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
)

const Name = "v3.0"

func CreateUpgradeHandler(mm *module.Manager, cfg module.Configurator) upgradetypes.UpgradeHandler {
	return func(ctx context.Context, plan upgradetypes.Plan, vm module.VersionMap) (module.VersionMap, error) {
		var info struct {
			CheckpointSHA256 string `json:"hybrid_checkpoint_sha256"`
		}
		if err := json.Unmarshal([]byte(plan.Info), &info); err != nil {
			return nil, fmt.Errorf("decode v3.0 plan info: %w", err)
		}
		// The legacy engine can already have committed the upgrade block at H.
		// Require the pair from H+1, using the committee approved by governance.
		chain := sdk.UnwrapSDKContext(ctx).ChainID()
		if plan.Height <= 0 || plan.Height == math.MaxInt64 || !cmttypes.HybridCheckpointMatches(chain, plan.Height+1, info.CheckpointSHA256) {
			return nil, fmt.Errorf("v3.0 checkpoint must match governance's digest and activate one block after upgrade height %d", plan.Height)
		}
		return mm.RunMigrations(ctx, cfg, vm)
	}
}
