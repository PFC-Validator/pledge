package v2_23_1_test

import (
	"testing"

	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	"github.com/stretchr/testify/require"

	v2_23_1 "github.com/terra-money/core/v2/app/upgrades/v2.23.1"
	"github.com/terra-money/core/v2/x/alliance/testutil"
	alliancetypes "github.com/terra-money/core/v2/x/alliance/types"
)

// A chain that ran the prototype has Alliance at consensus version 6 already,
// with its pending redelegations under the retired key prefixes.
func TestUpgradeClearsRedelegationsUnderRetiredKeys(t *testing.T) {
	app := testutil.Setup(t)
	ctx := app.NewContext(false)
	store := app.AllianceKeeper.StoreService().OpenKVStore(ctx)

	retired := [][]byte{{0x22, 0x01}, {0x23, 0x02}, {0x31, 0x03}}
	kept := [][]byte{
		append(append([]byte{}, alliancetypes.DelegationKey...), 0x04),
		append(append([]byte{}, alliancetypes.UndelegationQueueKey...), 0x05),
		append(append([]byte{}, alliancetypes.RedelegationKey...), 0x06),
		append(append([]byte{}, alliancetypes.RedelegationQueueKey...), 0x07),
		append(append([]byte{}, alliancetypes.UndelegationByValidatorIndexKey...), 0x08),
		append(append([]byte{}, alliancetypes.RedelegationByValidatorIndexKey...), 0x09),
	}
	for _, key := range append(append([][]byte{}, retired...), kept...) {
		require.NoError(t, store.Set(key, []byte{0x01}))
	}

	versions := app.GetModuleManager().GetVersionMap()
	require.Equal(t, uint64(6), versions[alliancetypes.ModuleName])
	handler := v2_23_1.CreateUpgradeHandler(app.GetModuleManager(), app.GetConfigurator(), app.Keepers)
	after, err := handler(ctx, upgradetypes.Plan{}, versions)
	require.NoError(t, err)
	require.Equal(t, versions, after)

	for _, key := range retired {
		found, err := store.Has(key)
		require.NoError(t, err)
		require.False(t, found, "retired key %x", key)
	}
	for _, key := range kept {
		found, err := store.Has(key)
		require.NoError(t, err)
		require.True(t, found, "current key %x", key)
	}
}
