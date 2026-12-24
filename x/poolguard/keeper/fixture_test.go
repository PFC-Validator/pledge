package keeper_test

import (
	"strconv"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	risktypes "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
	"github.com/terra-money/core/v2/x/poolguard/keeper"
	"github.com/terra-money/core/v2/x/poolguard/types"
)

const (
	gold = "ugold"
	usd  = "uusd"
	pool = "acme/p1"

	normal     = risktypes.State_STATE_NORMAL
	restricted = risktypes.State_STATE_RESTRICTED
	exitOnly   = risktypes.State_STATE_EXIT_ONLY
	halted     = risktypes.State_STATE_HALTED
)

var (
	owner = markettest.Account("owner")
	guard = markettest.Account("guardauth")
	alice = markettest.Account("alice")
	bob   = markettest.Account("bob")
	gov   = markettest.Account("gov")
)

func n(v int64) sdkmath.Int { return sdkmath.NewInt(v) }

type fixture struct {
	*require.Assertions
	t      *testing.T
	ctx    sdk.Context
	bank   *markettest.Bank
	policy *markettest.Policy
	prices *markettest.Prices
	risk   *markettest.Risk
	handle expected.OperationalRisk
	k      *keeper.Keeper
	msg    types.MsgServer
	qry    types.QueryServer
	ops    int
}

// bare wires the module with the real operational risk module.
func bare(t *testing.T) *fixture {
	ctx, keys := markettest.Stores(types.StoreKey, risktypes.StoreKey, "bank")
	f := &fixture{
		Assertions: require.New(t), t: t, ctx: ctx, bank: markettest.NewBank(keys["bank"]), prices: markettest.NewPrices(),
		policy: markettest.NewPolicy(map[string]string{"acme": owner}),
	}
	f.risk = markettest.NewRisk(ctx, keys[risktypes.StoreKey], f.policy)
	f.handle = f.risk.K.For(types.ModuleName, 1)
	f.k = keeper.NewKeeper(markettest.Codec(), runtime.NewKVStoreService(keys[types.StoreKey]), f.bank, f.policy, f.handle, f.prices, gov)
	f.risk.K.RegisterSubjects(risktypes.TypePool, f.k)
	f.msg, f.qry = keeper.NewMsgServerImpl(f.k), keeper.NewQueryServerImpl(f.k)
	return f
}

func constant() types.Curve {
	return types.Curve{Kind: types.CurveKind_CURVE_KIND_CONSTANT_PRODUCT, FeeBps: 30}
}

func pcl() types.Curve {
	return types.Curve{
		Kind: types.CurveKind_CURVE_KIND_PCL, FeeBps: 26, MaxFeeBps: 45, FeeGamma: 230_000_000_000_000, Amp: 4_000, Gamma: 145_000_000_000_000,
		HalfTimeSeconds: 600, MinStepBps: 10, MaxStepBps: 50, RetainedFeeBps: 5_000,
	}
}

func bounds() types.Bounds {
	return types.Bounds{
		MinReserves: []sdkmath.Int{n(100_000), n(100_000)}, MaxOutflowBps: 1_000, MaxPriceMoveBps: 1_000, MaxDivergenceBps: 1_000, MaxPriceAgeSeconds: 600,
	}
}

var scope = risktypes.ScopeID(risktypes.TypePool, pool)

// scopeVersion gives all price-taking actions one budget for each asset.
func scopeVersion(capacity int64) risktypes.ScopeVersion {
	v := risktypes.ScopeVersion{
		Actions: []risktypes.Action{
			markettest.Permit(types.ActionAdd, normal), markettest.Permit(types.ActionExit, exitOnly), markettest.Permit(types.ActionClaimFees, exitOnly),
			markettest.Permit(risktypes.ActionReceive, halted), markettest.Permit(risktypes.ActionRecord, halted),
		},
		Budgets: []risktypes.Budget{markettest.Rolling("gold_out", gold, capacity, 20), markettest.Rolling("usd_out", usd, capacity, 20)},
	}
	for _, a := range []string{types.ActionSwap, types.ActionAddOneSided, types.ActionExitOneSided} {
		v.Actions = append(v.Actions, markettest.Permit(a, normal, "gold_out", "usd_out"))
	}
	return v
}

