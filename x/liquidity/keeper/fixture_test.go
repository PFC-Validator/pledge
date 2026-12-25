package keeper_test

import (
	"fmt"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	codectestutil "github.com/cosmos/cosmos-sdk/codec/testutil"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdktestutil "github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	lpkeeper "github.com/terra-money/core/v2/x/alliancelp/keeper"
	"github.com/terra-money/core/v2/x/alliancelp/testutil"
	lptypes "github.com/terra-money/core/v2/x/alliancelp/types"
	incentiveskeeper "github.com/terra-money/core/v2/x/incentives/keeper"
	incentivestypes "github.com/terra-money/core/v2/x/incentives/types"
	"github.com/terra-money/core/v2/x/liquidity/keeper"
	"github.com/terra-money/core/v2/x/liquidity/types"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
	oracletypes "github.com/terra-money/core/v2/x/priceoracle/types"
	"github.com/terra-money/core/v2/x/scoring/scoringtest"
)

const (
	mandate = "acme/main"
	poolAB  = "acme/ab"
	poolAC  = "acme/ac"
	poolBC  = "acme/bc"
)

var (
	coins      = testutil.Coins
	gov        = testutil.Addr("gov")
	owner      = testutil.Addr("owner")
	admin      = testutil.Addr("admin")
	strategist = testutil.Addr("strategist")
	treasury   = testutil.Addr("treasury")
	trader     = testutil.Addr("trader")
	stranger   = testutil.Addr("stranger")
)

// feeds has a price for each denom, in units of 10^-6.
type feeds map[string]oracletypes.Price

func (f feeds) set(denom string, value int64) {
	f["usd/"+denom] = oracletypes.Price{
		Feed: "usd/" + denom, Version: 1, Value: sdkmath.NewInt(value), Decimals: 6, Base: denom, Quote: "USD", Simulated: true,
	}
}

func (f feeds) Price(_ sdk.Context, feed string) (oracletypes.Price, oracletypes.PriceState, error) {
	p, ok := f[feed]
	if !ok {
		return p, oracletypes.PriceState_PRICE_STATE_STALE, nil
	}
	return p, oracletypes.PriceState_PRICE_STATE_FRESH, nil
}

type fixture struct {
	*testing.T
	ctx        sdk.Context
	keys       map[string]*storetypes.KVStoreKey
	bank       *testutil.Bank
	pool       *testutil.CommunityPool
	policy     *policykeeper.Keeper
	book       *lpkeeper.Keeper
	lp         lptypes.MsgServer
	incentives *incentiveskeeper.Keeper
	feeds      feeds
	scores     *scoringtest.Scores
	k          *keeper.Keeper
	msg        types.MsgServer
	query      types.QueryServer
	ops        int
}

func bare(t *testing.T) *fixture {
	t.Helper()
	keys := storetypes.NewKVStoreKeys(types.StoreKey, lptypes.StoreKey, incentivestypes.StoreKey, "bank", policytypes.StoreKey)
	f := &fixture{T: t, keys: keys, feeds: feeds{}, scores: scoringtest.New()}
	f.ctx = sdktestutil.DefaultContextWithKeys(keys, nil, nil).WithBlockHeight(10).WithBlockTime(time.Unix(1_000, 0))
	store := func(name string) *storetypes.KVStoreKey { return keys[name] }
	cdc := codectestutil.CodecOptions{}.NewCodec()
	f.bank = testutil.NewBank(runtime.NewKVStoreService(store("bank")))
	f.pool = &testutil.CommunityPool{Bank: f.bank}
	f.policy = policykeeper.NewKeeper(cdc, runtime.NewKVStoreService(store(policytypes.StoreKey)), gov)
	f.book = lpkeeper.NewKeeper(cdc, runtime.NewKVStoreService(store(lptypes.StoreKey)), f.bank, f.pool, f.policy, &testutil.Risk{}, gov)
	f.book.EnableSimulatedVenue(f.bank)
	f.incentives = incentiveskeeper.NewKeeper(cdc, runtime.NewKVStoreService(store(incentivestypes.StoreKey)), f.bank, f.pool, f.policy, f.book, nil, gov)
	f.book.SetIncentives(f.incentives)
	f.k = keeper.NewKeeper(cdc, runtime.NewKVStoreService(store(types.StoreKey)), f.book, f.policy, f.feeds, f.scores, gov)
	f.lp, f.msg, f.query = lpkeeper.NewMsgServerImpl(f.book), keeper.NewMsgServerImpl(f.k), keeper.NewQueryServerImpl(f.k)
	require.NoError(t, f.policy.InitGenesis(f.ctx, *policytypes.DefaultGenesis()))
	require.NoError(t, f.book.InitGenesis(f.ctx, *lptypes.DefaultGenesis()))
	require.NoError(t, f.incentives.InitGenesis(f.ctx, *incentivestypes.DefaultGenesis()))
	g := types.DefaultGenesis()
	g.Params.MinDelayBlocks = 20
	require.NoError(t, f.k.InitGenesis(f.ctx, *g))
	return f
}

// limits are the rules of the account, by unit.
type limits map[string][2]int64

