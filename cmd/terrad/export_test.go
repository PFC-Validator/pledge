package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	abci "github.com/cometbft/cometbft/abci/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/client/flags"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	terraapp "github.com/terra-money/core/v2/app"
	"github.com/terra-money/core/v2/x/randomness/beacon"
)

// A validator exports its state with the settings it runs with. Commands that
// build the application like a node find the chain ID in the genesis file.
func TestExportWithAValidatorsSettings(t *testing.T) {
	const chainID = "Pledgeway-1"
	keys := t.TempDir()
	share, err := json.Marshal(beacon.KeyFile{ChainID: chainID, Epoch: 1, KeyID: "01", Index: 1, Secret: strings.Repeat("01", beacon.SecretSize)})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(keys, "epoch-1.json"), share, 0o600))
	options := func(chain string) *viper.Viper {
		home := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(home, "config"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(home, "config", "genesis.json"), []byte(`{"chain_id":"`+chain+`"}`), 0o600))
		v := viper.New()
		v.Set(flags.FlagHome, home)
		v.Set("pruning", "nothing")
		v.Set("randomness.keys", keys)
		return v
	}

	_, encoding := rootCommand()
	creator := appCreator{encoding}
	db := dbm.NewMemDB()
	node := creator.newApp(log.NewNopLogger(), db, options(chainID)).(*terraapp.TerraApp)
	cfg := simtestutil.DefaultStartUpConfig()
	validators, err := cfg.ValidatorSet()
	require.NoError(t, err)
	account := cfg.GenesisAccounts[0]
	genesis, err := simtestutil.GenesisStateWithValSet(node.GetAppCodec(), node.DefaultGenesis(), validators,
		[]authtypes.GenesisAccount{account.GenesisAccount}, banktypes.Balance{Address: account.GetAddress().String(), Coins: account.Coins})
	require.NoError(t, err)
	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	now := time.Unix(1_800_000_000, 0).UTC()
	_, err = node.InitChain(&abci.RequestInitChain{ChainId: chainID, Time: now, InitialHeight: 1, ConsensusParams: simtestutil.DefaultConsensusParams, AppStateBytes: state})
	require.NoError(t, err)
	for height := int64(1); height <= 2; height++ {
		_, err = node.FinalizeBlock(&abci.RequestFinalizeBlock{Height: height, Time: now.Add(time.Duration(height) * time.Second)})
		require.NoError(t, err)
		_, err = node.Commit()
		require.NoError(t, err)
	}
	// Shares for another chain still stop a node.
	require.Panics(t, func() { creator.newApp(log.NewNopLogger(), dbm.NewMemDB(), options("Pledgeway-2")) })

	for _, height := range []int64{1, -1} {
		v := options(chainID)
		v.Set("observations.sidecar", "nowhere")
		exported, err := creator.appExport(log.NewNopLogger(), db, height, false, nil, v, nil)
		require.NoError(t, err)
		if height == -1 {
			height = 2
		}
		require.Equal(t, height+1, exported.Height)
		require.Contains(t, string(exported.AppState), `"randomness"`)
	}
	require.NoError(t, node.Close())
}