// watched adds the pool's own signals, a trip on divergence and one on a
// reserve that is missing.
func watched(v risktypes.ScopeVersion, onGap risktypes.State) risktypes.ScopeVersion {
	v.Signals = []risktypes.Signal{
		markettest.Watch(types.SignalPoolPrice, types.PriceUnit, types.ModuleName), markettest.Watch(types.SignalReferencePrice, types.PriceUnit, types.ModuleName),
		markettest.Watch(types.SignalReserveGap, types.GapUnit, types.ModuleName),
	}
	trip := markettest.Above("gap_open", types.SignalReserveGap, 1, 0, onGap)
	trip.ExitsUnsafe = onGap == halted
	v.Triggers = []risktypes.Trigger{trip, {
		Id: "price_split", Kind: risktypes.TriggerKind_TRIGGER_KIND_DIVERGENCE, Signal: types.SignalPoolPrice, Reference: types.SignalReferencePrice,
		Bound: n(2_000), ClearBound: n(500), TargetState: restricted,
	}}
	return v
}

func setup(t *testing.T, c types.Curve, v risktypes.ScopeVersion) *fixture {
	f := bare(t)
	f.NoError(f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	for _, a := range []string{owner, alice, bob} {
		f.fund(a)
	}
	_, err := f.msg.CreatePool(f.ctx, &types.MsgCreatePool{
		Owner: owner, GuardAuthority: guard, Id: pool, Denoms: []string{gold, usd}, NoticeBlocks: 5, Curve: c, Bounds: bounds(),
	})
	f.NoError(err)
	f.risk.Register(t, f.ctx, owner, scope, types.ModuleName, v)
	f.quote(1_000)
	if len(v.Signals) > 0 {
		f.observe()
		f.advance(1, 6)
	}
	f.add(owner, 1_000_000, 1_000_000)
	return f
}

func (f *fixture) fund(who string) {
	f.bank.Add(f.ctx, markettest.Addr(who), gold, n(100_000_000))
	f.bank.Add(f.ctx, markettest.Addr(who), usd, n(100_000_000))
}

// quote sets the reference in thousandths.
func (f *fixture) quote(price int64) { f.prices.Set(f.ctx, gold, usd, price, 3) }

func (f *fixture) op() string { f.ops++; return "op" + strconv.Itoa(f.ops) }

// advance begins blocks some seconds apart.
func (f *fixture) advance(blocks int, seconds int64) {
	f.t.Helper()
	for range blocks {
		f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + 1).WithBlockTime(f.ctx.BlockTime().Add(time.Duration(seconds) * time.Second)).WithEventManager(sdk.NewEventManager())
		f.NoError(f.risk.K.BeginBlocker(f.ctx))
		f.NoError(f.k.BeginBlocker(f.ctx))
	}
}

func (f *fixture) state() types.Pool {
	f.t.Helper()
	r, err := f.qry.Pool(f.ctx, &types.QueryPoolRequest{Id: pool})
	f.NoError(err)
	return r.Pool
}

func (f *fixture) version() uint64 { return f.state().Guard.Version }

func (f *fixture) observe() []string {
	f.t.Helper()
	r, err := f.msg.Observe(f.ctx, &types.MsgObserve{Signer: bob, Pool: pool})
	f.NoError(err)
	return r.Signals
}

func (f *fixture) add(who string, a, b int64) {
	f.t.Helper()
	_, err := f.msg.AddLiquidity(f.ctx, &types.MsgAddLiquidity{
		Owner: who, OperationId: f.op(), Pool: pool, GuardVersion: f.version(), MaxAmounts: []sdkmath.Int{n(a), n(b)}, MinShares: n(1),
	})
	f.NoError(err)
}

