package v2_24_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	"cosmossdk.io/math"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	abci "github.com/cometbft/cometbft/abci/types"
	cmted25519 "github.com/cometbft/cometbft/crypto/ed25519"
	tmproto "github.com/cometbft/cometbft/proto/tendermint/types"
	tmtypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/store/v2/rootmulti"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	consensustypes "github.com/cosmos/cosmos-sdk/x/consensus/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	slashingtypes "github.com/cosmos/cosmos-sdk/x/slashing/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	"github.com/stretchr/testify/require"

	terraapp "github.com/terra-money/core/v2/app"
	"github.com/terra-money/core/v2/app/keepers"
	"github.com/terra-money/core/v2/app/params"
	upgrade "github.com/terra-money/core/v2/app/upgrades/v2.24"
	"github.com/terra-money/core/v2/x/alliance/testutil"
	collateraltypes "github.com/terra-money/core/v2/x/collateral/types"
	jobstypes "github.com/terra-money/core/v2/x/jobs/types"
	liquidstakingtypes "github.com/terra-money/core/v2/x/liquidstaking/types"
	listoracletypes "github.com/terra-money/core/v2/x/listoracle/types"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
	priceoracletypes "github.com/terra-money/core/v2/x/priceoracle/types"
	scoringtypes "github.com/terra-money/core/v2/x/scoring/types"
	vaultstypes "github.com/terra-money/core/v2/x/vaults/types"
	"github.com/terra-money/core/v2/x/voteext/observe"
	voteexttypes "github.com/terra-money/core/v2/x/voteext/types"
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
	// sidecar is where the node reads its observations, if anywhere.
	sidecar string
	// validator decides every block alone.
	validator cmted25519.PrivKey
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
		terraapp.MakeEncodingConfig(), simtestutil.AppOptionsMap{"observations.sidecar": c.sidecar}, wasmtypes.DefaultNodeConfig(), baseapp.SetChainID(chainID))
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
// upgrade: none of the new stores, versions or accounts exist, and the plan
// is due at the next height. squatted puts an ordinary account with a coin
// at the address of every new module account.
func v223(t *testing.T, squatted bool) (*chain, int64) {
	t.Helper()
	params.RegisterAddressesConfig()
	c := &chain{t: t, db: dbm.NewMemDB(), key: secp256k1.GenPrivKey(), validator: cmted25519.GenPrivKey()}
	c.open()

	genesis, err := simtestutil.GenesisStateWithValSet(c.GetAppCodec(), c.DefaultGenesis(),
		tmtypes.NewValidatorSet([]*tmtypes.Validator{tmtypes.NewValidator(c.validator.PubKey(), 1)}),
		[]authtypes.GenesisAccount{authtypes.NewBaseAccount(c.sender(), c.key.PubKey(), 0, 0)},
		banktypes.Balance{Address: c.sender().String(), Coins: sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 1_000_000))})
	require.NoError(t, err)
	var gov govv1.GenesisState
	c.GetAppCodec().MustUnmarshalJSON(genesis[govtypes.ModuleName], &gov)
	voting, expedited := 10*time.Second, 5*time.Second
	gov.Params.VotingPeriod, gov.Params.ExpeditedVotingPeriod = &voting, &expedited
	gov.Params.MinDeposit = sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 1_000))
	genesis[govtypes.ModuleName] = c.GetAppCodec().MustMarshalJSON(&gov)
	signer := sdk.ConsAddress(c.validator.PubKey().Address())
	slashing := slashingtypes.DefaultGenesisState()
	slashing.SigningInfos = []slashingtypes.SigningInfo{{Address: signer.String(),
		ValidatorSigningInfo: slashingtypes.NewValidatorSigningInfo(signer, 0, 0, time.Unix(0, 0), false, 0)}}
	genesis[slashingtypes.ModuleName] = c.GetAppCodec().MustMarshalJSON(slashing)
	raw, err := json.Marshal(genesis)
	require.NoError(t, err)
	// The helper's parameters name an authority with another address prefix.
	consensus := *simtestutil.DefaultConsensusParams
	consensus.Authority = nil
	_, err = c.InitChain(&abci.RequestInitChain{ChainId: chainID, Time: start, AppStateBytes: raw, ConsensusParams: &consensus})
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
	for _, name := range keepers.PledgewayModules {
		key := append([]byte{upgradetypes.VersionMapByte}, name...)
		require.True(t, versions.Has(key), name)
		versions.Delete(key)
	}
	accounts := c.Keepers.AccountKeeper
	for _, name := range keepers.PledgewayAccounts {
		addr := accounts.GetModuleAddress(name)
		require.NotNil(t, addr, name)
		if acc := accounts.GetAccount(ctx, addr); acc != nil {
			accounts.RemoveAccount(ctx, acc)
		}
		if squatted {
			require.NoError(t, c.Keepers.BankKeeper.SendCoins(ctx, c.sender(), addr, sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 7))))
			_, ordinary := accounts.GetAccount(ctx, addr).(*authtypes.BaseAccount)
			require.True(t, ordinary, name)
		}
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
	for name, squatted := range map[string]bool{"clean": false, "coins at the new accounts": true} {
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
	prior := map[string]sdk.AccountI{}
	for _, name := range keepers.PledgewayAccounts {
		prior[name] = c.Keepers.AccountKeeper.GetAccount(c.state(), authtypes.NewModuleAddress(name))
	}

	c.block()
	ctx := c.state()
	done, err := c.Keepers.UpgradeKeeper.GetDoneHeight(ctx, "v2.24")
	require.NoError(t, err)
	require.Equal(t, height, done)
	versions, err := c.Keepers.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	require.Equal(t, c.GetModuleManager().GetVersionMap(), versions)

	defaults := c.DefaultGenesis()
	state, err := c.GetModuleManager().ExportGenesisForModules(ctx, c.GetAppCodec(), keepers.PledgewayModules)
	require.NoError(t, err)
	// x/scoring opens its first period, to watch the validators from now on.
	watch := scoringtypes.DefaultGenesis()
	watch.State = &scoringtypes.State{Period: 1, NextHeight: height + int64(watch.Params.PeriodBlocks)}
	defaults[scoringtypes.ModuleName] = c.GetAppCodec().MustMarshalJSON(watch)
	// The one record: x/vaults takes the namespace of its custody vaults.
	names := policytypes.DefaultGenesis()
	names.Namespaces = []policytypes.Namespace{{Name: vaultstypes.ModuleName, Owner: vaultstypes.CustodyAddress().String(), CreatedHeight: height}}
	defaults[policytypes.ModuleName] = c.GetAppCodec().MustMarshalJSON(names)
	for _, name := range keepers.PledgewayModules {
		require.JSONEq(t, string(defaults[name]), string(state[name]), name)
	}

	for _, name := range keepers.PledgewayAccounts {
		addr := authtypes.NewModuleAddress(name)
		account, ok := c.Keepers.AccountKeeper.GetAccount(ctx, addr).(sdk.ModuleAccountI)
		require.True(t, ok, name)
		require.Equal(t, name, account.GetName())
		_, permissions := c.Keepers.AccountKeeper.GetModuleAddressAndPermissions(name)
		require.ElementsMatch(t, permissions, account.GetPermissions(), name)
		// x/collateral pays a job's reservation to the account of x/jobs.
		require.Equal(t, name != jobstypes.ModuleName, c.Keepers.BankKeeper.BlockedAddr(addr), name)
		if squatted {
			require.Equal(t, prior[name].GetAccountNumber(), account.GetAccountNumber(), name)
			require.Equal(t, math.NewInt(7), c.Keepers.BankKeeper.GetBalance(ctx, addr, sdk.DefaultBondDenom).Amount, name)
		}
	}

	// Nothing else moved, apart from the new accounts themselves.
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

// decide makes a block the way consensus does: propose, check, vote, commit.
// It returns the votes for the next block's proposer.
func (c *chain) decide(last abci.ExtendedCommitInfo, extended bool, txs ...[]byte) (*abci.RequestFinalizeBlock, *abci.ResponseFinalizeBlock, abci.ExtendedCommitInfo) {
	c.t.Helper()
	height := c.LastBlockHeight() + 1
	at := start.Add(time.Duration(height) * time.Second)
	proposer := c.validator.PubKey().Address()
	prepared, err := c.PrepareProposal(&abci.RequestPrepareProposal{Height: height, Time: at, Txs: txs, MaxTxBytes: 1 << 20,
		LocalLastCommit: last, ProposerAddress: proposer})
	require.NoError(c.t, err)
	var commit abci.CommitInfo
	for _, v := range last.Votes {
		commit.Votes = append(commit.Votes, abci.VoteInfo{Validator: v.Validator, BlockIdFlag: v.BlockIdFlag})
	}
	hash := sha256.Sum256(fmt.Append(nil, height))
	checked, err := c.ProcessProposal(&abci.RequestProcessProposal{Height: height, Time: at, Txs: prepared.Txs,
		ProposedLastCommit: commit, Hash: hash[:], ProposerAddress: proposer})
	require.NoError(c.t, err)
	require.True(c.t, checked.IsAccepted())

	vote := abci.ExtendedVoteInfo{Validator: abci.Validator{Address: proposer, Power: 1}, BlockIdFlag: tmproto.BlockIDFlagCommit}
	res, err := c.ExtendVote(context.Background(), &abci.RequestExtendVote{Height: height, Time: at, Hash: hash[:], Txs: prepared.Txs, ProposedLastCommit: commit})
	if extended {
		require.NoError(c.t, err)
		vote.VoteExtension = res.VoteExtension
		vote.ExtensionSignature, err = c.validator.Sign(tmtypes.VoteExtensionSignBytes(chainID,
			&tmproto.Vote{Type: tmproto.PrecommitType, Height: height, Extension: vote.VoteExtension}))
		require.NoError(c.t, err)
	} else {
		require.ErrorContains(c.t, err, "not enabled")
	}

	block := &abci.RequestFinalizeBlock{Height: height, Time: at, Txs: prepared.Txs, DecidedLastCommit: commit, Hash: hash[:], ProposerAddress: proposer}
	done, err := c.FinalizeBlock(block)
	require.NoError(c.t, err)
	_, err = c.Commit()
	require.NoError(c.t, err)
	return block, done, abci.ExtendedCommitInfo{Votes: []abci.ExtendedVoteInfo{vote}}
}

type reading struct{ observe.Observations }

func (r *reading) Latest() *observe.Observations { return &r.Observations }

// An upgraded chain has the oracles but does not run them, even where a
// validator already has a sidecar. One governance proposal turns them on.
func TestGovernanceActivatesTheOracles(t *testing.T) {
	c, height := v223(t, false)
	listed := sdk.AccAddress(make([]byte, 20))
	digest := sha256.Sum256([]byte("file"))
	sidecar := httptest.NewServer(observe.Handler(&reading{observe.Observations{
		Quotes: []observe.Quote{{Source: "fixture", Base: "LUNA", Quote: "USD", Price: "0.5", ObservedAt: start.Unix(), Simulated: true}},
		Lists: []observe.List{{Source: "test/list", Parser: "p/1", Publication: 1, Digest: digest[:], ReadAt: start.Unix(), Simulated: true,
			Records: []observe.Record{{Network: "cosmos:" + chainID, Address: listed, ID: "r", Category: "sanctioned"}}}},
	}}))
	defer sidecar.Close()
	c.sidecar = sidecar.URL
	var err error
	c.halted, err = json.Marshal(upgradetypes.Plan{Name: "v2.24", Height: height})
	require.NoError(t, err)
	c.open()
	defer func() { require.NoError(t, c.Close()) }()
	require.Eventually(t, func() bool { return len(c.Observations().Latest().Quotes) == 1 }, 10*time.Second, 10*time.Millisecond)
	c.block()

	var last abci.ExtendedCommitInfo
	apply := func(extended bool, txs ...[]byte) *abci.RequestFinalizeBlock {
		t.Helper()
		block, res, votes := c.decide(last, extended, txs...)
		last = votes
		for i := len(block.Txs) - len(txs); i < len(block.Txs); i++ {
			require.Zero(t, res.TxResults[i].Code, res.TxResults[i].Log)
		}
		return block
	}
	send := func() []byte {
		return c.sign(&banktypes.MsgSend{FromAddress: c.sender().String(), ToAddress: listed.String(),
			Amount: sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 1))})
	}
	defaults := c.DefaultGenesis()
	oracles := []string{voteexttypes.ModuleName, priceoracletypes.ModuleName, listoracletypes.ModuleName}
	inactive := func() {
		t.Helper()
		if abciParams := c.GetConsensusParams(c.state()).Abci; abciParams != nil {
			require.Zero(t, abciParams.VoteExtensionsEnableHeight)
		}
		state, err := c.GetModuleManager().ExportGenesisForModules(c.state(), c.GetAppCodec(), oracles)
		require.NoError(t, err)
		for _, name := range oracles {
			require.JSONEq(t, string(defaults[name]), string(state[name]), name)
		}
	}
	for range 3 {
		tx := send()
		require.Equal(t, [][]byte{tx}, apply(false, tx).Txs)
		inactive()
	}

	authority := authtypes.NewModuleAddress(govtypes.ModuleName).String()
	params := c.GetConsensusParams(c.state())
	enable := c.LastBlockHeight() + 20
	messages := []sdk.Msg{
		&consensustypes.MsgUpdateParams{Authority: authority, Block: params.Block, Evidence: params.Evidence, Validator: params.Validator,
			Abci: &tmproto.ABCIParams{VoteExtensionsEnableHeight: enable}},
		&priceoracletypes.MsgSetFeed{Authority: authority, Feed: priceoracletypes.Feed{
			Id: "luna-usd", Version: 1, Base: "LUNA", Quote: "USD", Decimals: 6, MinValue: math.OneInt(), MaxValue: math.NewInt(10_000_000),
			MaxAgeSeconds: 3600, MaxAheadSeconds: 5, StaleAfterBlocks: 5, StaleAfterSeconds: 3600, ActivationHeight: enable, Source: "fixture", Simulated: true}},
		&listoracletypes.MsgSetSource{Authority: authority, Source: listoracletypes.Source{
			Id: "test/list", Version: 1, Parser: "p/1", Networks: []string{"cosmos:" + chainID}, StaleAfterBlocks: 20, ActivationHeight: enable,
			Verdicts: []listoracletypes.CategoryVerdict{{Category: "sanctioned", Verdict: policytypes.Verdict_VERDICT_BLOCK}}, Simulated: true, MaxReadAgeSeconds: 3600}},
	}
	lists := listoracletypes.DefaultParams()
	lists.LocalNetwork = "cosmos:" + chainID
	messages = append(messages, &listoracletypes.MsgUpdateParams{Authority: authority, Params: lists})
	// Nobody but governance can do it.
	ctx, _ := c.state().CacheContext()
	for _, msg := range []sdk.Msg{
		&consensustypes.MsgUpdateParams{Authority: c.sender().String(), Block: params.Block, Evidence: params.Evidence, Validator: params.Validator,
			Abci: &tmproto.ABCIParams{VoteExtensionsEnableHeight: enable}},
		&priceoracletypes.MsgSetFeed{Authority: c.sender().String(), Feed: messages[1].(*priceoracletypes.MsgSetFeed).Feed},
		&listoracletypes.MsgSetSource{Authority: c.sender().String(), Source: messages[2].(*listoracletypes.MsgSetSource).Source},
	} {
		_, err := c.MsgServiceRouter().Handler(msg)(ctx, msg)
		require.Error(t, err, sdk.MsgTypeURL(msg))
	}

	proposal, err := govv1.NewMsgSubmitProposal(messages, sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 1_000)),
		c.sender().String(), "", "Oracles", "Turn the oracles on", false)
	require.NoError(t, err)
	apply(false, c.sign(proposal))
	inactive()
	apply(false, c.sign(govv1.NewMsgVote(c.sender(), 1, govv1.OptionYes, "")))
	inactive()
	for c.LastBlockHeight() < enable-1 {
		tx := send()
		require.Equal(t, [][]byte{tx}, apply(false, tx).Txs)
	}
	passed, err := c.Keepers.GovKeeper.Proposals.Get(c.state(), 1)
	require.NoError(t, err)
	require.Equal(t, govv1.StatusPassed, passed.Status, passed.FailedReason)
	require.Equal(t, enable, c.GetConsensusParams(c.state()).Abci.VoteExtensionsEnableHeight)

	// The votes for the enable height are the first to carry anything, and the
	// block after it the first to bring that in.
	tx := send()
	require.Equal(t, [][]byte{tx}, apply(true, tx).Txs)
	_, state, err := c.Keepers.PriceOracleKeeper.Price(c.state(), "luna-usd")
	require.NoError(t, err)
	require.Equal(t, priceoracletypes.PriceState_PRICE_STATE_UNINITIALIZED, state)
	tx = send()
	block := apply(true, tx)
	require.Len(t, block.Txs, 2)
	require.True(t, voteexttypes.IsCommitted(block.Txs[0]))
	require.Equal(t, tx, block.Txs[1])
	price, state, err := c.Keepers.PriceOracleKeeper.Price(c.state(), "luna-usd")
	require.NoError(t, err)
	require.Equal(t, priceoracletypes.PriceState_PRICE_STATE_FRESH, state)
	require.Equal(t, "500000", price.Value.String())
	// A list is complete once validators have confirmed what was stored.
	for range 3 {
		apply(true, send())
	}
	finding, err := c.Keepers.PolicyKeeper.WalletFeeds().Lookup(c.state(), "test/list", listed.String())
	require.NoError(t, err)
	require.Equal(t, policytypes.Finding{Verdict: policytypes.Verdict_VERDICT_BLOCK, Fresh: true}, finding)
}
