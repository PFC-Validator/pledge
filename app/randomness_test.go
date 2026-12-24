package app_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/rand"
	"path/filepath"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	"cosmossdk.io/math"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/crypto/ed25519"
	tmproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmttypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	slashingtypes "github.com/cosmos/cosmos-sdk/x/slashing/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/app"
	policy "github.com/terra-money/core/v2/x/policy/types"
	randomnesskeeper "github.com/terra-money/core/v2/x/randomness/keeper"
	"github.com/terra-money/core/v2/x/randomness/randomnesstest"
	randomness "github.com/terra-money/core/v2/x/randomness/types"
)

// Four real applications, three of which have a share in the directory that
// app.toml names, answer a signed request.
func TestRandomnessInTheApplication(t *testing.T) {
	const count = 4
	start := time.Now().UTC().Truncate(time.Second)
	var (
		keys       []ed25519.PrivKey
		validators []*cmttypes.Validator
		addresses  []string
	)
	for i := range count {
		key := ed25519.GenPrivKeyFromSecret(fmt.Append(nil, "randomness", i))
		keys = append(keys, key)
		validators = append(validators, cmttypes.NewValidator(key.PubKey(), 1))
		addresses = append(addresses, sdk.ConsAddress(key.PubKey().Address()).String())
	}
	epoch, files := randomnesstest.Committee("app", deskChain, randomness.Epoch{Number: 1, ActivationHeight: 1, RoundInterval: 2}, 3, addresses...)
	open := func(i int) *app.TerraApp {
		home := t.TempDir()
		options := simtestutil.AppOptionsMap{flags.FlagHome: home}
		if i > 0 {
			require.NoError(t, files[i].Save(filepath.Join(home, "epoch-1.json")))
			options["randomness.keys"] = home
		}
		chain := app.NewTerraApp(log.NewNopLogger(), dbm.NewMemDB(), nil, true, nil, setupSimulationHome(t, home), 0, app.MakeEncodingConfig(),
			options, wasmtypes.DefaultNodeConfig(), baseapp.SetChainID(deskChain))
		t.Cleanup(func() { require.NoError(t, chain.Close()) })
		return chain
	}
	var chains []*app.TerraApp
	for i := range count {
		chains = append(chains, open(i))
	}

	first := chains[0]
	owner := secp256k1.GenPrivKeyFromSecret([]byte("owner"))
	account := authtypes.NewBaseAccount(sdk.AccAddress(owner.PubKey().Address()), owner.PubKey(), 0, 0)
	genesis, err := simtestutil.GenesisStateWithValSet(first.GetAppCodec(), first.DefaultGenesis(), cmttypes.NewValidatorSet(validators),
		[]authtypes.GenesisAccount{account}, banktypes.Balance{Address: account.Address, Coins: sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 1_000_000_000))})
	require.NoError(t, err)
	// The helper funds the bonded pool for one validator only.
	var bank banktypes.GenesisState
	first.GetAppCodec().MustUnmarshalJSON(genesis[banktypes.ModuleName], &bank)
	bank.Supply = nil
	for i, b := range bank.Balances {
		if b.Address == authtypes.NewModuleAddress(stakingtypes.BondedPoolName).String() {
			bank.Balances[i].Coins = b.Coins.MulInt(math.NewInt(count))
		}
	}
	genesis[banktypes.ModuleName] = first.GetAppCodec().MustMarshalJSON(&bank)
	slashing := slashingtypes.DefaultGenesisState()
	for _, v := range validators {
		address := sdk.ConsAddress(v.Address)
		slashing.SigningInfos = append(slashing.SigningInfos, slashingtypes.SigningInfo{
			Address: address.String(), ValidatorSigningInfo: slashingtypes.NewValidatorSigningInfo(address, 0, 0, time.Unix(0, 0), false, 0),
		})
	}
	genesis[slashingtypes.ModuleName] = first.GetAppCodec().MustMarshalJSON(slashing)
	names := policy.DefaultGenesis()
	names.Namespaces = []policy.Namespace{{Name: "demo", Owner: account.Address}}
	genesis[policy.ModuleName] = first.GetAppCodec().MustMarshalJSON(names)
	draws := randomness.DefaultGenesis()
	draws.Epochs = []randomness.Epoch{epoch}
	genesis[randomness.ModuleName] = first.GetAppCodec().MustMarshalJSON(draws)
	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	params := *simtestutil.DefaultConsensusParams
	params.Abci = &tmproto.ABCIParams{VoteExtensionsEnableHeight: 1}
	for _, chain := range chains {
		_, err := chain.InitChain(&abci.RequestInitChain{ChainId: deskChain, Time: start, InitialHeight: 1, ConsensusParams: &params, AppStateBytes: state})
		require.NoError(t, err)
	}

	config := app.MakeEncodingConfig().TxConfig
	request := &randomness.MsgRequestRandomness{Requester: account.Address, Draw: "demo/first", InputCommitment: epoch.KeyId}
	signed, err := simtestutil.GenSignedMockTx(rand.New(rand.NewSource(1)), config, []sdk.Msg{request},
		sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 1_000_000)), 1_000_000, deskChain, []uint64{0}, []uint64{0}, owner)
	require.NoError(t, err)
	tx, err := config.TxEncoder()(signed)
	require.NoError(t, err)

	var last abci.ExtendedCommitInfo
	for height := int64(1); height <= 8; height++ {
		at := start.Add(time.Duration(height) * time.Second)
		proposer, address := chains[height%count], keys[height%count].PubKey().Address()
		var txs [][]byte
		if height == 2 {
			txs = [][]byte{tx}
		}
		prepared, err := proposer.PrepareProposal(&abci.RequestPrepareProposal{Height: height, Time: at, Txs: txs, MaxTxBytes: 1 << 20, LocalLastCommit: last, ProposerAddress: address})
		require.NoError(t, err)
		decided := abci.CommitInfo{}
		for _, v := range last.Votes {
			decided.Votes = append(decided.Votes, abci.VoteInfo{Validator: v.Validator, BlockIdFlag: v.BlockIdFlag})
		}
		hash := sha256.Sum256(fmt.Append(nil, height))
		last = abci.ExtendedCommitInfo{}
		for i, chain := range chains {
			res, err := chain.ProcessProposal(&abci.RequestProcessProposal{Height: height, Time: at, Txs: prepared.Txs, ProposedLastCommit: decided, Hash: hash[:], ProposerAddress: address})
			require.NoError(t, err)
			require.True(t, res.IsAccepted())
			extended, err := chain.ExtendVote(context.Background(), &abci.RequestExtendVote{Height: height, Time: at, Hash: hash[:], Txs: prepared.Txs, ProposedLastCommit: decided})
			require.NoError(t, err)
			signature, err := keys[i].Sign(cmttypes.VoteExtensionSignBytes(deskChain, &tmproto.Vote{Type: tmproto.PrecommitType, Height: height, Extension: extended.VoteExtension}))
			require.NoError(t, err)
			last.Votes = append(last.Votes, abci.ExtendedVoteInfo{Validator: abci.Validator{Address: keys[i].PubKey().Address(), Power: 1},
				BlockIdFlag: tmproto.BlockIDFlagCommit, VoteExtension: extended.VoteExtension, ExtensionSignature: signature})
		}
		var appHash []byte
		for i, chain := range chains {
			res, err := chain.FinalizeBlock(&abci.RequestFinalizeBlock{Height: height, Time: at, Txs: prepared.Txs, DecidedLastCommit: decided, Hash: hash[:], ProposerAddress: address})
			require.NoError(t, err)
			if len(txs) > 0 {
				result := res.TxResults[len(res.TxResults)-1]
				require.Zero(t, result.Code, result.Log)
			}
			_, err = chain.Commit()
			require.NoError(t, err)
			if i == 0 {
				appHash = res.AppHash
			}
			require.Equal(t, appHash, res.AppHash, "height %d", height)
		}
	}

	read := func(chain *app.TerraApp) randomness.DrawProof {
		ctx, err := chain.CreateQueryContext(0, false)
		require.NoError(t, err)
		res, err := randomnesskeeper.NewQueryServerImpl(chain.Keepers.RandomnessKeeper).Proof(ctx, &randomness.QueryProofRequest{Draw: "demo/first"})
		require.NoError(t, err)
		checked, err := res.Proof.Verify(epoch.Key.Public())
		require.NoError(t, err)
		return checked
	}
	proof := read(first)
	require.EqualValues(t, 3, proof.Request.CutoffHeight)

	exported, err := first.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(t, err)
	again := open(0)
	_, err = again.InitChain(&abci.RequestInitChain{ChainId: deskChain, Time: start.Add(time.Minute), InitialHeight: exported.Height,
		ConsensusParams: &exported.ConsensusParams, AppStateBytes: exported.AppState})
	require.NoError(t, err)
	_, err = again.FinalizeBlock(&abci.RequestFinalizeBlock{Height: exported.Height, Time: start.Add(time.Minute)})
	require.NoError(t, err)
	_, err = again.Commit()
	require.NoError(t, err)
	require.Equal(t, proof, read(again))
	require.NotNil(t, first.AutoCliOpts().ModuleOptions[randomness.ModuleName])
}

