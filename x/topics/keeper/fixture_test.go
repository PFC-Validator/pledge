package keeper_test

import (
	"errors"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/topics/keeper"
	"github.com/terra-money/core/v2/x/topics/types"
)

const (
	topicID   = "acme/invoices"
	schema    = "invoice/1"
	authority = "gov"
	funcName  = "test.func"
)

func addr(name string) string { return sdk.AccAddress(pledgeway.Hash([]byte(name))[:20]).String() }

var owner, erp, worker, stranger = addr("owner"), addr("erp"), addr("worker"), addr("stranger")

// fakePolicy knows who owns a namespace and is asked nothing else.
type fakePolicy struct {
	expected.Policy
	owners map[string]string
}

func (p fakePolicy) NamespaceOwner(_ sdk.Context, ns string) (sdk.AccAddress, error) {
	if o, ok := p.owners[ns]; ok {
		return sdk.MustAccAddressFromBech32(o), nil
	}
	return nil, pledgeway.ErrNotFound
}

// funcHandler lets a test choose what a command does.
type funcHandler struct {
	calls int
	do    func(sdk.Context, expected.CommandRequest) ([]pledgeway.EffectRef, error)
}

func (*funcHandler) Validate(_ sdk.Context, _ uint32, body []byte) error {
	if string(body) == "invalid" {
		return errors.New("invalid body")
	}
	return nil
}

func (h *funcHandler) Handle(ctx sdk.Context, req expected.CommandRequest) ([]pledgeway.EffectRef, error) {
	h.calls++
	return h.do(ctx, req)
}

type fixture struct {
	*testing.T
	ctx     sdk.Context
	k       *keeper.Keeper
	msg     types.MsgServer
	query   types.QueryServer
	handler *funcHandler
}

// bare is a module that has no state yet.
func bare(t *testing.T) *fixture {
	t.Helper()
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContext(key, storetypes.NewTransientStoreKey("transient")).
		WithBlockHeight(10).WithBlockTime(time.Unix(1_000, 0).UTC()).WithTxBytes([]byte("tx"))
	registry := codectypes.NewInterfaceRegistry()
	types.RegisterInterfaces(registry)
	k := keeper.NewKeeper(codec.NewProtoCodec(registry), runtime.NewKVStoreService(key), fakePolicy{owners: map[string]string{"acme": owner}}, authority)
	f := &fixture{T: t, ctx: ctx, k: k, msg: keeper.NewMsgServerImpl(k), query: keeper.NewQueryServerImpl(k), handler: &funcHandler{}}
	k.RegisterHandler(expected.HandlerTest, 1, k.TestHandler())
	k.RegisterHandler(funcName, 2, f.handler)
	return f
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := bare(t)
	require.NoError(t, f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	return f
}

func settings() types.Topic {
	return types.Topic{
		Id: topicID, Visibility: types.Visibility_VISIBILITY_PUBLIC,
		Publishers: []string{erp}, Executors: []string{worker},
		Schemas: []string{schema}, Handlers: []string{expected.HandlerTest, funcName}, Archive: "https://archive.example/acme",
	}
}

// withTopic creates the usual topic, changed by edit.
func withTopic(t *testing.T, edit func(*types.Topic)) *fixture {
	t.Helper()
	f, s := newFixture(t), settings()
	if edit != nil {
		edit(&s)
	}
	_, err := f.msg.CreateTopic(f.ctx, &types.MsgCreateTopic{Owner: owner, Topic: s})
	require.NoError(t, err)
	return f
}

func (f *fixture) update(edit func(*types.Topic)) {
	f.Helper()
	t := f.topic()
	edit(&t)
	_, err := f.msg.UpdateTopic(f.ctx, &types.MsgUpdateTopic{Owner: owner, Topic: t})
	require.NoError(f, err)
}

func (f *fixture) topic() types.Topic {
	f.Helper()
	res, err := f.query.Topic(f.ctx, &types.QueryTopicRequest{Id: topicID})
	require.NoError(f, err)
	return res.Topic
}

func testBody(key, outcome string) []byte {
	b, err := (&types.TestCommand{Key: key, Outcome: outcome}).Marshal()
	if err != nil {
		panic(err)
	}
	return b
}

func testMsg(id, outcome string) *types.MsgEnqueue {
	return &types.MsgEnqueue{Publisher: erp, Topic: topicID, CommandId: id, Handler: expected.HandlerTest, HandlerVersion: 1, Body: testBody("r1", outcome)}
}

func (f *fixture) enqueue(m *types.MsgEnqueue) *types.MsgEnqueueResponse {
	f.Helper()
	res, err := f.msg.Enqueue(f.ctx, m)
	require.NoError(f, err)
	return res
}

// queueFunc queues a command that runs do.
func (f *fixture) queueFunc(id string, do func(sdk.Context, expected.CommandRequest) ([]pledgeway.EffectRef, error)) {
	f.Helper()
	f.handler.do = do
	f.enqueue(&types.MsgEnqueue{Publisher: erp, Topic: topicID, CommandId: id, Handler: funcName, HandlerVersion: 2, Body: []byte("body")})
}

func (f *fixture) execute(id string) types.Command {
	f.Helper()
	res, err := f.msg.Execute(f.ctx, &types.MsgExecute{Executor: worker, Topic: topicID, CommandId: id})
	require.NoError(f, err)
	stored := f.command(id)
	require.Equal(f, stored, res.Command)
	return stored
}

func (f *fixture) command(id string) types.Command {
	f.Helper()
	res, err := f.query.Command(f.ctx, &types.QueryCommandRequest{Topic: topicID, CommandId: id})
	require.NoError(f, err)
	return res.Command
}

func (f *fixture) publish(op string) uint64 {
	f.Helper()
	res, err := f.msg.PublishEvent(f.ctx, &types.MsgPublishEvent{Publisher: erp, OperationId: op, Topic: topicID, Schema: schema, Payload: []byte(op)})
	require.NoError(f, err)
	return res.Sequence
}

func (f *fixture) entries(after uint64, limit uint32) *types.QueryEntriesResponse {
	f.Helper()
	res, err := f.query.Entries(f.ctx, &types.QueryEntriesRequest{Topic: topicID, After: after, Limit: limit})
	require.NoError(f, err)
	return res
}

// replay reads to the end of the log in pages, as a consumer does.
func (f *fixture) replay(after uint64, limit uint32) (all []types.Entry) {
	f.Helper()
	for {
		res := f.entries(after, limit)
		require.False(f, res.Gap)
		if len(res.Entries) == 0 {
			return all
		}
		for _, e := range res.Entries {
			require.Equal(f, after+1, e.Sequence, "no hole and no repetition")
			after = e.Sequence
		}
		require.Equal(f, after, res.Cursor)
		all = append(all, res.Entries...)
	}
}

func (f *fixture) count(key string) uint64 {
	f.Helper()
	n, err := f.k.TestCounts.Get(f.ctx, key)
	if err != nil {
		return 0
	}
	return n
}

// export is the whole state, which must also be a valid genesis.
func (f *fixture) export() types.GenesisState {
	f.Helper()
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(f, err)
	require.NoError(f, g.Validate())
	return *g
}

func (f *fixture) events(kind string) (out []sdk.Event) {
	for _, e := range f.ctx.EventManager().Events() {
		if e.Type == kind {
			out = append(out, e)
		}
	}
	return out
}

func attribute(e sdk.Event, key string) string {
	a, _ := e.GetAttribute(key)
	return a.Value
}

func deadline(height, unix int64) pledgeway.Deadline {
	return pledgeway.Deadline{Height: height, UnixTime: unix}
}
