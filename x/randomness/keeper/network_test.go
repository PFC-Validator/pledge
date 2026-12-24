package keeper_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/crypto/ed25519"
	cryptoenc "github.com/cometbft/cometbft/crypto/encoding"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmttypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/codec"
	"github.com/cosmos/cosmos-sdk/codec/address"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtx "github.com/cosmos/cosmos-sdk/x/auth/tx"
	consensuskeeper "github.com/cosmos/cosmos-sdk/x/consensus/keeper"
	consensustypes "github.com/cosmos/cosmos-sdk/x/consensus/types"
	"github.com/cosmos/cosmos-sdk/x/tx/signing"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	obligations "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
	pricekeeper "github.com/terra-money/core/v2/x/priceoracle/keeper"
	pricetypes "github.com/terra-money/core/v2/x/priceoracle/types"
	"github.com/terra-money/core/v2/x/randomness/beacon"
	"github.com/terra-money/core/v2/x/randomness/keeper"
	"github.com/terra-money/core/v2/x/randomness/randomnesstest"
	"github.com/terra-money/core/v2/x/randomness/types"
	topicskeeper "github.com/terra-money/core/v2/x/topics/keeper"
	topicstypes "github.com/terra-money/core/v2/x/topics/types"
	voteextkeeper "github.com/terra-money/core/v2/x/voteext/keeper"
	"github.com/terra-money/core/v2/x/voteext/observe"
	voteexttypes "github.com/terra-money/core/v2/x/voteext/types"
	"github.com/terra-money/core/v2/x/voteext/voteexttest"
)

const chainID = "Pledgeway-randomness-test"

var (
	authority = account("authority")
	owner     = account("owner")
	funder    = account("funder")
	// Block 1 is the last of December, in which the obligations were funded.
	start = time.Date(2026, 12, 31, 23, 59, 50, 0, time.UTC)
)

func account(name string) string {
	return sdk.AccAddress(pledgeway.Hash([]byte(name))[:20]).String()
}

// funded answers for obligations "demo/R001" and up, which the funder paid,
// except for "demo/open" and "demo/elses".
type funded struct{}

func (funded) GetObligation(_ sdk.Context, id string) (obligations.Obligation, error) {
	o := obligations.Obligation{
		Id: id, Terms: obligations.Terms{Funder: funder}, State: obligations.ObligationState_OBLIGATION_STATE_FUNDED,
		Funding: &pledgeway.EffectRef{Module: "collateral", Kind: "payment", Id: id, Height: 1},
	}
	// "demo/H12" was funded at height 12.
	if height, ok := strings.CutPrefix(id, "demo/H"); ok {
		var err error
		o.Funding.Height, err = strconv.ParseInt(height, 10, 64)
		return o, err
	}
	switch id {
	case "demo/none":
		return o, pledgeway.ErrNotFound
	case "demo/open":
		o.State, o.Funding = obligations.ObligationState_OBLIGATION_STATE_APPROVED, nil
	case "demo/elses":
		o.Terms.Funder = owner
	case "demo/R002":
		o.State = obligations.ObligationState_OBLIGATION_STATE_CLOSED
	}
	return o, nil
}

func batch(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("demo/R%03d", i+1)
	}
	return out
}

func audit(period string, ids []string) *types.MsgCommitAudit {
	return &types.MsgCommitAudit{Requester: owner, Namespace: "demo", Funder: funder, Period: period, SampleSize: 5, Obligations: ids}
}

func auditID(period string) string { return "demo/" + types.AuditName(period, funder) }

type quotes struct{ observe.Observations }

func (q *quotes) Latest() *observe.Observations { return &q.Observations }

// app has the vote-extension transport with the price and randomness slots,
// and topics to deliver results through.
type app struct {
	*baseapp.BaseApp
	cdc      codec.Codec
	tx       client.TxConfig
	random   *keeper.Keeper
	prices   *pricekeeper.Keeper
	topics   *topicskeeper.Keeper
	transfer *voteextkeeper.Keeper
	genesis  types.GenesisState
}

