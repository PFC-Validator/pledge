package topics_test

import (
	"testing"

	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	"github.com/cosmos/cosmos-sdk/types/module"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/topics"
	"github.com/terra-money/core/v2/x/topics/keeper"
	"github.com/terra-money/core/v2/x/topics/types"
)

func TestModule(t *testing.T) {
	enc := moduletestutil.MakeTestEncodingConfig(topics.AppModuleBasic{})
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContext(key, storetypes.NewTransientStoreKey("transient"))
	m := topics.NewAppModule(keeper.NewKeeper(enc.Codec, runtime.NewKVStoreService(key), nil, "gov"))

	raw := m.DefaultGenesis(enc.Codec)
	require.NoError(t, m.ValidateGenesis(enc.Codec, nil, raw))
	m.InitGenesis(ctx, enc.Codec, raw)
	require.JSONEq(t, string(raw), string(m.ExportGenesis(ctx, enc.Codec)))
	require.NoError(t, m.EndBlock(ctx))

	msgs, queries := baseapp.NewMsgServiceRouter(), baseapp.NewGRPCQueryRouter()
	msgs.SetInterfaceRegistry(enc.InterfaceRegistry)
	queries.SetInterfaceRegistry(enc.InterfaceRegistry)
	m.RegisterServices(module.NewConfigurator(enc.Codec, msgs, queries))
	require.NotNil(t, msgs.Handler(&types.MsgExecute{}))
	require.NotNil(t, queries.Route("/pledge.topics.v1.Query/Entries"))
}
