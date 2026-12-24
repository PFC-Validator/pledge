package keeper_test

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authcodec "github.com/cosmos/cosmos-sdk/x/auth/codec"
	authkeeper "github.com/cosmos/cosmos-sdk/x/auth/keeper"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	bankkeeper "github.com/cosmos/cosmos-sdk/x/bank/keeper"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/dispatch/keeper"
	"github.com/terra-money/core/v2/x/dispatch/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
	topicskeeper "github.com/terra-money/core/v2/x/topics/keeper"
	topicstypes "github.com/terra-money/core/v2/x/topics/types"
)

// Compiled contracts that the repository or its dependencies already carry.
const (
	// counter keeps one count for each sender. The first increment of a sender
	// makes it 0 and each later one adds 1.
	counterWasm = "../../../integration-tests/src/contracts/counter.wasm"
	// reflect sends whatever messages its owner gives it.
	reflectWasm = "../../feeshare/keeper/testdata/reflect.wasm"
	// cyberpunk misbehaves on request.
	cyberpunkWasm = "../../../.deps/wasmd/x/wasm/keeper/testdata/cyberpunk.wasm"
	// origin is written by hand for these tests. See origin.wat.
	originWasm = "testdata/origin.wasm"

	chainID   = "Pledgeway-1"
	authority = "gov"
	queue     = "acme/calls"
	journal   = "acme/journal"
	schema    = "note/1"
	minter    = "minter"
	gasLimit  = 400_000
)

func account(name string) sdk.AccAddress { return pledgeway.Hash([]byte(name))[:20] }

var (
	owner    = account("owner").String()
	alice    = account("alice").String()
	worker   = account("worker").String()
	stranger = account("stranger").String()
)

// fixture runs the real wasm VM, the real queue and the real policy.
type fixture struct {
	*testing.T
	ctx       sdk.Context
	wasm      *wasmkeeper.Keeper
	contracts wasmtypes.ContractOpsKeeper
	bank      bankkeeper.BaseKeeper
	k         *keeper.Keeper
	topics    *topicskeeper.Keeper
	policy    *policykeeper.Keeper
	msg       types.MsgServer
	query     types.QueryServer
	queueMsg  topicstypes.MsgServer
	queueGet  topicstypes.QueryServer
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	keys := storetypes.NewKVStoreKeys(authtypes.StoreKey, banktypes.StoreKey, wasmtypes.StoreKey, policytypes.StoreKey, topicstypes.StoreKey, types.StoreKey)
	ctx := testutil.DefaultContextWithKeys(keys, storetypes.NewTransientStoreKeys("transient"), nil)
	encoding := wasmkeeper.MakeEncodingConfig(t)
	cdc := encoding.Codec
	types.RegisterInterfaces(encoding.InterfaceRegistry)
	topicstypes.RegisterInterfaces(encoding.InterfaceRegistry)
	router := baseapp.NewMsgServiceRouter()
	router.SetInterfaceRegistry(encoding.InterfaceRegistry)

	bech := authcodec.NewBech32Codec(sdk.Bech32MainPrefix)
	accounts := authkeeper.NewAccountKeeper(cdc, runtime.NewKVStoreService(keys[authtypes.StoreKey]), authtypes.ProtoBaseAccount,
		map[string][]string{minter: {authtypes.Minter}}, bech, sdk.Bech32MainPrefix, account(authority).String())
	bank := bankkeeper.NewBaseKeeper(cdc, runtime.NewKVStoreService(keys[banktypes.StoreKey]), accounts, nil, account(authority).String(), log.NewNopLogger())
	wasm := wasmkeeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[wasmtypes.StoreKey]), accounts, bank, nil, nil, nil, nil, nil, nil,
		router, baseapp.NewGRPCQueryRouter(), t.TempDir(), wasmtypes.DefaultNodeConfig(), wasmtypes.VMConfig{}, wasmkeeper.BuiltInCapabilities(),
		account(authority).String(), wasmkeeper.WithMessageHandlerDecorator(keeper.GuardMessenger))

	f := &fixture{
		T: t, wasm: &wasm, contracts: wasmkeeper.NewDefaultPermissionKeeper(&wasm), bank: bank,
		ctx: wasmtypes.WithTXCounter(ctx, 0).WithChainID(chainID).WithBlockHeight(10).WithBlockTime(time.Unix(1_000, 0).UTC()).WithTxBytes([]byte("tx")),
	}
	require.NoError(t, accounts.Params.Set(f.ctx, authtypes.DefaultParams()))
	require.NoError(t, bank.SetParams(f.ctx, banktypes.DefaultParams()))
	require.NoError(t, wasm.SetParams(f.ctx, wasmtypes.DefaultParams()))
	f.policy = policykeeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[policytypes.StoreKey]), authority)
	f.topics = topicskeeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[topicstypes.StoreKey]), f.policy, authority)
	f.k = keeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[types.StoreKey]), f.policy, keeper.Topics(f.topics), authority)
	f.k.EnableWasm(&wasm, router)
	f.k.RegisterNative("pledge", keeper.MessageHandler(router, cdc, map[string]string{"publish": "/pledge.topics.v1.MsgPublishEvent"}))
	f.topics.RegisterHandler(types.HandlerCall, types.HandlerVersion, f.k.CallHandler())
	f.topics.RegisterHandler(types.HandlerReply, types.HandlerVersion, f.k.ReplyHandler())
	f.msg, f.query = keeper.NewMsgServerImpl(f.k), keeper.NewQueryServerImpl(f.k)
	f.queueMsg, f.queueGet = topicskeeper.NewMsgServerImpl(f.topics), topicskeeper.NewQueryServerImpl(f.topics)
	types.RegisterMsgServer(router, f.msg)
	topicstypes.RegisterMsgServer(router, f.queueMsg)
	banktypes.RegisterMsgServer(router, bankkeeper.NewMsgServerImpl(bank))
	wasmtypes.RegisterMsgServer(router, wasmkeeper.NewMsgServerImpl(&wasm))

	require.NoError(t, f.policy.InitGenesis(f.ctx, *policytypes.DefaultGenesis()))
	require.NoError(t, f.topics.InitGenesis(f.ctx, *topicstypes.DefaultGenesis()))
	require.NoError(t, f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	_, err := policykeeper.NewMsgServerImpl(f.policy).CreateNamespace(f.ctx, &policytypes.MsgCreateNamespace{Owner: owner, Name: "acme"})
	require.NoError(t, err)
	return f
}

