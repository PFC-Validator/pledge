package main

import (
	"context"
	"fmt"
	"math/rand"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	corestore "cosmossdk.io/core/store"
	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/grpc/cmtservice"
	"github.com/cosmos/cosmos-sdk/codec"
	codectestutil "github.com/cosmos/cosmos-sdk/codec/testutil"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/cosmos/cosmos-sdk/x/auth/ante"
	authcodec "github.com/cosmos/cosmos-sdk/x/auth/codec"
	authkeeper "github.com/cosmos/cosmos-sdk/x/auth/keeper"
	authtx "github.com/cosmos/cosmos-sdk/x/auth/tx"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	consensustypes "github.com/cosmos/cosmos-sdk/x/consensus/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/tap"

	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	agentskeeper "github.com/terra-money/core/v2/x/agents/keeper"
	agents "github.com/terra-money/core/v2/x/agents/types"
	collateralkeeper "github.com/terra-money/core/v2/x/collateral/keeper"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	feeskeeper "github.com/terra-money/core/v2/x/fees/keeper"
	fees "github.com/terra-money/core/v2/x/fees/types"
	intentskeeper "github.com/terra-money/core/v2/x/intents/keeper"
	intents "github.com/terra-money/core/v2/x/intents/types"
	marketkeeper "github.com/terra-money/core/v2/x/marketexecution/keeper"
	market "github.com/terra-money/core/v2/x/marketexecution/types"
	operationalriskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	operationalrisk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policy "github.com/terra-money/core/v2/x/policy/types"
	topicskeeper "github.com/terra-money/core/v2/x/topics/keeper"
	topics "github.com/terra-money/core/v2/x/topics/types"
	"github.com/terra-money/core/v2/x/vaults/vaultstest"
)

const (
	chainID   = "Pledgeway-1"
	venue     = "desk/spot"
	topicID   = "desk/orders"
	orderType = "desk/order"
	quoteType = "desk/quote"
	takeType  = "desk/accept"
	usd       = "utestusd"
	luna      = "utestluna"
	gasDenom  = "uluna"
)

type wallet = vaultstest.Account

var (
	desk    = vaultstest.NewAccount("desk")
	alice   = vaultstest.NewAccount("alice")
	bob     = vaultstest.NewAccount("bob")
	matcher = vaultstest.NewAccount("matcher")
	gov     = vaultstest.NewAccount("gov").Addr
	// Each gateway has two relay accounts.
	relays = []wallet{vaultstest.NewAccount("relay-0"), vaultstest.NewAccount("relay-1"), vaultstest.NewAccount("relay-2"), vaultstest.NewAccount("relay-3")}
)

type poolBank struct{ *vaultstest.Bank }

func (b poolBank) Balance(ctx context.Context, denom string) (sdkmath.LegacyDec, error) {
	return sdkmath.LegacyNewDecFromInt(b.Amount(ctx, authtypes.NewModuleAddress(vaultstest.CommunityPool).String(), denom)), nil
}

// localChain runs the real modules and the SDK's real transaction checks in
// blocks of its own. Consensus, the mempool and the transaction index are
// simulated, so that a test can make them fail.
type localChain struct {
	testing.TB
	app     *baseapp.BaseApp
	cdc     *codec.ProtoCodec
	config  interface{ TxDecoder() sdk.TxDecoder }
	keys    map[string]*storetypes.KVStoreKey
	bank    *vaultstest.Bank
	auth    authkeeper.AccountKeeper
	policy  *policykeeper.Keeper
	agents  *agentskeeper.Keeper
	funds   *collateralkeeper.Keeper
	intents *intentskeeper.Keeper
	topics  *topicskeeper.Keeper
	fees    *feeskeeper.Keeper
	market  *marketkeeper.Keeper
	address string
	server  *grpc.Server

	mu     sync.Mutex
	random *rand.Rand
	height int64
	time   time.Time
	setup  []func(sdk.Context)
	pool   [][]byte
	index  map[string]*txtypes.GetTxResponse
	blocks []made
	next   int
	// perBlock is the most transactions of a block.
	perBlock int
	// lost and unanswered are the odds that a broadcast gets nowhere, and
	// that it arrives but its sender gets an error.
	lost, unanswered float64
	// lag is how many blocks the index is behind.
	lag int64
	// flickers pauses the market inside every block, which no state shows.
	flickers bool
	// down refuses every call, and blind only simulations.
	down, blind bool
	// limits are the consensus parameters of the next block.
	limits cmtproto.BlockParams
}

