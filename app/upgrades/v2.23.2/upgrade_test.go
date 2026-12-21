package v2_23_2_test

import (
	"testing"

	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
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

	handler := v2_23_2.CreateUpgradeHandler(app.GetModuleManager())
	after, err := handler(ctx, upgradetypes.Plan{Name: "v2.23.2"}, versions)
	require.NoError(t, err)
	require.Equal(t, versions, after)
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
