package capacity_test

import (
	"bytes"
	"os"
	"slices"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	abci "github.com/cometbft/cometbft/abci/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	simutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/app"
	"github.com/terra-money/core/v2/app/config"
	"github.com/terra-money/core/v2/app/params"
)

// TestProposals times what a proposer and a mempool do on a chain without
// markets: an empty block, a full one, and the check of a bank send. Compare
// two builds on the same machine.
func TestProposals(t *testing.T) {
	if os.Getenv("PLEDGE_CAPACITY") != "1" {
		t.Skip("set PLEDGE_CAPACITY=1 to time proposals")
	}
	params.RegisterAddressesConfig()
	key := secp256k1.GenPrivKeyFromSecret([]byte("capacity fixture only"))
	addr := sdk.AccAddress(key.PubKey().Address())
	enc := app.MakeEncodingConfig()
	home := t.TempDir()
	db, err := dbm.NewGoLevelDB("application", home, nil)
	require.NoError(t, err)
	a := app.NewTerraApp(log.NewNopLogger(), db, nil, true, nil, home, 0, enc, simutil.EmptyAppOptions{}, wasmtypes.DefaultNodeConfig(), baseapp.SetChainID(chainID))
	defer func() { require.NoError(t, a.Close()) }()
	_, err = a.InitChain(&abci.RequestInitChain{ChainId: chainID, Time: start, ConsensusParams: simutil.DefaultConsensusParams, AppStateBytes: initialState(t, enc, addr, key)})
	require.NoError(t, err)
	_, err = a.FinalizeBlock(&abci.RequestFinalizeBlock{Height: 1, Time: start})
	require.NoError(t, err)
	_, err = a.Commit()
	require.NoError(t, err)

	const rounds = 1000
	fits := int(simutil.DefaultConsensusParams.Block.MaxGas / 1_000_000)
	acc := a.Keepers.AccountKeeper.GetAccount(a.NewContext(true), addr)
	var txs [][]byte
	var checks []time.Duration
	for i := range uint64(2 * fits) {
		tx := signed(t, enc.TxConfig, key, acc.GetAccountNumber(), acc.GetSequence()+i, &banktypes.MsgSend{
			FromAddress: addr.String(), ToAddress: sdk.AccAddress(make([]byte, 20)).String(),
			Amount: sdk.NewCoins(sdk.NewInt64Coin(config.BondDenom, 1)),
		})
		began := time.Now()
		res, err := a.CheckTx(&abci.RequestCheckTx{Tx: tx, Type: abci.CheckTxType_New})
		checks = append(checks, time.Since(began))
		require.NoError(t, err)
		require.Zero(t, res.Code, res.Log)
		txs = append(txs, tx)
	}
	report := func(name string, times []time.Duration) {
		slices.Sort(times)
		t.Logf("%s: p50=%s p90=%s", name, times[len(times)/2], times[len(times)*9/10])
	}
	report("check of a bank send", checks)
	for _, tc := range []struct {
		name      string
		txs, want [][]byte
	}{{"empty proposal", nil, nil}, {"full proposal", txs, txs[:fits]}} {
		var times []time.Duration
		for range rounds {
			began := time.Now()
			res, err := a.PrepareProposal(&abci.RequestPrepareProposal{Height: 2, Time: start.Add(time.Second), MaxTxBytes: 1 << 20, Txs: tc.txs})
			times = append(times, time.Since(began))
			require.NoError(t, err)
			require.True(t, slices.EqualFunc(tc.want, res.Txs, bytes.Equal))
		}
		report(tc.name, times)
	}
}
