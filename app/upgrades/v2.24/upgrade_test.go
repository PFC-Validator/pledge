package v2_24_test

import (
	"encoding/json"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	"cosmossdk.io/math"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	abci "github.com/cometbft/cometbft/abci/types"
	tmproto "github.com/cometbft/cometbft/proto/tendermint/types"
	tmtypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/store/v2/rootmulti"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil/mock"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	"github.com/stretchr/testify/require"

	terraapp "github.com/terra-money/core/v2/app"
	"github.com/terra-money/core/v2/app/keepers"
	"github.com/terra-money/core/v2/app/params"
	upgrade "github.com/terra-money/core/v2/app/upgrades/v2.24"
	"github.com/terra-money/core/v2/x/alliance/testutil"
	collateraltypes "github.com/terra-money/core/v2/x/collateral/types"
	liquidstakingtypes "github.com/terra-money/core/v2/x/liquidstaking/types"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

const chainID = "Pledgeway-1"

var start = time.Unix(1_800_000_000, 0).UTC()

// chain is one node whose database outlives its application.
type chain struct {
	*terraapp.TerraApp
	t   *testing.T
	db  dbm.DB
	key *secp256k1.PrivKey
	// halted is what the old binary writes to disk when it stops for the
	// plan. The new one adds the stores because of it.
	halted []byte
}

// open starts the application in a new home, because the last one's virtual
// machine keeps its directory locked for the life of the process.
func (c *chain) open() {
	home := c.t.TempDir()
	if c.halted != nil {
		require.NoError(c.t, os.Mkdir(filepath.Join(home, "data"), 0o755))
		require.NoError(c.t, os.WriteFile(filepath.Join(home, "data", upgradetypes.UpgradeInfoFilename), c.halted, 0o600))
	}
	c.TerraApp = terraapp.NewTerraApp(log.NewNopLogger(), c.db, nil, true, map[int64]bool{}, home, 0,
		terraapp.MakeEncodingConfig(), simtestutil.EmptyAppOptions{}, wasmtypes.DefaultNodeConfig(), baseapp.SetChainID(chainID))
}

func (c *chain) block(txs ...[]byte) *abci.ResponseFinalizeBlock {
	c.t.Helper()
	height := c.LastBlockHeight() + 1
	res, err := c.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: height, Time: start.Add(time.Duration(height) * time.Second), Txs: txs, NextValidatorsHash: []byte{1},
	})
	require.NoError(c.t, err)
	_, err = c.Commit()
	require.NoError(c.t, err)
	return res
}

func (c *chain) state() sdk.Context {
	return c.NewUncachedContext(false, tmproto.Header{Height: c.LastBlockHeight(), ChainID: chainID, Time: start})
}

func (c *chain) sender() sdk.AccAddress { return sdk.AccAddress(c.key.PubKey().Address()) }

func (c *chain) sign(msgs ...sdk.Msg) []byte {
	c.t.Helper()
	config := terraapp.MakeEncodingConfig().TxConfig
	acc := c.Keepers.AccountKeeper.GetAccount(c.state(), c.sender())
	tx, err := simtestutil.GenSignedMockTx(rand.New(rand.NewSource(1)), config, msgs,
		sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 1)), 1_000_000, chainID,
		[]uint64{acc.GetAccountNumber()}, []uint64{acc.GetSequence()}, c.key)
	require.NoError(c.t, err)
	raw, err := config.TxEncoder()(tx)
	require.NoError(c.t, err)
	return raw
}

// export returns the state of the modules that existed before the upgrade
// and that an empty block leaves alone.
func (c *chain) export() map[string]json.RawMessage {
	c.t.Helper()
	state, err := c.GetModuleManager().ExportGenesisForModules(c.state(), c.GetAppCodec(), []string{
		authtypes.ModuleName, banktypes.ModuleName, stakingtypes.ModuleName, govtypes.ModuleName,
		distrtypes.ModuleName, wasmtypes.ModuleName, liquidstakingtypes.ModuleName,
	})
	require.NoError(c.t, err)
	return state
}