type validator struct {
	key   ed25519.PrivKey
	power int64
	db    dbm.DB
	app   *app
	keys  *beacon.Keys
	// mute keeps the shares back and votes all the same.
	mute bool
	// forge replaces the signed extension.
	forge func(height int64, honest []byte) []byte
}

func (v *validator) address() sdk.ConsAddress { return sdk.ConsAddress(v.key.PubKey().Address()) }

type network struct {
	t          testing.TB
	validators []*validator
	genesis    types.GenesisState
	initial    int64
	height     int64
	last       abci.ExtendedCommitInfo
	results    []*abci.ExecTxResult
}

func newValidators(powers ...int64) []*validator {
	out := make([]*validator, len(powers))
	for i, p := range powers {
		out[i] = &validator{key: ed25519.GenPrivKeyFromSecret(fmt.Append(nil, "validator", i)), power: p, db: dbm.NewMemDB()}
	}
	return out
}

func addresses(validators []*validator) []string {
	out := make([]string, len(validators))
	for i, v := range validators {
		out[i] = v.address().String()
	}
	return out
}

// give makes a committee of the validators and hands out its shares.
func give(t testing.TB, name string, e types.Epoch, threshold int, validators []*validator, all map[*validator][]beacon.KeyFile) types.Epoch {
	e, files := randomnesstest.Committee(name, chainID, e, threshold, addresses(validators)...)
	for i, v := range validators {
		all[v] = append(all[v], files[i])
		var err error
		v.keys, err = beacon.NewKeys(chainID, all[v]...)
		require.NoError(t, err)
	}
	return e
}

// newNetwork starts a chain whose block 1 is the first with vote extensions.
func newNetwork(t testing.TB, validators []*validator, g types.GenesisState, initial int64) *network {
	n := &network{t: t, validators: validators, genesis: g, initial: initial, height: initial - 1}
	params := cmttypes.DefaultConsensusParams()
	params.ABCI.VoteExtensionsEnableHeight = initial
	consensus := params.ToProto()
	for _, v := range validators {
		n.start(v)
		_, err := v.app.InitChain(&abci.RequestInitChain{ChainId: chainID, Time: at(initial), InitialHeight: initial, ConsensusParams: &consensus})
		require.NoError(t, err)
	}
	return n
}

func at(height int64) time.Time { return start.Add(time.Duration(height) * 6 * time.Second) }

