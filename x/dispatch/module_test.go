package dispatch_test

import (
	"testing"

	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	"github.com/cosmos/cosmos-sdk/types/module"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/dispatch"
	"github.com/terra-money/core/v2/x/dispatch/keeper"
	"github.com/terra-money/core/v2/x/dispatch/types"
)

func TestModule(t *testing.T) {
	enc := moduletestutil.MakeTestEncodingConfig(dispatch.AppModuleBasic{})
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContext(key, storetypes.NewTransientStoreKey("transient"))
	m := dispatch.NewAppModule(keeper.NewKeeper(enc.Codec, runtime.NewKVStoreService(key), nil, nil, "gov"))

	raw := m.DefaultGenesis(enc.Codec)
	require.NoError(t, m.ValidateGenesis(enc.Codec, nil, raw))
	m.InitGenesis(ctx, enc.Codec, raw)
	require.JSONEq(t, string(raw), string(m.ExportGenesis(ctx, enc.Codec)))

	msgs, queries := baseapp.NewMsgServiceRouter(), baseapp.NewGRPCQueryRouter()
	msgs.SetInterfaceRegistry(enc.InterfaceRegistry)
	queries.SetInterfaceRegistry(enc.InterfaceRegistry)
	m.RegisterServices(module.NewConfigurator(enc.Codec, msgs, queries))
	require.NotNil(t, msgs.Handler(&types.MsgSendCall{}))
	require.NotNil(t, queries.Route("/pledge.dispatch.v1.Query/Call"))
}
