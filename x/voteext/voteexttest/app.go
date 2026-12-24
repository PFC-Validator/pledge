// Package voteexttest runs several validators in one process, for tests of
// the modules that use vote extensions.
package voteexttest

import (
	"context"
	"encoding/json"
	"testing"

	"cosmossdk.io/log/v2"
	abci "github.com/cometbft/cometbft/abci/types"
	cryptoenc "github.com/cometbft/cometbft/crypto/encoding"
	cmtcrypto "github.com/cometbft/cometbft/proto/tendermint/crypto"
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

	listkeeper "github.com/terra-money/core/v2/x/listoracle/keeper"
	listtypes "github.com/terra-money/core/v2/x/listoracle/types"
	pricekeeper "github.com/terra-money/core/v2/x/priceoracle/keeper"
	pricetypes "github.com/terra-money/core/v2/x/priceoracle/types"
	"github.com/terra-money/core/v2/x/voteext/keeper"
	"github.com/terra-money/core/v2/x/voteext/types"
)

// ChainID is the test chain's ID.
const ChainID = "Pledgeway-voteext-test"

// Authority signs the configuration messages.
var Authority = sdk.AccAddress("authority___________").String()

// Genesis is the state the test application starts with.
type Genesis struct {
	Prices json.RawMessage `json:"prices"`
	Lists  json.RawMessage `json:"lists"`
}

// App is an application with only the vote-extension modules, wired as the
// real one should be.
type App struct {
	*baseapp.BaseApp
	Codec    codec.Codec
	TxConfig client.TxConfig
	VoteExt  *keeper.Keeper
	Prices   *pricekeeper.Keeper
	Lists    *listkeeper.Keeper
	Keys     Keys
	// Updates are the validator updates to return at the end of a height.
	Updates map[int64][]abci.ValidatorUpdate
}

// Keys knows validators' consensus keys by address, like x/staking.
type Keys map[string]cmtcrypto.PublicKey

func (s Keys) GetPubKeyByConsAddr(_ context.Context, a sdk.ConsAddress) (cmtcrypto.PublicKey, error) {
	key, ok := s[string(a)]
	if !ok {
		return key, sdk.ErrEmptyHexAddress
	}
	return key, nil
}

