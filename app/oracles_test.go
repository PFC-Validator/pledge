package app_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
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
	slashingtypes "github.com/cosmos/cosmos-sdk/x/slashing/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/app"
	listoracle "github.com/terra-money/core/v2/x/listoracle/types"
	policy "github.com/terra-money/core/v2/x/policy/types"
	priceoracle "github.com/terra-money/core/v2/x/priceoracle/types"
	"github.com/terra-money/core/v2/x/voteext/observe"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
)

const oracleChain = "Pledgeway-9"

type published struct{ observe.Observations }

func (p *published) Latest() *observe.Observations { return &p.Observations }

// Seven real applications decide blocks together. Five read an honest sidecar,
// one reads a sidecar that lies and one has none.
func TestOraclesInTheApplication(t *testing.T) {
	const enable = 4
	start := time.Now().UTC().Truncate(time.Second)
	wallet := sha256.Sum256([]byte("listed"))
	digest := sha256.Sum256([]byte("file"))
	answer := func(price string, records ...observe.Record) *published {
		return &published{observe.Observations{
			Quotes: []observe.Quote{{Source: "fixture", Base: "LUNA", Quote: "USD", Price: price, ObservedAt: start.Unix(), Simulated: true}},
			Lists:  []observe.List{{Source: "test/list", Parser: "p/1", Publication: 1, Digest: digest[:], Records: records, ReadAt: start.Unix(), Simulated: true}},
		}}
	}
	record := observe.Record{Network: "cosmos:" + oracleChain, Address: wallet[:20], ID: "r", Category: "sanctioned"}
	honest := httptest.NewServer(observe.Handler(answer("0.5", record)))
	defer honest.Close()
	liar := httptest.NewServer(observe.Handler(answer("0.9")))
	defer liar.Close()

	sidecars := []string{honest.URL, liar.URL, honest.URL, honest.URL, "", honest.URL, honest.URL}
	const count = 7
	var (
		keys       []ed25519.PrivKey
		validators []*cmttypes.Validator
		chains     []*app.TerraApp
	)
	for i, address := range sidecars {
		key := ed25519.GenPrivKeyFromSecret([]byte(fmt.Sprint("oracle", i)))
		keys = append(keys, key)
		validators = append(validators, cmttypes.NewValidator(key.PubKey(), 1))
		home := t.TempDir()
		chain := app.NewTerraApp(log.NewNopLogger(), dbm.NewMemDB(), nil, true, nil, setupSimulationHome(t, home), 0, app.MakeEncodingConfig(),
			simtestutil.AppOptionsMap{flags.FlagHome: home, "observations.sidecar": address}, wasmtypes.DefaultNodeConfig(), baseapp.SetChainID(oracleChain))
		t.Cleanup(func() { require.NoError(t, chain.Close()) })
		chains = append(chains, chain)
	}

	first := chains[0]
	owner := authtypes.NewBaseAccount(sdk.AccAddress(secp256k1.GenPrivKeyFromSecret([]byte("owner")).PubKey().Address()), nil, 0, 0)
	genesis, err := simtestutil.GenesisStateWithValSet(first.GetAppCodec(), first.DefaultGenesis(), cmttypes.NewValidatorSet(validators),
		[]authtypes.GenesisAccount{owner}, banktypes.Balance{Address: owner.Address, Coins: sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 1_000_000))})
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
	genesis[priceoracle.ModuleName] = first.GetAppCodec().MustMarshalJSON(&priceoracle.GenesisState{Params: priceoracle.DefaultParams(), Feeds: []priceoracle.Feed{{
		Id: "luna-usd", Version: 1, Base: "LUNA", Quote: "USD", Decimals: 6, MinValue: math.OneInt(), MaxValue: math.NewInt(10_000_000),
		MaxAgeSeconds: 3600, MaxAheadSeconds: 5, StaleAfterBlocks: 5, StaleAfterSeconds: 3600, ActivationHeight: 1, Source: "fixture", Simulated: true,
	}}})
	lists := listoracle.DefaultGenesis()
	lists.Params.LocalNetwork = "cosmos:" + oracleChain
	lists.Sources = []listoracle.Source{{
		Id: "test/list", Version: 1, Parser: "p/1", Networks: []string{lists.Params.LocalNetwork}, StaleAfterBlocks: 20, ActivationHeight: 1,
		Verdicts: []listoracle.CategoryVerdict{{Category: "sanctioned", Verdict: policy.Verdict_VERDICT_BLOCK}}, Simulated: true, MaxReadAgeSeconds: 3600,
	}}
	genesis[listoracle.ModuleName] = first.GetAppCodec().MustMarshalJSON(lists)
	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	params := *simtestutil.DefaultConsensusParams
	params.Abci = &tmproto.ABCIParams{VoteExtensionsEnableHeight: enable}
	for i, chain := range chains {
		_, err := chain.InitChain(&abci.RequestInitChain{ChainId: oracleChain, Time: start, InitialHeight: 1, ConsensusParams: &params, AppStateBytes: state})
		require.NoError(t, err)
		if sidecars[i] != "" {
			require.Eventually(t, func() bool { return chain.Observations() != nil && len(chain.Observations().Latest().Quotes) == 1 }, 10*time.Second, 10*time.Millisecond)
		}
	}

	var last abci.ExtendedCommitInfo
	for height := int64(1); height <= enable+6; height++ {
		at := start.Add(time.Duration(height) * time.Second)
		proposer := chains[height%count]
		prepared, err := proposer.PrepareProposal(&abci.RequestPrepareProposal{Height: height, Time: at, MaxTxBytes: 1 << 20, LocalLastCommit: last, ProposerAddress: keys[height%count].PubKey().Address()})
		require.NoError(t, err)
		require.Equal(t, height > enable, len(prepared.Txs) == 1 && voteext.IsCommitted(prepared.Txs[0]))
		decided := abci.CommitInfo{}
		for _, v := range last.Votes {
			decided.Votes = append(decided.Votes, abci.VoteInfo{Validator: v.Validator, BlockIdFlag: v.BlockIdFlag})
		}
		hash := sha256.Sum256(fmt.Append(nil, height))
		block := &abci.RequestFinalizeBlock{Height: height, Time: at, Txs: prepared.Txs, DecidedLastCommit: decided, Hash: hash[:], ProposerAddress: keys[height%count].PubKey().Address()}
		for _, chain := range chains {
			res, err := chain.ProcessProposal(&abci.RequestProcessProposal{Height: height, Time: at, Txs: block.Txs, ProposedLastCommit: decided, Hash: hash[:], ProposerAddress: block.ProposerAddress})
			require.NoError(t, err)
			require.True(t, res.IsAccepted())
			if height > enable {
				// A forged copy is refused, and does not disturb the good one.
				forged := append([]byte{}, block.Txs[0]...)
				forged[len(forged)-1] ^= 1
				res, err = chain.ProcessProposal(&abci.RequestProcessProposal{Height: height, Time: at, Txs: [][]byte{forged}, ProposedLastCommit: decided, Hash: []byte("forged"), ProposerAddress: block.ProposerAddress})
				require.NoError(t, err)
				require.False(t, res.IsAccepted())
				res, err = chain.ProcessProposal(&abci.RequestProcessProposal{Height: height, Time: at, Txs: block.Txs, ProposedLastCommit: decided, Hash: hash[:], ProposerAddress: block.ProposerAddress})
				require.NoError(t, err)
				require.True(t, res.IsAccepted())
			}
		}
		last = abci.ExtendedCommitInfo{}
		for i, chain := range chains {
			vote := abci.ExtendedVoteInfo{Validator: abci.Validator{Address: keys[i].PubKey().Address(), Power: 1}, BlockIdFlag: tmproto.BlockIDFlagCommit}
			if height >= enable {
				extended, err := chain.ExtendVote(context.Background(), &abci.RequestExtendVote{Height: height, Time: at, Hash: hash[:], Txs: block.Txs, ProposedLastCommit: decided})
				require.NoError(t, err)
				require.Equal(t, sidecars[i] == "", len(extended.VoteExtension) == 0)
				vote.VoteExtension = extended.VoteExtension
				vote.ExtensionSignature, err = keys[i].Sign(cmttypes.VoteExtensionSignBytes(oracleChain, &tmproto.Vote{Type: tmproto.PrecommitType, Height: height, Extension: vote.VoteExtension}))
				require.NoError(t, err)
				for _, other := range chains {
					res, err := other.VerifyVoteExtension(&abci.RequestVerifyVoteExtension{Height: height, Hash: hash[:], ValidatorAddress: vote.Validator.Address, VoteExtension: vote.VoteExtension})
					require.NoError(t, err)
					require.True(t, res.IsAccepted())
				}
			}
			last.Votes = append(last.Votes, vote)
		}
		var appHash string
		for i, chain := range chains {
			res, err := chain.FinalizeBlock(block)
			require.NoError(t, err)
			_, err = chain.Commit()
			require.NoError(t, err)
			if i == 0 {
				appHash = hex.EncodeToString(res.AppHash)
			}
			require.Equal(t, appHash, hex.EncodeToString(res.AppHash), "height %d", height)
		}
	}

	for _, chain := range chains {
		ctx, err := chain.CreateQueryContext(0, false)
		require.NoError(t, err)
		price, status, err := chain.Keepers.PriceOracleKeeper.Price(ctx, "luna-usd")
		require.NoError(t, err)
		require.Equal(t, priceoracle.PriceState_PRICE_STATE_FRESH, status)
		require.Equal(t, "500000", price.Value.String())
		require.EqualValues(t, 6, price.Power)
		require.EqualValues(t, count, price.TotalPower)

		feeds := chain.Keepers.PolicyKeeper.WalletFeeds()
		finding, err := feeds.Lookup(ctx, "test/list", sdk.AccAddress(wallet[:20]).String())
		require.NoError(t, err)
		require.Equal(t, policy.Finding{Verdict: policy.Verdict_VERDICT_BLOCK, Fresh: true}, finding)
		finding, err = feeds.Lookup(ctx, "test/list", owner.Address)
		require.NoError(t, err)
		require.Equal(t, policy.Finding{Fresh: true}, finding)
	}

	// The state of all three modules survives an export.
	exported, err := first.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(t, err)
	home := t.TempDir()
	again := app.NewTerraApp(log.NewNopLogger(), dbm.NewMemDB(), nil, true, nil, setupSimulationHome(t, home), 0, app.MakeEncodingConfig(),
		simtestutil.AppOptionsMap{flags.FlagHome: home}, wasmtypes.DefaultNodeConfig(), baseapp.SetChainID(oracleChain))
	t.Cleanup(func() { require.NoError(t, again.Close()) })
	_, err = again.InitChain(&abci.RequestInitChain{ChainId: oracleChain, Time: start.Add(time.Minute), InitialHeight: exported.Height,
		ConsensusParams: &exported.ConsensusParams, AppStateBytes: exported.AppState})
	require.NoError(t, err)
	// Its first block has no earlier votes, and is decided all the same.
	at := start.Add(2 * time.Minute)
	proposer := keys[0].PubKey().Address()
	prepared, err := again.PrepareProposal(&abci.RequestPrepareProposal{Height: exported.Height, Time: at, MaxTxBytes: 1 << 20, ProposerAddress: proposer})
	require.NoError(t, err)
	checked, err := again.ProcessProposal(&abci.RequestProcessProposal{Height: exported.Height, Time: at, Txs: prepared.Txs, ProposerAddress: proposer})
	require.NoError(t, err)
	require.True(t, checked.IsAccepted())
	_, err = again.FinalizeBlock(&abci.RequestFinalizeBlock{Height: exported.Height, Time: at, Txs: prepared.Txs, ProposerAddress: proposer})
	require.NoError(t, err)
	_, err = again.Commit()
	require.NoError(t, err)
	ctx, err := again.CreateQueryContext(0, false)
	require.NoError(t, err)
	price, _, err := again.Keepers.PriceOracleKeeper.Price(ctx, "luna-usd")
	require.NoError(t, err)
	require.Equal(t, "500000", price.Value.String())
}

// Without vote extensions the application proposes and accepts exactly what it
// did before.
func TestOraclesLeaveOldBlocksAlone(t *testing.T) {
	d := newDesk(t, oracleChain)
	txs := [][]byte{[]byte("not a transaction")}
	next := d.LastBlockHeight() + 1
	res, err := d.ProcessProposal(&abci.RequestProcessProposal{Height: next, Time: d.now, Txs: txs, Hash: []byte("h")})
	require.NoError(t, err)
	require.True(t, res.IsAccepted())
	require.NotNil(t, d.AutoCliOpts().ModuleOptions[voteext.ModuleName])
}
