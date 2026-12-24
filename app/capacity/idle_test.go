package capacity_test

import (
	"os"
	"slices"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	abci "github.com/cometbft/cometbft/abci/types"
	tmproto "github.com/cometbft/cometbft/proto/tendermint/types"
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

// TestIdleBlocks times blocks without transactions and blocks with one bank
// send, in turns, over a database on disk. Every module adds a store to
// commit and perhaps a block hook, and this shows what they cost together. It
// also prints the gas of the send. Compare two builds on the same machine.
func TestIdleBlocks(t *testing.T) {
	if os.Getenv("PLEDGE_CAPACITY") != "1" {
		t.Skip("set PLEDGE_CAPACITY=1 to time idle blocks")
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

	const warmup, blocks = 40, 1000
	names := [2]string{"empty", "bank send"}
	var finalize, whole [2][]time.Duration
	var gas int64
	for h := int64(1); h <= blocks; h++ {
		kind := int(h % 2)
		var txs [][]byte
		if kind == 1 && h > 1 {
			ctx := a.NewUncachedContext(false, tmproto.Header{ChainID: chainID, Height: a.LastBlockHeight()})
			acc := a.Keepers.AccountKeeper.GetAccount(ctx, addr)
			txs = [][]byte{signed(t, enc.TxConfig, key, acc.GetAccountNumber(), acc.GetSequence(), &banktypes.MsgSend{
				FromAddress: addr.String(), ToAddress: sdk.AccAddress(make([]byte, 20)).String(),
				Amount: sdk.NewCoins(sdk.NewInt64Coin(config.BondDenom, 1)),
			})}
		}
		began := time.Now()
		res, err := a.FinalizeBlock(&abci.RequestFinalizeBlock{Height: h, Time: start.Add(time.Duration(h) * time.Second), Txs: txs})
		require.NoError(t, err)
		done := time.Since(began)
		_, err = a.Commit()
		require.NoError(t, err)
		if h <= warmup {
			continue
		}
		finalize[kind], whole[kind] = append(finalize[kind], done), append(whole[kind], time.Since(began))
		for _, r := range res.TxResults {
			require.Zero(t, r.Code, r.Log)
			gas = r.GasUsed
		}
	}
	for kind, name := range names {
		slices.Sort(finalize[kind])
		slices.Sort(whole[kind])
		n := len(whole[kind])
		t.Logf("%s: finalize p50=%s p90=%s, with commit p50=%s p90=%s", name,
			finalize[kind][n/2], finalize[kind][n*9/10], whole[kind][n/2], whole[kind][n*9/10])
	}
	t.Logf("gas of a bank send: %d", gas)
}