func usual() limits {
	const many = 1 << 60
	return limits{
		expected.LimitSlippage: {200, 0}, expected.LimitDivergence: {300, 0}, expected.LimitTurnover: {2_500, 0},
		expected.LimitTrade: {200_000, 0}, expected.LimitCost: {100_000, 0},
		"uaa": {many, 0}, "ubb": {many, 0}, "ucc": {many, 0},
	}
}

// newFixture has three pools of 100,000,000 on each side at prices of 1, and a
// mandate over all three that is worth nothing yet.
func newFixture(t *testing.T, mode lptypes.FeeMode, change ...func(*types.Config, limits)) *fixture {
	t.Helper()
	f := bare(t)
	for _, who := range []string{stranger, trader, owner} {
		f.bank.Give(f.ctx, who, coins("1000000000000uaa,1000000000000ubb,1000000000000ucc,1000000000uxx"))
	}
	for _, denom := range []string{"uaa", "ubb", "ucc"} {
		f.feeds.set(denom, 1_000_000)
	}
	_, err := policykeeper.NewMsgServerImpl(f.policy).CreateNamespace(f.ctx, &policytypes.MsgCreateNamespace{Owner: owner, Name: "acme"})
	require.NoError(t, err)
	for _, name := range []string{"ab", "ac", "bc"} {
		a, b := "u"+name[:1]+name[:1], "u"+name[1:]+name[1:]
		f.ok(f.lp.CreateSimulatedPool(f.ctx, &lptypes.MsgCreateSimulatedPool{Authority: gov, Id: name, DenomA: a, DenomB: b, FeeBps: 30, FeeMode: mode}))
		f.ok(f.lp.SimulatedProvide(f.ctx, &lptypes.MsgSimulatedProvide{Provider: stranger, Pool: name, Max: coins("100000000" + a + ",100000000" + b)}))
		f.ok(f.lp.RegisterVenue(f.ctx, &lptypes.MsgRegisterVenue{Authority: gov, Id: "acme/" + name, Kind: lptypes.SimulatedKind, Pool: name}))
	}
	c, l := config(), usual()
	for _, do := range change {
		do(&c, l)
	}
	f.ok(f.msg.CreateMandate(f.ctx, &types.MsgCreateMandate{Owner: owner, Id: mandate, DelayBlocks: 20, Config: c}))
	require.NoError(t, testutil.SetRules(f.ctx, f.policy, testutil.Rules(mandate, owner, strategist,
		[]string{expected.ActionConvert, expected.ActionRebalance}, l)))
	for _, p := range c.Positions {
		require.NoError(t, testutil.SetRules(f.ctx, f.policy, positionRules(p.Venue, 9_000, 1<<60)))
	}
	return f
}

func positionRules(venue string, weight, amount int64) policytypes.Rules {
	return testutil.Rules(lptypes.PositionScope(mandate, venue), owner, strategist, []string{expected.ActionProvide, expected.ActionRebalance},
		map[string][2]int64{expected.LimitWeight: {weight, 0}, "uaa": {amount, 0}, "ubb": {amount, 0}, "ucc": {amount, 0}})
}

func config() types.Config {
	c := types.Config{
		Admin: admin, Strategist: strategist, Unit: "USD",
		Routes:      []string{poolAB, poolAC, poolBC},
		EpochBlocks: 100, NoticeBlocks: 10, MaxPlanBlocks: 10_000, ToleranceBps: 100, MinTrade: sdkmath.NewInt(1_000),
		Terms: lptypes.Terms{ReturnTo: treasury, TreasuryBps: 10_000},
	}
	for _, denom := range []string{"uaa", "ubb", "ucc"} {
		c.Assets = append(c.Assets, types.Asset{Denom: denom, Base: denom, Feed: "usd/" + denom})
	}
	for _, venue := range []string{poolAB, poolAC, poolBC} {
		c.Positions = append(c.Positions, types.Band{Venue: venue, MaxBps: 8_000})
	}
	return c
}

func targets(ab, ac, bc uint32) []types.Target {
	return []types.Target{{Venue: poolAB, Bps: ab}, {Venue: poolAC, Bps: ac}, {Venue: poolBC, Bps: bc}}
}

func (f *fixture) propose(ab, ac, bc uint32) uint64 {
	f.Helper()
	res, err := f.msg.ProposePlan(f.ctx, &types.MsgProposePlan{Strategist: strategist, Mandate: mandate, Targets: targets(ab, ac, bc), Blocks: 5_000})
	f.ok(res, err)
	return res.Plan
}

func (f *fixture) op() string {
	f.ops++
	return fmt.Sprintf("op-%d", f.ops)
}

func (f *fixture) fund(amount string) {
	f.Helper()
	f.ok(f.lp.Fund(f.ctx, &lptypes.MsgFund{Funder: owner, OperationId: f.op(), Account: mandate, Amount: coins(amount)}))
}

func (f *fixture) skip(blocks int64) { f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + blocks) }

func (f *fixture) tick() types.Epoch {
	f.Helper()
	f.skip(1)
	res, err := f.msg.Tick(f.ctx, &types.MsgTick{Signer: stranger, Mandate: mandate})
	f.ok(res, err)
	return res.Epoch
}

