package app_test

import (
	"encoding/json"
	"testing"

	"cosmossdk.io/log/v2"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/codec"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	ibckeeper "github.com/cosmos/ibc-go/v11/modules/core/keeper"
	ibctesting "github.com/cosmos/ibc-go/v11/testing"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/app"
)

// ibcApp gives the ibc-go test harness this application.
type ibcApp struct {
	*app.TerraApp
	db dbm.DB
}

func (a *ibcApp) GetBaseApp() *baseapp.BaseApp    { return a.BaseApp }
func (a *ibcApp) GetIBCKeeper() *ibckeeper.Keeper { return a.Keepers.IBCKeeper }
func (a *ibcApp) GetTxConfig() client.TxConfig    { return app.MakeEncodingConfig().TxConfig }
func (a *ibcApp) AppCodec() codec.Codec           { return a.GetAppCodec() }

func openIBCApp(db dbm.DB, home, chainID string) *app.TerraApp {
	return app.NewTerraApp(log.NewNopLogger(), db, nil, true, nil, home, 0,
		app.MakeEncodingConfig(), simtestutil.EmptyAppOptions{}, wasmtypes.DefaultNodeConfig(), baseapp.SetChainID(chainID))
}

func ibcChain(t *testing.T, coord *ibctesting.Coordinator, chainID string) *ibctesting.TestChain {
	t.Helper()
	return ibctesting.NewCustomAppTestChain(t, coord, chainID, func() (ibctesting.TestingApp, map[string]json.RawMessage) {
		a := &ibcApp{db: dbm.NewMemDB()}
		a.TerraApp = openIBCApp(a.db, setupSimulationHome(t, t.TempDir()), chainID)
		t.Cleanup(func() { require.NoError(t, a.Close()) })
		return a, a.DefaultGenesis()
	})
}