// paramService and balanceService answer in place of the modules that the chain
// does not have.
type paramService struct {
	consensustypes.UnimplementedQueryServer
	c *localChain
}

// Params answers with the limits that the state after a block sets for the next
// one.
func (s paramService) Params(ctx context.Context, _ *consensustypes.QueryParamsRequest) (*consensustypes.QueryParamsResponse, error) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	limits := s.c.limits
	for _, b := range s.c.blocks {
		if b.height == sdk.UnwrapSDKContext(ctx).BlockHeight()+1 {
			limits = b.limits
		}
	}
	return &consensustypes.QueryParamsResponse{Params: &cmtproto.ConsensusParams{Block: &limits}}, nil
}

type balanceService struct {
	banktypes.UnimplementedQueryServer
	c *localChain
}

func (s balanceService) SpendableBalanceByDenom(ctx context.Context, r *banktypes.QuerySpendableBalanceByDenomRequest) (*banktypes.QuerySpendableBalanceByDenomResponse, error) {
	coin := sdk.NewCoin(r.Denom, s.c.bank.Amount(ctx, r.Address, r.Denom))
	return &banktypes.QuerySpendableBalanceByDenomResponse{Balance: &coin}, nil
}

type made struct {
	height int64
	unix   time.Time
	raw    [][]byte
	txs    []*txtypes.Tx
	codes  []uint32
	limits cmtproto.BlockParams
}

