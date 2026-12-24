package pledgeway_test

import (
	"testing"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cosmos/cosmos-sdk/baseapp"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	"github.com/stretchr/testify/require"

	"encoding/json"

	"cosmossdk.io/log/v2"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	dbm "github.com/cosmos/cosmos-db"

	terra_app "github.com/terra-money/core/v2/app"
)

// A node started with no options checks every invariant in InitChain. Both a
// new chain and an exported one in mid-flight have to pass.
func TestWiring_ADefaultNodeStarts(t *testing.T) {
	for name, prepare := range map[string]func(c *Chain){
		"new":       func(c *Chain) {},
		"in flight": func(c *Chain) { r := NewR1(c); r.SubmitFunding("n1"); r.Enqueue("pay", "fill") },
		"paid":      func(c *Chain) { NewR1(c).Fund() },
	} {
		t.Run(name, func(t *testing.T) {
			c := New(t)
			prepare(c)
			state, err := json.Marshal(c.Export())
			require.NoError(t, err)
			app := terra_app.NewTerraApp(log.NewNopLogger(), dbm.NewMemDB(), nil, true, map[int64]bool{}, t.TempDir(), 0,
				c.EncodingConfig, simtestutil.EmptyAppOptions{}, wasmtypes.DefaultNodeConfig(), baseapp.SetChainID(ChainID))
			t.Cleanup(func() { _ = app.Close() })
			require.NotPanics(t, func() {
				_, err = app.InitChain(&abci.RequestInitChain{
					ChainId: ChainID, InitialHeight: c.Height() + 1, Time: c.Ctx.BlockTime(),
					ConsensusParams: simtestutil.DefaultConsensusParams, AppStateBytes: state,
				})
			})
			require.NoError(t, err)
		})
	}
}

// The application's own export command, from a chain that stopped between the
// queued instruction and its execution. The new chain pays once.
func TestWiring_ExportCommandKeepsQueuedWork(t *testing.T) {
	for name, forZeroHeight := range map[string]bool{"as it is": false, "for zero height": true} {
		t.Run(name, func(t *testing.T) {
			r := NewR1(NewLive(t))
			r.SubmitFunding("n1")
			r.Enqueue("pay", "fill")
			exported, err := r.App.ExportAppStateAndValidators(forZeroHeight, nil, nil)
			require.NoError(t, err)
			require.NotEmpty(t, exported.Validators)

			next := r.With(r.On(t))
			next.live = false
			next.boot(dbm.NewMemDB())
			next.initChain(exported.AppState, max(exported.Height, 1), r.Ctx.BlockTime())
			next.RequireUnpaid()
			require.Equal(t, r.Command("pay"), next.Command("pay"))
			require.Equal(t, succeeded, next.Execute("pay").State)
			next.Execute("pay")
			next.RequirePaidOnce()
		})
	}
}
