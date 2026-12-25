package operationalrisk_test

import (
	"testing"

	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/operationalrisk"
	"github.com/terra-money/core/v2/x/operationalrisk/keeper"
	"github.com/terra-money/core/v2/x/operationalrisk/types"
)

func TestModuleGenesis(t *testing.T) {
	registry := codectypes.NewInterfaceRegistry()
	cdc := codec.NewProtoCodec(registry)
	key := storetypes.NewKVStoreKey(types.StoreKey)
	m := operationalrisk.NewAppModule(keeper.NewKeeper(cdc, runtime.NewKVStoreService(key), nil, "gov"))
	m.RegisterInterfaces(registry)
	m.RegisterLegacyAminoCodec(codec.NewLegacyAmino())
	_, err := registry.Resolve("/pledge.operationalrisk.v1.MsgRegisterScope")
	require.NoError(t, err)

	raw := m.DefaultGenesis(cdc)
	require.NoError(t, m.ValidateGenesis(cdc, nil, raw))
	require.Error(t, m.ValidateGenesis(cdc, nil, []byte(`{}`)))
	ctx := testutil.DefaultContext(key, storetypes.NewTransientStoreKey("t"))
	m.InitGenesis(ctx, cdc, raw)
	require.JSONEq(t, string(raw), string(m.ExportGenesis(ctx, cdc)))
}