func newChain(t testing.TB) *localChain {
	c := &localChain{TB: t, random: rand.New(rand.NewSource(1)), index: map[string]*txtypes.GetTxResponse{}, perBlock: 1_000, limits: cmtproto.BlockParams{MaxBytes: 4 << 20, MaxGas: 100_000_000}, time: time.Unix(1_800_000_000, 0)}
	registry := codectestutil.CodecOptions{}.NewInterfaceRegistry()
	for _, register := range []func(codectypes.InterfaceRegistry){
		cryptocodec.RegisterInterfaces, authtypes.RegisterInterfaces, intents.RegisterInterfaces, market.RegisterInterfaces, topics.RegisterInterfaces, collateral.RegisterInterfaces, agents.RegisterInterfaces,
	} {
		register(registry)
	}
	c.cdc = codec.NewProtoCodec(registry)
	config := authtx.NewTxConfig(c.cdc, authtx.DefaultSignModes)
	c.config = config
	c.app = baseapp.NewBaseApp("local", log.NewNopLogger(), dbm.NewMemDB(), config.TxDecoder(), baseapp.SetChainID(chainID))
	c.app.SetInterfaceRegistry(registry)
	c.keys = storetypes.NewKVStoreKeys(authtypes.StoreKey, "bank", policy.StoreKey, collateral.StoreKey, operationalrisk.StoreKey, intents.StoreKey, topics.StoreKey, fees.StoreKey, market.StoreKey, agents.StoreKey)
	at := func(name string) corestore.KVStoreService { return runtime.NewKVStoreService(c.keys[name]) }
	c.auth = authkeeper.NewAccountKeeper(c.cdc, at(authtypes.StoreKey), authtypes.ProtoBaseAccount, map[string][]string{authtypes.FeeCollectorName: nil}, authcodec.NewBech32Codec("cosmos"), "cosmos", gov)
	c.bank = vaultstest.NewBank(at("bank"))
	c.policy = policykeeper.NewKeeper(c.cdc, at(policy.StoreKey), gov)
	c.agents = agentskeeper.NewKeeper(c.cdc, at(agents.StoreKey), gov)
	c.funds = collateralkeeper.NewKeeper(c.cdc, at(collateral.StoreKey), c.bank, c.agents.GuardPolicy(c.policy),
		operationalriskkeeper.NewKeeper(c.cdc, at(operationalrisk.StoreKey), c.policy, gov).For(collateral.ModuleName, 1), gov)
	c.intents = intentskeeper.NewKeeper(c.cdc, at(intents.StoreKey), c.policy, gov)
	c.topics = topicskeeper.NewKeeper(c.cdc, at(topics.StoreKey), c.policy, gov)
	c.fees = feeskeeper.NewKeeper(c.cdc, at(fees.StoreKey), c.bank, poolBank{c.bank}, gov)
	c.market = marketkeeper.NewKeeper(c.cdc, at(market.StoreKey), c.bank, c.funds, c.intents, c.policy, c.fees.TradeFees(), gov)
	for name, h := range map[string]expected.IntentHandler{
		expected.HandlerOrder: c.market.OrderHandler(), expected.HandlerQuote: c.market.QuoteHandler(), expected.HandlerAccept: c.market.AcceptHandler(),
	} {
		c.intents.RegisterHandler(name, c.agents.Guard(name, h))
		c.funds.RegisterHandler(name, c.market)
	}
	c.topics.RegisterHandler(expected.HandlerSettleBatch, 1, c.market.CommandHandler())

	c.agents.SetIntents(c.intents)

	c.app.MountKVStores(c.keys)
	agents.RegisterMsgServer(c.app.MsgServiceRouter(), agentskeeper.NewMsgServerImpl(c.agents))
	intents.RegisterMsgServer(c.app.MsgServiceRouter(), intentskeeper.NewMsgServerImpl(c.intents))
	market.RegisterMsgServer(c.app.MsgServiceRouter(), marketkeeper.NewMsgServerImpl(c.market))
	topics.RegisterMsgServer(c.app.MsgServiceRouter(), topicskeeper.NewMsgServerImpl(c.topics))
	intents.RegisterQueryServer(c.app.GRPCQueryRouter(), intentskeeper.NewQueryServerImpl(c.intents))
	market.RegisterQueryServer(c.app.GRPCQueryRouter(), marketkeeper.NewQueryServerImpl(c.market))
	topics.RegisterQueryServer(c.app.GRPCQueryRouter(), topicskeeper.NewQueryServerImpl(c.topics))
	authtypes.RegisterQueryServer(c.app.GRPCQueryRouter(), authkeeper.NewQueryServer(c.auth))
	consensustypes.RegisterQueryServer(c.app.GRPCQueryRouter(), &paramService{c: c})
	banktypes.RegisterQueryServer(c.app.GRPCQueryRouter(), &balanceService{c: c})
	check, err := ante.NewAnteHandler(ante.HandlerOptions{AccountKeeper: c.auth, BankKeeper: c.bank, SignModeHandler: config.SignModeHandler(), SigGasConsumer: ante.DefaultSigVerificationGasConsumer})
	require.NoError(t, err)
	c.app.SetAnteHandler(check)
	c.app.SetInitChainer(func(ctx sdk.Context, _ *abci.RequestInitChain) (*abci.ResponseInitChain, error) {
		c.genesis(ctx)
		return &abci.ResponseInitChain{}, nil
	})
	c.app.SetBeginBlocker(func(ctx sdk.Context) (sdk.BeginBlock, error) {
		for _, f := range c.setup {
			f(ctx)
		}
		c.setup = nil
		c.shut(ctx, true)
		return sdk.BeginBlock{}, nil
	})
	c.app.SetEndBlocker(func(ctx sdk.Context) (sdk.EndBlock, error) {
		c.shut(ctx, false)
		return sdk.EndBlock{}, c.topics.EndBlocker(ctx)
	})
	require.NoError(t, c.app.LoadLatestVersion())
	_, err = c.app.InitChain(&abci.RequestInitChain{ChainId: chainID, Time: c.time, InitialHeight: 1})
	require.NoError(t, err)
	c.block()
	c.block()
	c.serve()
	return c
}

func (c *localChain) shut(ctx sdk.Context, on bool) {
	if c.flickers {
		require.NoError(c, c.market.PauseMarket(ctx, &market.MsgPauseMarket{Owner: desk.Addr, Market: venue, Paused: on}))
	}
}