// start builds a validator's application over its database, as after a
// restart.
func (n *network) start(v *validator) {
	registry, err := codectypes.NewInterfaceRegistryWithOptions(codectypes.InterfaceRegistryOptions{
		ProtoFiles: proto.HybridResolver,
		SigningOptions: signing.Options{
			AddressCodec:          address.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix()),
			ValidatorAddressCodec: address.NewBech32Codec(sdk.GetConfig().GetBech32ValidatorAddrPrefix()),
		},
	})
	require.NoError(n.t, err)
	pricetypes.RegisterInterfaces(registry)
	topicstypes.RegisterInterfaces(registry)
	policytypes.RegisterInterfaces(registry)
	types.RegisterInterfaces(registry)
	cdc := codec.NewProtoCodec(registry)
	txConfig := authtx.NewTxConfig(cdc, authtx.DefaultSignModes)
	stores := storetypes.NewKVStoreKeys(consensustypes.StoreKey, voteexttypes.StoreKey, pricetypes.StoreKey, policytypes.StoreKey, topicstypes.StoreKey, types.StoreKey)
	store := func(name string) *storetypes.KVStoreKey { return stores[name] }

	keys := voteexttest.Keys{}
	for _, o := range n.validators {
		keys[string(o.address())], err = cryptoenc.PubKeyToProto(o.key.PubKey())
		require.NoError(n.t, err)
	}
	policy := policykeeper.NewKeeper(cdc, runtime.NewKVStoreService(store(policytypes.StoreKey)), authority)
	a := &app{
		BaseApp: baseapp.NewBaseApp("randomness", log.NewNopLogger(), v.db, txConfig.TxDecoder(), baseapp.SetOptimisticExecution(), baseapp.SetChainID(chainID)),
		cdc:     cdc, tx: txConfig, genesis: n.genesis,
		random:   keeper.NewKeeper(cdc, runtime.NewKVStoreService(store(types.StoreKey)), policy, funded{}, authority),
		prices:   pricekeeper.NewKeeper(cdc, runtime.NewKVStoreService(store(pricetypes.StoreKey)), authority),
		topics:   topicskeeper.NewKeeper(cdc, runtime.NewKVStoreService(store(topicstypes.StoreKey)), policy, authority),
		transfer: voteextkeeper.NewKeeper(cdc, runtime.NewKVStoreService(store(voteexttypes.StoreKey)), keys),
	}
	a.topics.RegisterHandler(expected.HandlerDrawResult, 1, a.random.CommandHandler())
	if v.keys != nil {
		a.random.SetSigner(v.keys)
	}
	a.prices.SetObservations(&quotes{observe.Observations{Quotes: []observe.Quote{{
		Source: "test", Base: "LUNA", Quote: "USD", Price: "2", ObservedAt: at(n.initial).Unix(), Simulated: true,
	}}}})
	params := consensuskeeper.NewKeeper(cdc, runtime.NewKVStoreService(store(consensustypes.StoreKey)), authority, runtime.EventService{})
	a.SetInterfaceRegistry(registry)
	a.SetTxEncoder(txConfig.TxEncoder())
	a.SetParamStore(params.ParamsStore)
	a.MountKVStores(stores)
	types.RegisterMsgServer(a.MsgServiceRouter(), keeper.NewMsgServerImpl(a.random))
	topicstypes.RegisterMsgServer(a.MsgServiceRouter(), topicskeeper.NewMsgServerImpl(a.topics))
	a.transfer.RegisterSlot(a.prices.Slot())
	a.transfer.RegisterSlot(a.random.Slot())
	proposals := baseapp.NewDefaultProposalHandler(a.Mempool(), a.BaseApp)
	a.SetPrepareProposal(a.transfer.PrepareProposalHandler(proposals.PrepareProposalHandler()))
	a.SetProcessProposal(a.transfer.ProcessProposalHandler(proposals.ProcessProposalHandler()))
	a.SetExtendVoteHandler(a.transfer.ExtendVoteHandler())
	a.SetVerifyVoteExtensionHandler(a.transfer.VerifyVoteExtensionHandler())
	a.SetPreBlocker(a.transfer.PreBlocker(func(sdk.Context, *abci.RequestFinalizeBlock) (*sdk.ResponsePreBlock, error) {
		return &sdk.ResponsePreBlock{}, nil
	}))
	a.SetBeginBlocker(func(ctx sdk.Context) (sdk.BeginBlock, error) { return sdk.BeginBlock{}, a.random.BeginBlocker(ctx) })
	a.SetInitChainer(func(ctx sdk.Context, _ *abci.RequestInitChain) (*abci.ResponseInitChain, error) {
		p := *policytypes.DefaultGenesis()
		p.Namespaces = []policytypes.Namespace{{Name: "demo", Owner: owner, CreatedHeight: 0}}
		o := *topicstypes.DefaultGenesis()
		o.Topics = []topicstypes.Topic{{
			Id: "demo/draws", Owner: owner, Visibility: topicstypes.Visibility_VISIBILITY_PUBLIC, Publishers: []string{owner}, Executors: []string{owner},
			Handlers: []string{expected.HandlerDrawResult}, NextSequence: 1, FirstSequence: 1, PolicyVersion: 1,
		}}
		prices := pricetypes.GenesisState{Params: pricetypes.DefaultParams(), Feeds: []pricetypes.Feed{{
			Id: "LUNA", Version: 1, Base: "LUNA", Quote: "USD", MinValue: sdkmath.NewInt(1), MaxValue: sdkmath.NewInt(10), MaxAgeSeconds: 100_000,
			MaxAheadSeconds: 100_000, StaleAfterBlocks: 2, StaleAfterSeconds: 100_000, ActivationHeight: 1, Source: "test", Simulated: true,
		}}}
		return &abci.ResponseInitChain{}, firstError(
			a.transfer.InitGenesis(ctx, *voteexttypes.DefaultGenesis()), policy.InitGenesis(ctx, p), a.topics.InitGenesis(ctx, o),
			a.prices.InitGenesis(ctx, prices), a.random.InitGenesis(ctx, a.genesis))
	})
	require.NoError(n.t, a.LoadLatestVersion())
	v.app = a
}