// An audit takes obligations that the desk really funded, and no others.
func TestAuditOfFundedInvoices(t *testing.T) {
	d := newDesk(t, deskChain)
	d.open()
	for _, name := range []string{"a", "b", "c"} {
		execute := d.queue(name, d.approve(name))
		if name != "c" {
			d.do(execute, nil)
		}
	}
	var addresses []string
	for i := range 4 {
		addresses = append(addresses, sdk.ConsAddress(fmt.Appendf(nil, "validator%011d", i)).String())
	}
	epoch, _ := randomnesstest.Committee("desk", deskChain, randomness.Epoch{Number: 1, ActivationHeight: d.LastBlockHeight() + 2, RoundInterval: 5}, 3, addresses...)
	d.do(&randomness.MsgRegisterEpoch{Authority: authtypes.NewModuleAddress(govtypes.ModuleName).String(), Epoch: epoch}, nil)
	d.next()
	audit := &randomness.MsgCommitAudit{Requester: d.address("funder"), Namespace: "desk", Funder: d.address("funder"),
		Period: d.now.Format("2006-01"), SampleSize: 1, Obligations: []string{"desk/a", "desk/b", "desk/c"}}
	d.now = d.now.AddDate(0, 1, 0)
	d.next()
	require.ErrorContains(t, d.try(audit, nil), "desk/c is not funded")
	audit.Obligations = audit.Obligations[:2]
	d.do(audit, nil)
	d.next()
}