func (c *localChain) genesis(ctx sdk.Context) {
	require.NoError(c, c.auth.Params.Set(ctx, authtypes.DefaultParams()))
	require.NoError(c, c.policy.InitGenesis(ctx, *policy.DefaultGenesis()))
	require.NoError(c, c.funds.InitGenesis(ctx, *collateral.DefaultGenesis()))
	require.NoError(c, c.intents.InitGenesis(ctx, *intents.DefaultGenesis()))
	require.NoError(c, c.topics.InitGenesis(ctx, *topics.DefaultGenesis()))
	require.NoError(c, c.agents.InitGenesis(ctx, *agents.DefaultGenesis()))
	g := fees.DefaultGenesis()
	g.Params.NoticeBlocks, g.Params.Guardian = 1, vaultstest.NewAccount("wallet").Addr
	require.NoError(c, c.fees.InitGenesis(ctx, *g))
	require.NoError(c, c.market.InitGenesis(ctx, *market.DefaultGenesis()))
	for _, a := range append([]wallet{desk, alice, bob, matcher}, relays...) {
		address, err := sdk.AccAddressFromBech32(a.Addr)
		require.NoError(c, err)
		c.auth.SetAccount(ctx, c.auth.NewAccountWithAddress(ctx, address))
		c.bank.Give(ctx, a.Addr, sdk.NewInt64Coin(gasDenom, 1_000_000_000_000))
	}
	for name, a := range map[string]wallet{"desk": desk, "alice": alice, "bob": bob} {
		_, err := policykeeper.NewMsgServerImpl(c.policy).CreateNamespace(ctx, &policy.MsgCreateNamespace{Owner: a.Addr, Name: name})
		require.NoError(c, err)
		if name == "desk" {
			continue
		}
		require.NoError(c, c.funds.CreateVault(ctx, &collateral.MsgCreateVault{
			Owner: a.Addr, Id: name + "/funds", Denoms: []string{luna, usd}, Backend: collateral.Backend_BACKEND_ESCROW,
			Handlers: []string{expected.HandlerAccept, expected.HandlerOrder, expected.HandlerQuote},
		}))
		for _, denom := range []string{luna, usd} {
			coin := sdk.NewInt64Coin(denom, 1_000_000_000_000)
			c.bank.Give(ctx, a.Addr, coin)
			_, err := c.funds.Deposit(ctx, &collateral.MsgDeposit{Depositor: a.Addr, OperationId: "fund-" + denom, Vault: name + "/funds", Amount: coin})
			require.NoError(c, err)
		}
	}
	for name, handler := range map[string]string{orderType: expected.HandlerOrder, quoteType: expected.HandlerQuote, takeType: expected.HandlerAccept} {
		rule := intents.FillRule_FILL_RULE_EXACT
		if name == orderType {
			rule = intents.FillRule_FILL_RULE_PARTIAL
		}
		_, err := c.intents.RegisterType(ctx, &intents.MsgRegisterType{Publisher: desk.Addr, Name: name, Version: 1, Schema: name, Handler: handler, FillRule: rule})
		require.NoError(c, err)
	}
	_, err := marketkeeper.NewMsgServerImpl(c.market).CreateMarket(ctx, &market.MsgCreateMarket{
		Owner: desk.Addr, Id: venue, BaseDenom: luna, QuoteDenom: usd, Lot: sdkmath.NewInt(1_000), Tick: sdkmath.NewInt(10), MinLots: 1, BatchBlocks: 1,
	})
	require.NoError(c, err)
	var publishers []string
	for _, r := range relays {
		publishers = append(publishers, r.Addr)
	}
	_, err = topicskeeper.NewMsgServerImpl(c.topics).CreateTopic(ctx, &topics.MsgCreateTopic{Owner: desk.Addr, Topic: topics.Topic{
		Id: topicID, Visibility: topics.Visibility_VISIBILITY_PUBLIC, Publishers: publishers, Executors: publishers, Handlers: []string{expected.HandlerSettleBatch}, Archive: "archive.example",
	}})
	require.NoError(c, err)
}

// block commits what waits in the pool, up to the limit.
func (c *localChain) block() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.height++
	c.time = c.time.Add(time.Second)
	n := min(len(c.pool), c.perBlock)
	txs := c.pool[:n]
	res, err := c.app.FinalizeBlock(&abci.RequestFinalizeBlock{Height: c.height, Time: c.time, Txs: txs, Hash: pledgeway.Hash([]byte(fmt.Sprint(c.height)))})
	require.NoError(c, err)
	_, err = c.app.Commit()
	require.NoError(c, err)
	// CometBFT checks what is left after each block.
	var rest [][]byte
	for _, tx := range c.pool[n:] {
		again, err := c.app.CheckTx(&abci.RequestCheckTx{Tx: tx, Type: abci.CheckTxType_Recheck})
		require.NoError(c, err)
		if again.Code == 0 {
			rest = append(rest, tx)
		}
	}
	c.pool = rest
	b := made{height: c.height, unix: c.time, raw: txs, limits: c.limits}
	for i, raw := range txs {
		decoded, err := c.config.TxDecoder()(raw)
		require.NoError(c, err)
		tx := decoded.(interface{ GetProtoTx() *txtypes.Tx }).GetProtoTx()
		r := res.TxResults[i]
		c.index[hashOf(raw)] = &txtypes.GetTxResponse{Tx: tx, TxResponse: &sdk.TxResponse{Height: c.height, Timestamp: c.time.UTC().Format(time.RFC3339), TxHash: hashOf(raw), Code: r.Code, Codespace: r.Codespace, RawLog: r.Log}}
		b.txs, b.codes = append(b.txs, tx), append(b.codes, r.Code)
	}
	c.blocks = append(c.blocks, b)
}