func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// next decides one block with the messages, one in each transaction, in the
// order CometBFT calls the application. Every node must agree.
func (n *network) next(msgs ...sdk.Msg) {
	n.t.Helper()
	height := n.height + 1
	last := abci.CommitInfo{}
	for _, v := range n.last.Votes {
		last.Votes = append(last.Votes, abci.VoteInfo{Validator: v.Validator, BlockIdFlag: v.BlockIdFlag})
	}
	proposer := n.validators[int(height)%len(n.validators)]
	var txs [][]byte
	for _, m := range msgs {
		b := proposer.app.tx.NewTxBuilder()
		require.NoError(n.t, b.SetMsgs(m))
		tx, err := proposer.app.tx.TxEncoder()(b.GetTx())
		require.NoError(n.t, err)
		txs = append(txs, tx)
	}
	prepared, err := proposer.app.PrepareProposal(&abci.RequestPrepareProposal{
		Height: height, Time: at(height), Txs: txs, MaxTxBytes: 1 << 20, LocalLastCommit: n.last, ProposerAddress: proposer.address(),
	})
	require.NoError(n.t, err)
	hash := sha256.Sum256(bytes.Join(append(slices.Clone(prepared.Txs), fmt.Append(nil, height)), nil))
	block := &abci.RequestFinalizeBlock{Height: height, Time: at(height), Txs: prepared.Txs, DecidedLastCommit: last, ProposerAddress: proposer.address(), Hash: hash[:]}
	commit := abci.ExtendedCommitInfo{}
	for _, v := range n.validators {
		res, err := v.app.ProcessProposal(&abci.RequestProcessProposal{
			Height: height, Time: block.Time, Txs: block.Txs, ProposedLastCommit: last, ProposerAddress: block.ProposerAddress, Hash: block.Hash,
		})
		require.NoError(n.t, err)
		require.True(n.t, res.IsAccepted())
	}
	for _, v := range n.validators {
		res, err := v.app.ExtendVote(context.Background(), &abci.RequestExtendVote{
			Hash: block.Hash, Height: height, Time: block.Time, Txs: block.Txs, ProposedLastCommit: last, ProposerAddress: block.ProposerAddress,
		})
		require.NoError(n.t, err)
		extension := res.VoteExtension
		if v.mute {
			extension = replaceShares(n.t, extension, nil)
		}
		if v.forge != nil {
			extension = v.forge(height, extension)
		}
		signature, err := v.key.Sign(cmttypes.VoteExtensionSignBytes(chainID, &cmtproto.Vote{Type: cmtproto.PrecommitType, Height: height, Extension: extension}))
		require.NoError(n.t, err)
		for _, o := range n.validators {
			res, err := o.app.VerifyVoteExtension(&abci.RequestVerifyVoteExtension{Hash: block.Hash, ValidatorAddress: v.address(), Height: height, VoteExtension: extension})
			require.NoError(n.t, err)
			require.True(n.t, res.IsAccepted())
		}
		commit.Votes = append(commit.Votes, abci.ExtendedVoteInfo{
			Validator: abci.Validator{Address: v.address(), Power: v.power}, BlockIdFlag: cmtproto.BlockIDFlagCommit, VoteExtension: extension, ExtensionSignature: signature,
		})
	}
	slices.SortFunc(commit.Votes, func(a, b abci.ExtendedVoteInfo) int {
		if a.Validator.Power != b.Validator.Power {
			return int(b.Validator.Power - a.Validator.Power)
		}
		return bytes.Compare(a.Validator.Address, b.Validator.Address)
	})
	var first *abci.ResponseFinalizeBlock
	for _, v := range n.validators {
		res, err := v.app.FinalizeBlock(block)
		require.NoError(n.t, err)
		_, err = v.app.Commit()
		require.NoError(n.t, err)
		if first == nil {
			first = res
		}
		require.Equal(n.t, first, res, "validators disagree at height %d", height)
	}
	n.last, n.height = commit, height
	n.results = first.TxResults[len(first.TxResults)-len(txs):]
}