// NewApp builds an application over a database. slots are added to those of
// the price and list modules.
func NewApp(t testing.TB, db dbm.DB, validators []*cmttypes.Validator, slots ...types.Slot) *App {
	registry, err := codectypes.NewInterfaceRegistryWithOptions(codectypes.InterfaceRegistryOptions{
		ProtoFiles: proto.HybridResolver,
		SigningOptions: signing.Options{
			AddressCodec:          address.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix()),
			ValidatorAddressCodec: address.NewBech32Codec(sdk.GetConfig().GetBech32ValidatorAddrPrefix()),
		},
	})
	require.NoError(t, err)
	pricetypes.RegisterInterfaces(registry)
	listtypes.RegisterInterfaces(registry)
	cdc := codec.NewProtoCodec(registry)
	txConfig := authtx.NewTxConfig(cdc, authtx.DefaultSignModes)

	keys := Keys{}
	for _, v := range validators {
		key, err := cryptoenc.PubKeyToProto(v.PubKey)
		require.NoError(t, err)
		keys[string(v.Address)] = key
	}
	stores := storetypes.NewKVStoreKeys(consensustypes.StoreKey, types.StoreKey, pricetypes.StoreKey, listtypes.StoreKey)
	params := consensuskeeper.NewKeeper(cdc, runtime.NewKVStoreService(stores[consensustypes.StoreKey]), Authority, runtime.EventService{})
	a := &App{
		BaseApp:  baseapp.NewBaseApp("voteext", log.NewNopLogger(), db, txConfig.TxDecoder(), baseapp.SetOptimisticExecution(), baseapp.SetChainID(ChainID)),
		Codec:    cdc,
		TxConfig: txConfig,
		VoteExt:  keeper.NewKeeper(cdc, runtime.NewKVStoreService(stores[types.StoreKey]), keys),
		Prices:   pricekeeper.NewKeeper(cdc, runtime.NewKVStoreService(stores[pricetypes.StoreKey]), Authority),
		Lists:    listkeeper.NewKeeper(cdc, runtime.NewKVStoreService(stores[listtypes.StoreKey]), Authority),
		Keys:     keys,
		Updates:  map[int64][]abci.ValidatorUpdate{},
	}
	a.SetInterfaceRegistry(registry)
	a.SetTxEncoder(txConfig.TxEncoder())
	a.SetParamStore(params.ParamsStore)
	a.MountKVStores(stores)
	pricetypes.RegisterMsgServer(a.MsgServiceRouter(), pricekeeper.NewMsgServerImpl(a.Prices))
	listtypes.RegisterMsgServer(a.MsgServiceRouter(), listkeeper.NewMsgServerImpl(a.Lists))
	types.RegisterQueryServer(a.GRPCQueryRouter(), keeper.NewQueryServerImpl(a.VoteExt))

	a.VoteExt.RegisterSlot(a.Prices.Slot())
	a.VoteExt.RegisterSlot(a.Lists.Slot())
	for _, s := range slots {
		a.VoteExt.RegisterSlot(s)
	}
	proposals := baseapp.NewDefaultProposalHandler(a.Mempool(), a.BaseApp)
	a.SetPrepareProposal(a.VoteExt.PrepareProposalHandler(proposals.PrepareProposalHandler()))
	a.SetProcessProposal(a.VoteExt.ProcessProposalHandler(proposals.ProcessProposalHandler()))
	a.SetExtendVoteHandler(a.VoteExt.ExtendVoteHandler())
	a.SetVerifyVoteExtensionHandler(a.VoteExt.VerifyVoteExtensionHandler())
	a.SetPreBlocker(a.VoteExt.PreBlocker(func(sdk.Context, *abci.RequestFinalizeBlock) (*sdk.ResponsePreBlock, error) {
		return &sdk.ResponsePreBlock{}, nil
	}))
	a.SetEndBlocker(func(ctx sdk.Context) (sdk.EndBlock, error) {
		return sdk.EndBlock{ValidatorUpdates: a.Updates[ctx.BlockHeight()]}, nil
	})
	a.SetInitChainer(a.initChainer)
	require.NoError(t, a.LoadLatestVersion())
	return a
}

func (a *App) initChainer(ctx sdk.Context, req *abci.RequestInitChain) (*abci.ResponseInitChain, error) {
	var g Genesis
	if err := json.Unmarshal(req.AppStateBytes, &g); err != nil {
		return nil, err
	}
	prices, lists := *pricetypes.DefaultGenesis(), *listtypes.DefaultGenesis()
	if g.Prices != nil {
		if err := a.Codec.UnmarshalJSON(g.Prices, &prices); err != nil {
			return nil, err
		}
	}
	if g.Lists != nil {
		if err := a.Codec.UnmarshalJSON(g.Lists, &lists); err != nil {
			return nil, err
		}
	}
	if err := a.VoteExt.InitGenesis(ctx, *types.DefaultGenesis()); err != nil {
		return nil, err
	}
	if err := a.Prices.InitGenesis(ctx, prices); err != nil {
		return nil, err
	}
	return &abci.ResponseInitChain{Validators: req.Validators}, a.Lists.InitGenesis(ctx, lists)
}

// Tx encodes an unsigned transaction. The test application checks no
// signatures.
func (a *App) Tx(t testing.TB, msgs ...sdk.Msg) []byte {
	b := a.TxConfig.NewTxBuilder()
	require.NoError(t, b.SetMsgs(msgs...))
	tx, err := a.TxConfig.TxEncoder()(b.GetTx())
	require.NoError(t, err)
	return tx
}

// Committed returns a context over the last committed state.
func (a *App) Committed(t testing.TB) sdk.Context {
	ctx, err := a.CreateQueryContext(0, false)
	require.NoError(t, err)
	return ctx
}