// run makes blocks until the returned function is called.
func (c *localChain) run(every time.Duration) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	var done sync.WaitGroup
	done.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(every):
				c.block()
			}
		}
	})
	return func() { cancel(); done.Wait() }
}

func (c *localChain) with(change func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	change()
}

// inBlock runs f in a block of its own.
func (c *localChain) inBlock(f func(sdk.Context)) {
	c.with(func() { c.setup = append(c.setup, f) })
	c.block()
}

// read runs f on the committed state.
func (c *localChain) read(f func(sdk.Context)) {
	ctx, err := c.app.CreateQueryContext(0, false)
	require.NoError(c, err)
	f(ctx)
}

var errDown = status.Error(codes.Unavailable, "the node is down")

type txService struct {
	txtypes.UnimplementedServiceServer
	c *localChain
}

func (s txService) BroadcastTx(_ context.Context, r *txtypes.BroadcastTxRequest) (*txtypes.BroadcastTxResponse, error) {
	c := s.c
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.random.Float64() < c.lost {
		return nil, status.Error(codes.DeadlineExceeded, "lost")
	}
	out := &sdk.TxResponse{TxHash: hashOf(r.TxBytes)}
	for _, tx := range c.pool {
		if string(tx) == string(r.TxBytes) {
			out.Codespace, out.Code = "sdk", 19
			return &txtypes.BroadcastTxResponse{TxResponse: out}, nil
		}
	}
	res, err := c.app.CheckTx(&abci.RequestCheckTx{Tx: r.TxBytes, Type: abci.CheckTxType_New})
	if err != nil {
		return nil, err
	}
	out.Code, out.Codespace, out.RawLog = res.Code, res.Codespace, res.Log
	if res.Code == 0 {
		c.pool = append(c.pool, r.TxBytes)
	}
	if c.random.Float64() < c.unanswered {
		return nil, status.Error(codes.DeadlineExceeded, "no answer")
	}
	return &txtypes.BroadcastTxResponse{TxResponse: out}, nil
}

// Simulate answers as the SDK's service does.
func (s txService) Simulate(_ context.Context, r *txtypes.SimulateRequest) (*txtypes.SimulateResponse, error) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	if s.c.blind {
		return nil, errDown
	}
	gas, res, err := s.c.app.Simulate(r.TxBytes)
	if err != nil {
		return nil, status.Errorf(codes.Unknown, "%v with gas used: '%d'", err, gas.GasUsed)
	}
	return &txtypes.SimulateResponse{GasInfo: &gas, Result: res}, nil
}

func (s txService) GetTx(_ context.Context, r *txtypes.GetTxRequest) (*txtypes.GetTxResponse, error) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	res, ok := s.c.index[strings.ToUpper(r.Hash)]
	if !ok || res.TxResponse.Height > s.c.height-s.c.lag {
		return nil, status.Error(codes.NotFound, "tx not found: "+r.Hash)
	}
	return res, nil
}

type blockService struct {
	cmtservice.UnimplementedServiceServer
	c *localChain
}

func (s blockService) GetLatestBlock(context.Context, *cmtservice.GetLatestBlockRequest) (*cmtservice.GetLatestBlockResponse, error) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	return &cmtservice.GetLatestBlockResponse{SdkBlock: &cmtservice.Block{Header: cmtservice.Header{ChainID: chainID, Height: s.c.height, Time: s.c.time}}}, nil
}

func (s blockService) GetBlockByHeight(_ context.Context, r *cmtservice.GetBlockByHeightRequest) (*cmtservice.GetBlockByHeightResponse, error) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	for _, b := range s.c.blocks {
		if b.height == r.Height {
			return &cmtservice.GetBlockByHeightResponse{SdkBlock: &cmtservice.Block{Header: cmtservice.Header{ChainID: chainID, Height: b.height, Time: b.unix, ProposerAddress: fmt.Sprint("validator-", b.height%3)}, Data: cmtproto.Data{Txs: b.raw}}}, nil
		}
	}
	return nil, status.Error(codes.InvalidArgument, "no such block")
}