func (f *fixture) swap(who, denom string, amount int64) (int64, error) {
	r, err := f.msg.Swap(f.ctx, &types.MsgSwap{
		Trader: who, OperationId: f.op(), Pool: pool, GuardVersion: f.version(), Amount: sdk.NewInt64Coin(denom, amount), MinReceived: n(0),
	})
	if err != nil {
		return 0, err
	}
	return r.Received.Amount.Int64(), nil
}

func (f *fixture) addOne(who, denom string, amount int64) (int64, error) {
	r, err := f.msg.AddOneSided(f.ctx, &types.MsgAddOneSided{
		Owner: who, OperationId: f.op(), Pool: pool, GuardVersion: f.version(), Amount: sdk.NewInt64Coin(denom, amount), MinShares: n(0),
	})
	if err != nil {
		return 0, err
	}
	return r.Shares.Int64(), nil
}

func (f *fixture) exitOne(who, denom string, shares int64) (int64, error) {
	r, err := f.msg.ExitOneSided(f.ctx, &types.MsgExitOneSided{
		Owner: who, OperationId: f.op(), Pool: pool, GuardVersion: f.version(), Shares: n(shares), Denom: denom, MinReceived: n(0),
	})
	if err != nil {
		return 0, err
	}
	return r.Received.Amount.Int64(), nil
}

func (f *fixture) exit(who string, shares int64) ([]sdk.Coin, error) {
	r, err := f.msg.Exit(f.ctx, &types.MsgExit{Owner: who, OperationId: f.op(), Pool: pool, Shares: n(shares), MinAmounts: []sdkmath.Int{n(0), n(0)}})
	if err != nil {
		return nil, err
	}
	return r.Received, nil
}

func (f *fixture) claim(who string) ([]sdk.Coin, error) {
	r, err := f.msg.ClaimFees(f.ctx, &types.MsgClaimFees{Owner: who, OperationId: f.op(), Pool: pool})
	if err != nil {
		return nil, err
	}
	return r.Received, nil
}

func (f *fixture) shares(who string) int64 {
	r, err := f.qry.Share(f.ctx, &types.QueryShareRequest{Pool: pool, Owner: who})
	if err != nil {
		return 0
	}
	return r.Share.Shares.Int64()
}

func (f *fixture) of(who, denom string) int64 { return f.bank.Of(f.ctx, who, denom).Int64() }

func (f *fixture) genesis() *types.GenesisState {
	f.t.Helper()
	g, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	return g
}

// refused runs an operation that must fail and leave nothing behind.
func (f *fixture) refused(want error, do func() error) error {
	f.t.Helper()
	state := f.genesis()
	balances := map[string]int64{}
	for _, a := range []string{owner, alice, bob, state.Pools[0].Custody} {
		balances[a+gold], balances[a+usd] = f.of(a, gold), f.of(a, usd)
	}
	risk, err := f.risk.K.ExportGenesis(f.ctx)
	f.NoError(err)
	err = do()
	f.ErrorIs(err, want)
	f.Equal(state, f.genesis())
	for _, a := range []string{owner, alice, bob, state.Pools[0].Custody} {
		f.Equal([]int64{balances[a+gold], balances[a+usd]}, []int64{f.of(a, gold), f.of(a, usd)})
	}
	after, e := f.risk.K.ExportGenesis(f.ctx)
	f.NoError(e)
	f.Equal(risk, after)
	return err
}

// restart exports both modules into new ones with the same balances.
func (f *fixture) restart() {
	f.t.Helper()
	g := f.genesis()
	r, err := f.risk.K.ExportGenesis(f.ctx)
	f.NoError(err)
	next := bare(f.t)
	next.ctx = next.ctx.WithBlockHeight(f.ctx.BlockHeight()).WithBlockTime(f.ctx.BlockTime())
	f.bank.CopyTo(f.ctx, next.bank, next.ctx)
	f.NoError(next.risk.K.InitGenesis(next.ctx, *r))
	f.NoError(next.k.InitGenesis(next.ctx, *g))
	f.Equal(g, next.genesis())
	next.ops, next.prices.Quotes, next.prices.Errors = f.ops, f.prices.Quotes, f.prices.Errors
	*f = *next
}
