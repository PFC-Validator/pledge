package keeper_test

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/operationalrisk/keeper"
	"github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

const (
	usd     = "uusd"
	luna    = "uluna"
	chain   = "Pledgeway-1"
	vault   = "vault/acme/main"
	pay     = "collateral.consume"
	draw    = "collateral.withdraw"
	safe    = "exit.claim"
	outflow = "outflow"
	gap     = "gap"
	gapTrip = "gap_open"
	module  = "collateral"

	normal     = types.State_STATE_NORMAL
	restricted = types.State_STATE_RESTRICTED
	exitOnly   = types.State_STATE_EXIT_ONLY
	halted     = types.State_STATE_HALTED
)

func addr(name string) string {
	b := make([]byte, 20)
	copy(b, name)
	return sdk.AccAddress(b).String()
}

var (
	gov        = addr("gov")
	owner      = addr("owner")
	nsOwner    = addr("nsowner")
	guardian   = addr("guardian")
	requester  = addr("requester")
	reconciler = addr("reconciler")
	rec1       = addr("rec1")
	rec2       = addr("rec2")
	producer   = addr("producer")
	stranger   = addr("stranger")
	poolAddr   = addr("pool")

	errHandler = errors.New("the handler failed")
)

// fakePolicy only knows who owns namespaces.
type fakePolicy struct {
	expected.Policy
	owners map[string]string
}

func (p fakePolicy) NamespaceOwner(_ sdk.Context, name string) (sdk.AccAddress, error) {
	if o, ok := p.owners[name]; ok {
		return sdk.AccAddressFromBech32(o)
	}
	return nil, pledgeway.ErrNotFound
}

// contracts maps a contract to the code it runs.
type contracts map[string]string

func (c contracts) ContractCode(_ sdk.Context, a sdk.AccAddress) (string, bool) {
	code, ok := c[a.String()]
	return code, ok
}

type fixture struct {
	*require.Assertions
	t         *testing.T
	ctx       sdk.Context
	k         *keeper.Keeper
	msg       types.MsgServer
	qry       types.QueryServer
	contracts contracts
	// app is the handle of the module that handles the vault. appV2 is the
	// one of its next version.
	app, appV2 expected.OperationalRisk
	// paid is the money that left through settle, in the test store's place.
	paid collections.Map[string, sdkmath.Int]
}

func newFixture(t *testing.T) *fixture {
	f := emptyFixture(t)
	f.NoError(f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	return f
}

func emptyFixture(t *testing.T) *fixture {
	t.Helper()
	key := storetypes.NewKVStoreKey(types.StoreKey)
	bank := storetypes.NewKVStoreKey("bank")
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	k := keeper.NewKeeper(cdc, runtime.NewKVStoreService(key), fakePolicy{owners: map[string]string{"acme": nsOwner, "other": nsOwner}}, gov)
	f := &fixture{
		Assertions: require.New(t), t: t, k: k, contracts: contracts{poolAddr: "wasm/7"},
		msg: keeper.NewMsgServerImpl(k), qry: keeper.NewQueryServerImpl(k),
		app: k.For(module, 1), appV2: k.For(module, 2),
	}
	k.SetContracts(f.contracts)
	sb := collections.NewSchemaBuilder(runtime.NewKVStoreService(bank))
	f.paid = collections.NewMap(sb, collections.NewPrefix(1), "paid", collections.StringKey, sdk.IntValue)
	_, err := sb.Build()
	f.NoError(err)
	f.ctx = testutil.DefaultContextWithKeys(
		map[string]*storetypes.KVStoreKey{types.StoreKey: key, "bank": bank}, map[string]*storetypes.TransientStoreKey{}, map[string]*storetypes.MemoryStoreKey{},
	).WithChainID(chain).WithBlockHeight(100).WithBlockTime(time.Unix(1_800_000_000, 0)).WithEventManager(sdk.NewEventManager())
	return f
}

// advance runs the start of each block, six seconds apart.
func (f *fixture) advance(blocks int) {
	f.t.Helper()
	for range blocks {
		f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + 1).WithBlockTime(f.ctx.BlockTime().Add(6 * time.Second)).WithEventManager(sdk.NewEventManager())
		f.NoError(f.k.BeginBlocker(f.ctx))
	}
}

func (f *fixture) now() int64 { return f.ctx.BlockTime().Unix() }

func every(name string) types.Action {
	return types.Action{Name: name, Permitted: []types.State{normal, restricted, exitOnly, halted}}
}

func action(name string, to types.State, budgets ...string) types.Action {
	a := types.Action{Name: name, Budgets: budgets}
	for s := normal; s <= to; s++ {
		a.Permitted = append(a.Permitted, s)
	}
	return a
}