// ok decides a block in which every message must succeed.
func (n *network) ok(msgs ...sdk.Msg) {
	n.t.Helper()
	n.next(msgs...)
	for _, r := range n.results {
		require.Zero(n.t, r.Code, r.Log)
	}
}

func (n *network) until(height int64) {
	n.t.Helper()
	for n.height < height {
		n.next()
	}
}

func replaceShares(t testing.TB, extension []byte, shares []types.Share) []byte {
	var e voteexttypes.Envelope
	require.NoError(t, e.Unmarshal(extension))
	e.Slots = slices.DeleteFunc(e.Slots, func(s voteexttypes.SlotData) bool { return s.Slot == voteexttypes.SlotRandomness })
	if len(shares) > 0 {
		data, err := (&types.BeaconSlot{Shares: shares}).Marshal()
		require.NoError(t, err)
		e.Slots = append(e.Slots, voteexttypes.SlotData{Slot: voteexttypes.SlotRandomness, Version: types.SlotVersion, Data: data})
	}
	b, err := e.Marshal()
	require.NoError(t, err)
	return b
}

func (v *validator) committed(t testing.TB) sdk.Context {
	ctx, err := v.app.CreateQueryContext(0, false)
	require.NoError(t, err)
	return ctx
}

func (n *network) draw(id string) *types.QueryGetDrawResponse {
	n.t.Helper()
	v := n.validators[0]
	res, err := keeper.NewQueryServerImpl(v.app.random).GetDraw(v.committed(n.t), &types.QueryGetDrawRequest{Draw: id})
	require.NoError(n.t, err)
	return res
}

func (n *network) round(epoch, round uint64) *types.QueryGetRoundResponse {
	n.t.Helper()
	v := n.validators[0]
	res, err := keeper.NewQueryServerImpl(v.app.random).GetRound(v.committed(n.t), &types.QueryGetRoundRequest{Epoch: epoch, Round: round})
	require.NoError(n.t, err)
	return res
}

// proof reads a proof and checks it as an outsider would, with nothing but the
// group public key.
func (n *network) proof(id string, groupKey []byte) types.DrawProof {
	n.t.Helper()
	v := n.validators[0]
	res, err := keeper.NewQueryServerImpl(v.app.random).Proof(v.committed(n.t), &types.QueryProofRequest{Draw: id})
	require.NoError(n.t, err)
	checked, err := res.Proof.Verify(groupKey)
	require.NoError(n.t, err)
	require.Equal(n.t, res.Proof, checked)
	return checked
}

func (n *network) export() types.GenesisState {
	v := n.validators[0]
	g, err := v.app.random.ExportGenesis(v.committed(n.t))
	require.NoError(n.t, err)
	// Through JSON, as in a genesis file.
	var out types.GenesisState
	v.app.cdc.MustUnmarshalJSON(v.app.cdc.MustMarshalJSON(g), &out)
	return out
}

func (n *network) price() pricetypes.PriceState {
	v := n.validators[0]
	_, state, err := v.app.prices.Price(v.committed(n.t).WithBlockTime(at(n.height)), "LUNA")
	require.NoError(n.t, err)
	return state
}