func (c *localChain) serve() {
	refuse := func(ctx context.Context, _ *tap.Info) (context.Context, error) {
		c.mu.Lock()
		down := c.down
		c.mu.Unlock()
		if down {
			return nil, errDown
		}
		return ctx, nil
	}
	c.server = grpc.NewServer(grpc.ForceServerCodec(c.cdc.GRPCCodec()), grpc.InTapHandle(refuse))
	c.app.RegisterGRPCServer(c.server)
	txtypes.RegisterServiceServer(c.server, &txService{c: c})
	cmtservice.RegisterServiceServer(c.server, &blockService{c: c})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(c, err)
	c.address = l.Addr().String()
	go func() { _ = c.server.Serve(l) }()
	c.Cleanup(c.server.Stop)
}

// node is a connection that a test uses beside the gateway's.
func (c *localChain) node() *node {
	conn, err := dial(c.address, transport(false))
	require.NoError(c, err)
	c.Cleanup(func() { _ = conn.Close() })
	return newNode(conn, chainID)
}

func nameOf(a wallet) string {
	if a.Addr == alice.Addr {
		return "alice"
	}
	return "bob"
}

func encodeRequest(t testing.TB, q entry.Request) []byte {
	b, err := q.Marshal()
	require.NoError(t, err)
	return b
}

func sign(t testing.TB, a wallet, b []byte) []byte {
	s, err := a.Key.Sign(b)
	require.NoError(t, err)
	return s
}

// order is one that a test wants to place.
type order struct {
	who   wallet
	side  market.Side
	lots  uint64
	price uint64
	// until is the deadline's height.
	until int64
}

func (c *localChain) id(prefix string) string {
	c.next++
	return fmt.Sprintf("%s-%d", prefix, c.next)
}

// orders reserves funds for orders in one block, and returns the signed
// requests.
func (c *localChain) orders(want ...order) (out [][]byte) {
	c.inBlock(func(ctx sdk.Context) {
		query := marketkeeper.NewQueryServerImpl(c.market)
		fee, err := query.Fee(ctx, &market.QueryFeeRequest{Market: venue})
		require.NoError(c, err)
		m, err := query.Market(ctx, &market.QueryMarketRequest{Id: venue})
		require.NoError(c, err)
		for _, o := range want {
			p := market.OrderPayload{Market: venue, Side: o.side, Lots: o.lots, Price: o.price, Beneficiary: o.who.Addr, Vault: nameOf(o.who) + "/funds", Fee: fee.Fee}
			most, err := p.MaxDebit(m.Market)
			require.NoError(c, err)
			p.Reservation = c.reserve(ctx, o.who, expected.HandlerOrder, most)
			out = append(out, c.place(o.who, orderType, most, o.until, &p))
		}
	})
	return out
}

// reserve sets funds aside for one intent.
func (c *localChain) reserve(ctx sdk.Context, who wallet, handler string, amount sdk.Coin) string {
	id := nameOf(who) + "/" + c.id("r")
	require.NoError(c, c.funds.Reserve(ctx, &collateral.MsgReserve{
		Signer: who.Addr, Id: id, Vault: nameOf(who) + "/funds", Amount: amount, Beneficiary: market.ClearingAddress().String(),
		Purpose: "trade", Handler: handler, Expires: pledgeway.Deadline{Height: 1_000_000_000}, AllowPartial: handler == expected.HandlerOrder,
	}))
	return id
}

// quote signs a quote of bob and alice's acceptance of it.
func (c *localChain) quote() (quote, accept []byte) {
	c.inBlock(func(ctx sdk.Context) {
		fee, err := marketkeeper.NewQueryServerImpl(c.market).Fee(ctx, &market.QueryFeeRequest{})
		require.NoError(c, err)
		input, output := sdk.NewInt64Coin(luna, 1_000_000), sdk.NewInt64Coin(usd, 25_000)
		q := market.QuotePayload{Input: input, Beneficiary: bob.Addr, Vault: "bob/funds", Reservation: c.reserve(ctx, bob, expected.HandlerQuote, output)}
		quote = c.place(bob, quoteType, output, 0, &q)
		var placed entry.Request
		require.NoError(c, placed.Unmarshal(quote))
		a := market.AcceptPayload{
			Quote: intentID(c, placed.Place.Doc), Input: input, OutputDenom: usd, MinOutput: output.Amount, Beneficiary: alice.Addr, Fee: fee.Fee,
			Vault: "alice/funds", Reservation: c.reserve(ctx, alice, expected.HandlerAccept, input),
		}
		accept = c.place(alice, takeType, input, 0, &a)
	})
	return quote, accept
}

