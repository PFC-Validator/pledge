package v2_23_2_test

import (
	"maps"
	"testing"

	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	ibctm "github.com/cosmos/ibc-go/v11/modules/light-clients/07-tendermint"
	"github.com/stretchr/testify/require"

	v2_23_2 "github.com/terra-money/core/v2/app/upgrades/v2.23.2"
	"github.com/terra-money/core/v2/x/alliance/testutil"
	alliancetypes "github.com/terra-money/core/v2/x/alliance/types"
)

// On a chain whose modules are already at this build's versions, the upgrade
// runs no migration and leaves every version where it was.
func TestUpgradeChangesNoModuleVersion(t *testing.T) {
	app := testutil.Setup(t)
	ctx := app.NewContext(false)
	versions := app.GetModuleManager().GetVersionMap()
	versions["retired"] = 1 // The SDK retains old entries across upgrades.
	want := maps.Clone(versions)

	handler := v2_23_2.CreateUpgradeHandler(app.GetModuleManager())
	after, err := handler(ctx, upgradetypes.Plan{Name: "v2.23.2"}, versions)
	require.NoError(t, err)
	require.Equal(t, want, after)
}

// A chain with a module behind this build's version is refused: the handler
// would otherwise record the new version without running its migration.
func TestUpgradeRejectsOlderModuleVersions(t *testing.T) {
	app := testutil.Setup(t)
	ctx := app.NewContext(false)
	versions := app.GetModuleManager().GetVersionMap()
	versions[alliancetypes.ModuleName] = 6

	handler := v2_23_2.CreateUpgradeHandler(app.GetModuleManager())
	after, err := handler(ctx, upgradetypes.Plan{Name: "v2.23.2"}, versions)
	require.ErrorContains(t, err, "apply prerequisite upgrades first")
	require.Nil(t, after)
	require.Equal(t, uint64(6), versions[alliancetypes.ModuleName])
}

func TestUpgradeRequiresZeroVersionModule(t *testing.T) {
	app := testutil.Setup(t)
	versions := app.GetModuleManager().GetVersionMap()
	require.Contains(t, versions, ibctm.ModuleName)
	require.Zero(t, versions[ibctm.ModuleName])
	delete(versions, ibctm.ModuleName)

	handler := v2_23_2.CreateUpgradeHandler(app.GetModuleManager())
	after, err := handler(app.NewContext(false), upgradetypes.Plan{Name: "v2.23.2"}, versions)
	require.ErrorContains(t, err, ibctm.ModuleName)
	require.Nil(t, after)
}