// epoch waits for the next epoch and runs it to its end.
func (f *fixture) epoch() types.Epoch {
	f.Helper()
	m := f.mandate()
	if m.Epoch.Phase == types.Phase_PHASE_CLOSED {
		f.skip(max(m.NextEpochHeight-f.ctx.BlockHeight()-1, 0))
		f.tick()
	}
	return f.finish()
}

func (f *fixture) finish() types.Epoch {
	f.Helper()
	for {
		if e := f.tick(); e.Phase == types.Phase_PHASE_CLOSED {
			return e
		}
	}
}

// until ticks until the epoch is in a phase.
func (f *fixture) until(phase types.Phase) {
	f.Helper()
	if m := f.mandate(); m.Epoch.Phase == types.Phase_PHASE_CLOSED {
		f.skip(max(m.NextEpochHeight-f.ctx.BlockHeight()-1, 0))
	}
	for f.tick().Phase != phase {
		require.NotEqual(f, types.Phase_PHASE_CLOSED, f.mandate().Epoch.Phase)
	}
}

func (f *fixture) mandate() types.Mandate {
	f.Helper()
	m, err := f.k.GetMandate(f.ctx, mandate)
	require.NoError(f, err)
	return m
}

// weights are the positions' shares of the value, in basis points.
func (f *fixture) weights() []int64 {
	f.Helper()
	res, err := f.query.Valuation(f.ctx, &types.QueryValuationRequest{Mandate: mandate})
	require.NoError(f, err)
	require.True(f, res.Simulated)
	var out []int64
	for _, p := range res.Positions {
		out = append(out, p.Value.MulRaw(types.BasisPoints).Quo(res.Value).Int64())
	}
	return out
}

func (f *fixture) near(want ...int64) {
	f.Helper()
	for i, got := range f.weights() {
		require.InDelta(f, want[i], got, 110, "position %d", i)
	}
}

func (f *fixture) idle(denom string) int64 {
	f.Helper()
	b, err := f.book.GetBalance(f.ctx, mandate, denom)
	require.NoError(f, err)
	return b.Idle.Int64()
}

func (f *fixture) shares(venue string) sdkmath.Int {
	f.Helper()
	p, err := f.book.GetPosition(f.ctx, mandate, venue)
	require.NoError(f, err)
	return p.Shares
}

func (f *fixture) held(who, denom string) int64 {
	return f.bank.GetBalance(f.ctx, sdk.MustAccAddressFromBech32(who), denom).Amount.Int64()
}

func (f *fixture) swap(pool, in string) sdk.Coin {
	f.Helper()
	res, err := f.lp.SimulatedSwap(f.ctx, &lptypes.MsgSimulatedSwap{Trader: trader, Pool: pool, Input: coins(in)[0], MinOutput: sdkmath.OneInt()})
	f.ok(res, err)
	return res.Output
}

// trade makes fees both ways, which leaves the price about where it was.
func (f *fixture) trade(pool, in string) {
	f.Helper()
	for range 5 {
		in = f.swap(pool, f.swap(pool, in).String()).String()
	}
}

func (f *fixture) halt(pool string, state lptypes.SimulatedPoolState) {
	f.Helper()
	f.ok(f.lp.SetSimulatedPoolState(f.ctx, &lptypes.MsgSetSimulatedPoolState{Authority: gov, Id: pool, State: state}))
}

func (f *fixture) ok(_ any, err error) {
	f.Helper()
	require.NoError(f, err)
	f.sound()
}

func (f *fixture) sound() {
	f.Helper()
	msg, broken := f.book.Invariant(f.ctx)
	require.False(f, broken, msg)
}

// refused requires that do fails with want and leaves every store as it was.
func (f *fixture) refused(want error, do func() (any, error)) {
	f.Helper()
	before := testutil.Dump(f.T, f.ctx, f.keys)
	_, err := do()
	require.Error(f, err)
	if want != nil {
		require.ErrorIs(f, err, want)
	}
	require.Equal(f, before, testutil.Dump(f.T, f.ctx, f.keys), "a refused operation left writes behind")
}

// load imports a state over an empty store. It keeps the result when it is
// told to.
func (f *fixture) load(g types.GenesisState, keep bool) error {
	f.Helper()
	cached, write := f.ctx.CacheContext()
	store := cached.KVStore(f.keys[types.StoreKey])
	var stored [][]byte
	it := store.Iterator(nil, nil)
	for ; it.Valid(); it.Next() {
		stored = append(stored, it.Key())
	}
	require.NoError(f, it.Close())
	for _, key := range stored {
		store.Delete(key)
	}
	err := f.k.InitGenesis(cached, g)
	if keep && err == nil {
		write()
	}
	return err
}

func (f *fixture) reimport() {
	f.Helper()
	before := testutil.Dump(f.T, f.ctx, f.keys)
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(f, err)
	require.NoError(f, f.load(*g, true))
	require.Equal(f, before, testutil.Dump(f.T, f.ctx, f.keys))
}