// v223 returns a chain as the v2.23 binary leaves it when it stops for this
// upgrade: none of the six stores, versions or accounts exist, and the plan
// is due at the next height. squatted puts an ordinary account with a coin
// at the escrow address.
func v223(t *testing.T, squatted bool) (*chain, int64) {
	t.Helper()
	params.RegisterAddressesConfig()
	c := &chain{t: t, db: dbm.NewMemDB(), key: secp256k1.GenPrivKey()}
	c.open()

	pub, err := mock.NewPV().GetPubKey()
	require.NoError(t, err)
	genesis, err := simtestutil.GenesisStateWithValSet(c.GetAppCodec(), c.DefaultGenesis(),
		tmtypes.NewValidatorSet([]*tmtypes.Validator{tmtypes.NewValidator(pub, 1)}),
		[]authtypes.GenesisAccount{authtypes.NewBaseAccount(c.sender(), c.key.PubKey(), 0, 0)},
		banktypes.Balance{Address: c.sender().String(), Coins: sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 1_000_000))})
	require.NoError(t, err)
	raw, err := json.Marshal(genesis)
	require.NoError(t, err)
	_, err = c.InitChain(&abci.RequestInitChain{ChainId: chainID, Time: start, AppStateBytes: raw,
		ConsensusParams: simtestutil.DefaultConsensusParams})
	require.NoError(t, err)
	c.block()

	// Commit one more version in which the stores are gone.
	keys := c.Keepers.GetKVStoreKey()
	store := rootmulti.NewStore(c.db, log.NewNopLogger())
	for _, key := range keys {
		store.MountStoreWithDB(key, storetypes.StoreTypeIAVL, nil)
	}
	require.NoError(t, store.LoadLatestVersionAndUpgrade(&storetypes.StoreUpgrades{Deleted: keepers.PledgewayStoreKeys}))
	plan := upgradetypes.Plan{Name: "v2.24", Height: c.LastBlockHeight() + 2}
	cache := store.CacheMultiStore()
	ctx := sdk.NewContext(cache, tmproto.Header{
		ChainID: chainID, Height: c.LastBlockHeight() + 1, Time: start}, false, log.NewNopLogger())
	versions := ctx.KVStore(keys[upgradetypes.StoreKey])
	for _, name := range keepers.PledgewayStoreKeys {
		key := append([]byte{upgradetypes.VersionMapByte}, name...)
		require.True(t, versions.Has(key), name)
		versions.Delete(key)
	}
	accounts := c.Keepers.AccountKeeper
	escrow := accounts.GetModuleAddress(collateraltypes.ModuleName)
	if acc := accounts.GetAccount(ctx, escrow); acc != nil {
		accounts.RemoveAccount(ctx, acc)
	}
	if squatted {
		require.NoError(t, c.Keepers.BankKeeper.SendCoins(ctx, c.sender(), escrow, sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 7))))
		_, ordinary := accounts.GetAccount(ctx, escrow).(*authtypes.BaseAccount)
		require.True(t, ordinary)
	}
	require.NoError(t, c.Keepers.UpgradeKeeper.ScheduleUpgrade(ctx, plan))
	cache.Write()
	store.Commit()

	// The old binary never wrote the stores at all.
	old := dbm.NewMemDB()
	rows, err := c.db.Iterator(nil, nil)
	require.NoError(t, err)
	for ; rows.Valid(); rows.Next() {
		added := false
		for _, name := range keepers.PledgewayStoreKeys {
			added = added || strings.HasPrefix(string(rows.Key()), "s/k:"+name+"/")
		}
		if !added {
			require.NoError(t, old.Set(rows.Key(), rows.Value()))
		}
	}
	require.NoError(t, rows.Close())
	require.NoError(t, c.Close())
	c.db = old
	return c, plan.Height
}

func TestUpgradeFromV223(t *testing.T) {
	for name, squatted := range map[string]bool{"clean": false, "coins at the escrow address": true} {
		t.Run(name, func(t *testing.T) { checkUpgrade(t, squatted) })
	}
}