func intentID(t testing.TB, doc intents.IntentDoc) string {
	_, id, err := doc.SigningBytes()
	require.NoError(t, err)
	return id
}

// place signs an intent.
func (c *localChain) place(who wallet, name string, spend sdk.Coin, until int64, payload pledgeway.Marshaler) []byte {
	b, err := payload.Marshal()
	require.NoError(c, err)
	if until == 0 {
		until = 1_000_000
	}
	doc := intents.IntentDoc{
		ChainId: chainID, Type: name, TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte(name)), Principal: who.Addr, Nonce: c.id("n"),
		Deadline: pledgeway.Deadline{Height: until}, Denom: spend.Denom, Quantity: spend.Amount, Payload: b,
	}
	return signOrder(c, who, doc)
}

func signOrder(t testing.TB, who wallet, doc intents.IntentDoc) []byte {
	signed, _, err := doc.SigningBytes()
	require.NoError(t, err)
	return encodeRequest(t, entry.Request{Place: &entry.Place{Doc: doc, PublicKey: who.Key.PubKey().Bytes(), Signature: sign(t, who, signed)}})
}

// cancel signs the principal's own transaction.
func (c *localChain) cancel(who wallet, orderID string, sequence uint64, timeout int64) []byte {
	var number uint64
	c.read(func(ctx sdk.Context) {
		address, err := sdk.AccAddressFromBech32(who.Addr)
		require.NoError(c, err)
		number = c.auth.GetAccount(ctx, address).GetAccountNumber()
	})
	tx, err := (&node{chainID: chainID}).build(envelope{
		key: who.Key, account: account{number: number, sequence: sequence}, gas: 1_000_000, fee: sdk.NewCoins(sdk.NewInt64Coin(gasDenom, 15_000)), timeout: timeout,
		messages: []sdk.Msg{&market.MsgCancelOrder{Principal: who.Addr, OrderId: orderID}},
	})
	require.NoError(c, err)
	return encodeRequest(c, entry.Request{Cancel: &entry.Cancel{Tx: tx, AccountNumber: number}})
}

func (c *localChain) settle(who wallet, id string, until int64) []byte {
	var preview *market.QueryPreviewResponse
	c.read(func(ctx sdk.Context) {
		var err error
		preview, err = marketkeeper.NewQueryServerImpl(c.market).Preview(ctx, &market.QueryPreviewRequest{Market: venue})
		require.NoError(c, err)
	})
	return signSettle(c, who, entry.SettleTerms{
		Version: entry.SettleVersion, ChainId: chainID, Market: venue, Signer: who.Addr, Id: id, Deadline: pledgeway.Deadline{Height: until}, Number: preview.Result.Number, Digest: preview.Digest,
	})
}

func signSettle(t testing.TB, who wallet, terms entry.SettleTerms) []byte {
	b, err := terms.SigningBytes()
	require.NoError(t, err)
	return encodeRequest(t, entry.Request{Settle: &entry.Settle{Terms: terms, PublicKey: who.Key.PubKey().Bytes(), Signature: sign(t, who, b)}})
}

func (c *localChain) intent(id string) (i intents.Intent, has bool) {
	c.read(func(ctx sdk.Context) {
		var err error
		i, err = c.intents.GetIntent(ctx, id)
		has = err == nil
	})
	return i, has
}

// sent lists the messages of a type from successful transactions, with their
// heights, in the order in which they were committed.
func sent[M proto.Message](c *localChain) (out []M, heights []int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, b := range c.blocks {
		for i, tx := range b.txs {
			if b.codes[i] != 0 {
				continue
			}
			for _, any := range tx.Body.Messages {
				if m, ok := any.GetCachedValue().(M); ok {
					out, heights = append(out, m), append(heights, b.height)
				}
			}
		}
	}
	return out, heights
}