// tx runs do as a transaction: an error leaves no writes.
func (f *fixture) tx(do func(ctx sdk.Context) error) error {
	ctx, write := f.ctx.WithGasMeter(storetypes.NewGasMeter(20_000_000)).CacheContext()
	if err := do(ctx); err != nil {
		return err
	}
	write()
	return nil
}

// deploy stores and starts a contract whose admin is its creator.
func (f *fixture) deploy(file, creator string, init any) string {
	f.Helper()
	code, err := os.ReadFile(file)
	require.NoError(f, err)
	by := sdk.MustAccAddressFromBech32(creator)
	id, _, err := f.contracts.Create(f.ctx, by, code, nil)
	require.NoError(f, err)
	address, _, err := f.contracts.Instantiate(f.ctx, id, by, by, encode(init), "test", nil)
	require.NoError(f, err)
	return address.String()
}

func encode(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func (f *fixture) deployCounter() string {
	return f.deploy(counterWasm, owner, map[string]int{"count": 0})
}

func (f *fixture) deployOrigin() string {
	return f.deploy(originWasm, owner, json.RawMessage(fmt.Sprintf(`{"sender":"%s","funds":[]}`, types.Replier())))
}

// execute has an account call a contract.
func (f *fixture) execute(contract, sender string, msg any) error {
	return f.tx(func(ctx sdk.Context) error {
		_, err := f.contracts.Execute(ctx, sdk.MustAccAddressFromBech32(contract), sdk.MustAccAddressFromBech32(sender), encode(msg), nil)
		return err
	})
}

type object = map[string]any

func anyMsg(kind string, m proto.Message) object {
	b, err := proto.Marshal(m)
	if err != nil {
		panic(err)
	}
	return object{kind: object{"type_url": "/" + proto.MessageName(m), "value": b}}
}

// emit makes the origin contract send a message.
func (f *fixture) emit(contract string, m proto.Message) error {
	return f.execute(contract, stranger, object{"send": anyMsg("any", m)})
}

// count returns the counter's number for a sender, or -1 before the first.
func (f *fixture) count(counter, sender string) int {
	f.Helper()
	raw, err := f.wasm.QuerySmart(f.ctx, sdk.MustAccAddressFromBech32(counter), encode(object{"get_count": object{"addr": sender}}))
	if err != nil {
		return -1
	}
	var res struct{ Count int }
	require.NoError(f, json.Unmarshal(raw, &res))
	return res.Count
}

func (f *fixture) raw(contract, key string) string {
	return string(f.wasm.QueryRaw(f.ctx, sdk.MustAccAddressFromBech32(contract), []byte(key)))
}

// openTopic creates a topic that only worker executes.
func (f *fixture) openTopic(id string, publishers ...string) {
	f.Helper()
	_, err := f.queueMsg.CreateTopic(f.ctx, &topicstypes.MsgCreateTopic{Owner: owner, Topic: topicstypes.Topic{
		Id: id, Visibility: topicstypes.Visibility_VISIBILITY_PUBLIC, Publishers: publishers, Executors: []string{worker},
		Schemas: []string{schema}, Handlers: []string{types.HandlerCall, types.HandlerReply},
	}})
	require.NoError(f, err)
}

func (f *fixture) register(b types.Binding) types.BindingState {
	f.Helper()
	b.ChainId = chainID
	res, err := f.msg.RegisterBinding(f.ctx, &types.MsgRegisterBinding{Owner: owner, Binding: b})
	require.NoError(f, err)
	return res.State
}

func contractBinding(id, address, iface string, methods ...string) types.Binding {
	return types.Binding{
		Id: id, Runtime: types.Runtime_RUNTIME_WASM, Address: address, Interface: iface, Methods: methods, Topic: queue,
		MaxArgsBytes: 4_096, MaxResultBytes: 1_024, MaxGas: 1_000_000,
	}
}

func accountBinding(id, address string) types.Binding {
	return types.Binding{Id: id, Runtime: types.Runtime_RUNTIME_NATIVE, Address: address, Interface: "account/1"}
}

func nativeBinding() types.Binding {
	return types.Binding{
		Id: "acme/pledge", Runtime: types.Runtime_RUNTIME_NATIVE, Handler: "pledge", Interface: "pledge/1", Methods: []string{"publish"}, Topic: queue,
		MaxArgsBytes: 4_096, MaxResultBytes: 1_024, MaxGas: 1_000_000,
	}
}

// send and run fail the test on an error.
func (f *fixture) send(m *types.MsgSendCall) types.MsgSendCallResponse {
	f.Helper()
	var res *types.MsgSendCallResponse
	require.NoError(f, f.tx(func(ctx sdk.Context) (err error) { res, err = f.msg.SendCall(ctx, m); return err }))
	return *res
}

func (f *fixture) run(command string) topicstypes.Command {
	f.Helper()
	var res *topicstypes.MsgExecuteResponse
	require.NoError(f, f.tx(func(ctx sdk.Context) (err error) {
		res, err = f.queueMsg.Execute(ctx, &topicstypes.MsgExecute{Executor: worker, Topic: queue, CommandId: command})
		return err
	}))
	return res.Command
}

func (f *fixture) call(id string) types.Call {
	f.Helper()
	res, err := f.query.Call(f.ctx, &types.QueryCallRequest{Id: id})
	require.NoError(f, err)
	return res.Call
}

// only returns the single call that a binding sent.
func (f *fixture) only(origin string) types.Call {
	f.Helper()
	res, err := f.query.Calls(f.ctx, &types.QueryCallsRequest{Origin: origin})
	require.NoError(f, err)
	require.Len(f, res.Calls, 1)
	return res.Calls[0]
}

func (f *fixture) command(id string) topicstypes.Command {
	f.Helper()
	res, err := f.queueGet.Command(f.ctx, &topicstypes.QueryCommandRequest{Topic: queue, CommandId: id})
	require.NoError(f, err)
	return res.Command
}

func (f *fixture) blocks(n int64) { f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + n) }

func (f *fixture) journal() []topicstypes.Entry {
	f.Helper()
	res, err := f.queueGet.Entries(f.ctx, &topicstypes.QueryEntriesRequest{Topic: journal})
	require.NoError(f, err)
	return res.Entries
}

// restart exports the state and loads it into the same stores, as a new
// process would find it. The export must also be a valid genesis.
func (f *fixture) restart() {
	f.Helper()
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(f, err)
	require.NoError(f, f.k.Bindings.Clear(f.ctx, nil))
	require.NoError(f, f.k.Calls.Clear(f.ctx, nil))
	require.NoError(f, f.k.ByOrigin.Clear(f.ctx, nil))
	require.NoError(f, f.k.Operations.Map.Clear(f.ctx, nil))
	require.NoError(f, f.k.InitGenesis(f.ctx, *g))
	again, err := f.k.ExportGenesis(f.ctx)
	require.NoError(f, err)
	a, err := g.Marshal()
	require.NoError(f, err)
	b, err := again.Marshal()
	require.NoError(f, err)
	require.Equal(f, a, b)
}