func checkUpgrade(t *testing.T, squatted bool) {
	c, height := v223(t, squatted)

	var err error
	c.halted, err = json.Marshal(upgradetypes.Plan{Name: "v2.24", Height: height})
	require.NoError(t, err)
	c.open()
	require.Equal(t, height-1, c.LastBlockHeight())
	escrow := c.Keepers.AccountKeeper.GetModuleAddress(collateraltypes.ModuleName)
	before := c.export()
	prior := c.Keepers.AccountKeeper.GetAccount(c.state(), escrow)

	c.block()
	ctx := c.state()
	done, err := c.Keepers.UpgradeKeeper.GetDoneHeight(ctx, "v2.24")
	require.NoError(t, err)
	require.Equal(t, height, done)
	versions, err := c.Keepers.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	require.Equal(t, c.GetModuleManager().GetVersionMap(), versions)

	defaults := c.DefaultGenesis()
	state, err := c.GetModuleManager().ExportGenesisForModules(ctx, c.GetAppCodec(), keepers.PledgewayStoreKeys)
	require.NoError(t, err)
	for _, name := range keepers.PledgewayStoreKeys {
		require.JSONEq(t, string(defaults[name]), string(state[name]), name)
	}

	account, ok := c.Keepers.AccountKeeper.GetAccount(ctx, escrow).(sdk.ModuleAccountI)
	require.True(t, ok)
	require.Equal(t, collateraltypes.ModuleName, account.GetName())
	require.Empty(t, account.GetPermissions())
	require.True(t, c.Keepers.BankKeeper.BlockedAddr(escrow))
	if squatted {
		require.Equal(t, prior.GetAccountNumber(), account.GetAccountNumber())
		require.Equal(t, math.NewInt(7), c.Keepers.BankKeeper.GetBalance(ctx, escrow, sdk.DefaultBondDenom).Amount)
	}

	// Nothing else moved, apart from the escrow account itself.
	after := c.export()
	delete(before, authtypes.ModuleName)
	delete(after, authtypes.ModuleName)
	for name := range before {
		require.JSONEq(t, string(before[name]), string(after[name]), name)
	}

	// Old and new messages both work, also after a restart.
	require.NoError(t, c.Close())
	c.open()
	send := &banktypes.MsgSend{FromAddress: c.sender().String(), ToAddress: sdk.AccAddress(make([]byte, 20)).String(),
		Amount: sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 1))}
	res := c.block(c.sign(send))
	require.Zero(t, res.TxResults[0].Code, res.TxResults[0].Log)
	res = c.block(c.sign(&policytypes.MsgCreateNamespace{Owner: c.sender().String(), Name: "harbor"}))
	require.Zero(t, res.TxResults[0].Code, res.TxResults[0].Log)
	owner, err := c.Keepers.PolicyKeeper.NamespaceOwner(c.state(), "harbor")
	require.NoError(t, err)
	require.Equal(t, c.sender(), owner)
	send.ToAddress = escrow.String()
	res = c.block(c.sign(send))
	require.NotZero(t, res.TxResults[0].Code)
}

// An account that somebody controls is never taken over.
func TestUpgradeKeepsASignedAccount(t *testing.T) {
	app := testutil.Setup(t)
	ctx := app.NewContext(false)
	ak := app.AccountKeeper
	addr := ak.GetModuleAddress(collateraltypes.ModuleName)
	if acc := ak.GetAccount(ctx, addr); acc != nil {
		ak.RemoveAccount(ctx, acc)
	}
	used := authtypes.NewBaseAccount(addr, secp256k1.GenPrivKey().PubKey(), 500, 3)
	ak.SetAccount(ctx, used)
	handler := upgrade.CreateUpgradeHandler(app.GetModuleManager(), app.GetConfigurator(), app.Keepers)
	_, err := handler(ctx, upgradetypes.Plan{Name: "v2.24"}, app.GetModuleManager().GetVersionMap())
	require.ErrorContains(t, err, "is in use")
	require.Equal(t, used, ak.GetAccount(ctx, addr))
}