// An invoice funded in one month is audited in the next, also on a chain that
// was exported and imported in between. The test sends blocks only, so the
// application itself has to notice that a month began.
func TestAuditOfAPastMonth(t *testing.T) {
	d := newDesk(t, deskChain)
	d.open()
	var addresses []string
	for i := range 4 {
		addresses = append(addresses, sdk.ConsAddress(fmt.Appendf(nil, "validator%011d", i)).String())
	}
	epoch, _ := randomnesstest.Committee("desk", deskChain, randomness.Epoch{Number: 1, ActivationHeight: d.LastBlockHeight() + 2, RoundInterval: 5}, 3, addresses...)
	d.do(&randomness.MsgRegisterEpoch{Authority: authtypes.NewModuleAddress(govtypes.ModuleName).String(), Epoch: epoch}, nil)
	audit := func(period string, obligations ...string) error {
		return d.try(&randomness.MsgCommitAudit{Requester: d.address("funder"), Namespace: "desk", Funder: d.address("funder"),
			Period: period, SampleSize: 1, Obligations: obligations}, nil)
	}
	january, february := "2027-01", "2027-02"
	require.Equal(t, january, d.now.Format("2006-01"))
	d.now = time.Date(2027, 1, 31, 23, 59, 50, 0, time.UTC)
	d.next()
	d.do(d.queue("a", d.approve("a")), nil)
	d.now = time.Date(2027, 1, 31, 23, 59, 58, 0, time.UTC)
	d.next() // the last block of January
	last := d.LastBlockHeight()
	d.next() // the first of February
	d.next()
	d.do(d.queue("b", d.approve("b")), nil)
	d = d.restarted()

	require.ErrorContains(t, audit(january, "desk/a", "desk/b"), "funded at height")
	require.ErrorContains(t, audit(february, "desk/b"), "has not ended")
	d.now = time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	d.next()
	require.ErrorContains(t, audit(february, "desk/a"), "funded at height")
	require.Error(t, audit("2027-03", "desk/b"))
	require.NoError(t, audit(january, "desk/a"))
	require.NoError(t, audit(february, "desk/b"))
	d = d.restarted()

	state, err := d.Keepers.RandomnessKeeper.ExportGenesis(d.ctx())
	require.NoError(t, err)
	require.Len(t, state.Audits, 2)
	require.Len(t, state.Months, 3)
	require.Equal(t, january, state.Months[0].Period)
	require.Equal(t, randomness.Month{Period: february, FirstHeight: last + 1}, state.Months[1])
}