func rolling(id, measure string, capacity int64, window, width uint64) types.Budget {
	return types.Budget{
		Id: id, Measure: measure, Capacity: sdkmath.NewInt(capacity), MaxBoundaryBurst: sdkmath.NewInt(capacity),
		Algorithm: types.WindowAlgorithm_WINDOW_ALGORITHM_ROLLING, Unit: types.WindowUnit_WINDOW_UNIT_BLOCKS,
		Window: window, BucketWidth: width, Refill: types.RefillRule_REFILL_RULE_EXPIRY,
	}
}

func signal(name string, stale types.State) types.Signal {
	return types.Signal{
		Name: name, SchemaVersion: 1, Unit: usd, Producer: producer, Source: "fixture", MaxAgeSeconds: 600,
		MaxFutureSkewSeconds: 30, StaleState: stale, ConflictState: restricted, History: 4,
	}
}

func above(id, signal string, bound, clear int64, target types.State) types.Trigger {
	return types.Trigger{
		Id: id, Kind: types.TriggerKind_TRIGGER_KIND_ABOVE, Signal: signal, Bound: sdkmath.NewInt(bound), ClearBound: sdkmath.NewInt(clear),
		TargetState: target, ExitsUnsafe: target == halted,
	}
}

// vaultVersion has two payments that share 10,000 in any 20 blocks, a claim
// that only a halt stops, and money that always comes in.
func vaultVersion() types.ScopeVersion {
	return types.ScopeVersion{
		Scope: vault, Handler: keeper.NativeHandler(module, 1), EventVersion: types.EventVersion,
		Actions: []types.Action{
			action(pay, normal, outflow), action(draw, normal, outflow), action(safe, exitOnly), every(types.ActionReceive), every(types.ActionRecord),
		},
		Budgets: []types.Budget{rolling(outflow, usd, 10_000, 20, 5)},
		Recovery: types.RecoveryRule{
			Guardian: guardian, Requester: requester, Reconciler: reconciler,
			Authority: []string{rec1, rec2}, Threshold: 2, DelayBlocks: 10, ExpiryBlocks: 30,
		},
	}
}

// watched adds a signal that trips the vault when a gap reaches 100 and
// clears at 10.
func watched() types.ScopeVersion {
	v := vaultVersion()
	v.Signals = []types.Signal{signal(gap, restricted)}
	v.Triggers = []types.Trigger{above(gapTrip, gap, 100, 10, exitOnly)}
	return v
}

func (f *fixture) tryRegister(v types.ScopeVersion) error {
	_, err := f.msg.RegisterScope(f.ctx, &types.MsgRegisterScope{
		Owner: owner, NamespaceOwner: nsOwner, Appointment: types.Appointment_APPOINTMENT_GOVERNANCE, Version: v,
	})
	return err
}

func (f *fixture) register(v types.ScopeVersion) {
	f.t.Helper()
	f.NoError(f.tryRegister(v))
}

func (f *fixture) update(v types.ScopeVersion) *types.MsgUpdateScopeVersionResponse {
	f.t.Helper()
	res, err := f.msg.UpdateScopeVersion(f.ctx, &types.MsgUpdateScopeVersion{Owner: owner, NamespaceOwner: nsOwner, Version: v})
	f.NoError(err)
	return res
}

func (f *fixture) approveVersion(scope string, commitment []byte, signers ...string) {
	f.t.Helper()
	for _, s := range signers {
		_, err := f.msg.ApproveScopeVersion(f.ctx, &types.MsgApproveScopeVersion{Signer: s, Scope: scope, Commitment: commitment})
		f.NoError(err)
	}
}

func request(action, operation string, amount int64) types.Request {
	return types.Request{Scope: vault, Action: action, Operation: operation, Amounts: []types.Amount{{Measure: usd, Amount: sdkmath.NewInt(amount)}}}
}

func async(operation, leg string, amount int64) types.Request {
	r := request(pay, operation, amount)
	r.Leg, r.EvidenceRule = leg, "ack.v1"
	return r
}

func settlement(operation string, cause types.ReleaseCause) types.Settlement {
	return types.Settlement{Scope: vault, Action: pay, Operation: operation, EvidenceRule: "ack.v1", Evidence: []byte("proof of " + operation), Cause: cause}
}

// settle is the application's payment: it asks, pays, and can fail after the
// payment. All of it is one transaction.
func (f *fixture) settle(app expected.OperationalRisk, req types.Request, fail bool) error {
	ctx, write := f.ctx.CacheContext()
	_, replayed, err := app.AuthorizeAndConsume(ctx, req)
	if err != nil {
		return err
	}
	if !replayed && len(req.Amounts) > 0 {
		f.NoError(f.paid.Set(ctx, usd, f.total(ctx).Add(req.Amounts[0].Amount)))
	}
	if fail {
		return errHandler
	}
	write()
	return nil
}

func (f *fixture) total(ctx sdk.Context) sdkmath.Int {
	v, err := f.paid.Get(ctx, usd)
	if errors.Is(err, collections.ErrNotFound) {
		return sdkmath.ZeroInt()
	}
	f.NoError(err)
	return v
}

func (f *fixture) held(err error, codes ...string) {
	f.t.Helper()
	f.ErrorIs(err, pledgeway.ErrHeld)
	f.False(pledgeway.IsTerminal(err))
	f.ElementsMatch(codes, pledgeway.Reasons(err))
}

func (f *fixture) state(scope string) (effective, own types.State) {
	f.t.Helper()
	r, err := f.qry.EffectiveState(f.ctx, &types.QueryEffectiveStateRequest{Scope: scope})
	f.NoError(err)
	return r.State, r.OwnState
}

func (f *fixture) budget() *types.QueryRiskBudgetResponse {
	f.t.Helper()
	r, err := f.qry.RiskBudget(f.ctx, &types.QueryRiskBudgetRequest{Scope: vault, Budget: outflow})
	f.NoError(err)
	return r
}

func observation(name string, revision uint64, at, value int64) types.Observation {
	return types.Observation{
		Signal: name, SchemaVersion: 1, Unit: usd, Revision: revision, ObservedUnixTime: at, Value: sdkmath.NewInt(value),
		Commitment: []byte("source " + strconv.FormatInt(value, 10)),
	}
}

func (f *fixture) submit(scope string, o types.Observation) (*types.MsgSubmitSignalResponse, error) {
	return f.msg.SubmitSignal(f.ctx, &types.MsgSubmitSignal{Producer: producer, Scope: scope, Observation: o})
}

func (f *fixture) observe(o types.Observation) *types.MsgSubmitSignalResponse {
	f.t.Helper()
	r, err := f.submit(vault, o)
	f.NoError(err)
	return r
}

func (f *fixture) trip(signer, trigger string, target types.State) (*types.MsgTripResponse, error) {
	return f.msg.Trip(f.ctx, &types.MsgTrip{Signer: signer, Scope: vault, Trigger: trigger, TargetState: target, Reason: "ticket-7"})
}

func (f *fixture) guard(target types.State) {
	f.t.Helper()
	_, err := f.trip(guardian, "", target)
	f.NoError(err)
}

func (f *fixture) reconcile(snapshot string, open uint64) {
	f.t.Helper()
	_, err := f.msg.Reconcile(f.ctx, &types.MsgReconcile{
		Reconciler: reconciler, Scope: vault, Commitment: []byte(snapshot), SnapshotHeight: f.ctx.BlockHeight(), OpenReservations: open,
	})
	f.NoError(err)
}

func (f *fixture) tryRequest(signer string, target types.State, snapshot string) (*types.MsgRequestRecoveryResponse, error) {
	return f.msg.RequestRecovery(f.ctx, &types.MsgRequestRecovery{Requester: signer, Scope: vault, TargetState: target, Snapshot: []byte(snapshot), Reason: "fixed"})
}

func (f *fixture) request(target types.State, snapshot string) uint64 {
	f.t.Helper()
	r, err := f.tryRequest(requester, target, snapshot)
	f.NoError(err)
	return r.RecoveryId
}

func (f *fixture) approve(id uint64, signers ...string) {
	f.t.Helper()
	r, err := f.qry.Recovery(f.ctx, &types.QueryRecoveryRequest{Id: id})
	f.NoError(err)
	s, err := f.qry.Scope(f.ctx, &types.QueryScopeRequest{Scope: r.Recovery.Scope})
	f.NoError(err)
	for _, signer := range signers {
		_, err := f.msg.ApproveRecovery(f.ctx, &types.MsgApproveRecovery{Signer: signer, RecoveryId: id, TargetState: r.Recovery.TargetState, ScopeVersion: s.Version.Version})
		f.NoError(err)
	}
}

func (f *fixture) finalize(id uint64) error {
	_, err := f.msg.FinalizeRecovery(f.ctx, &types.MsgFinalizeRecovery{Signer: stranger, RecoveryId: id})
	return err
}

// events counts the events of one name since the block began.
func (f *fixture) events(name string) int {
	n := 0
	for _, e := range f.ctx.EventManager().Events() {
		if e.Type == name {
			n++
		}
	}
	return n
}

// restart exports the state and loads it into a new module.
func (f *fixture) restart() {
	f.t.Helper()
	g, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	paid := f.total(f.ctx)
	next := emptyFixture(f.t)
	next.ctx = next.ctx.WithBlockHeight(f.ctx.BlockHeight()).WithBlockTime(f.ctx.BlockTime())
	f.NoError(next.k.InitGenesis(next.ctx, *g))
	again, err := next.k.ExportGenesis(next.ctx)
	f.NoError(err)
	f.Equal(g, again)
	f.NoError(next.paid.Set(next.ctx, usd, paid))
	contracts := f.contracts
	*f = *next
	f.contracts = contracts
	f.k.SetContracts(contracts)
}

func addrOf(name string) string { return keeper.NativeHandler(name, 1).Address }
