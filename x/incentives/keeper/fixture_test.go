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

	"github.com/terra-money/core/v2/x/alliancelp/testutil"
	"github.com/terra-money/core/v2/x/incentives/keeper"
	"github.com/terra-money/core/v2/x/incentives/types"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
	"github.com/terra-money/core/v2/x/scoring/scoringtest"
)

const program = "acme/rewards"

var (
	coins    = testutil.Coins
	gov      = testutil.Addr("gov")
	owner    = testutil.Addr("owner")
	admin    = testutil.Addr("admin")
	treasury = testutil.Addr("treasury")
	custody  = testutil.Addr("custody")
	alice    = testutil.Addr("alice")
	bob      = testutil.Addr("bob")
	carol    = testutil.Addr("carol")
	stranger = testutil.Addr("stranger")
)

type custodies struct{}

func (custodies) IsCustody(_ sdk.Context, address string) (bool, error) {
	return address == custody, nil
}

type fixture struct {
	*testing.T
	ctx    sdk.Context
	keys   map[string]*storetypes.KVStoreKey
	bank   *testutil.Bank
	pool   *testutil.CommunityPool
	scores *scoringtest.Scores
	k      *keeper.Keeper
	msg    types.MsgServer
	query  types.QueryServer
	ops    int
}

func bare(t *testing.T) *fixture {
	t.Helper()
	keys := storetypes.NewKVStoreKeys(types.StoreKey, "bank", policytypes.StoreKey)
	f := &fixture{T: t, keys: keys, scores: scoringtest.New()}
	f.ctx = sdktestutil.DefaultContextWithKeys(keys, nil, nil).WithBlockHeight(10).WithBlockTime(time.Unix(1_000, 0))
	f.bank = testutil.NewBank(runtime.NewKVStoreService(keys["bank"]))
	f.pool = &testutil.CommunityPool{Bank: f.bank}
	cdc := codectestutil.CodecOptions{}.NewCodec()
	policy := policykeeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[policytypes.StoreKey]), gov)
	require.NoError(t, policy.InitGenesis(f.ctx, *policytypes.DefaultGenesis()))
	_, err := policykeeper.NewMsgServerImpl(policy).CreateNamespace(f.ctx, &policytypes.MsgCreateNamespace{Owner: owner, Name: "acme"})
	require.NoError(t, err)
	f.k = keeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[types.StoreKey]), f.bank, f.pool, policy, custodies{}, f.scores, gov)
	f.msg, f.query = keeper.NewMsgServerImpl(f.k), keeper.NewQueryServerImpl(f.k)
	return f
}

// newFixture has a program of 5 epochs of 100 blocks that starts at height
// 100, with a notice of 10 blocks, and rewards in uaa and ubb.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := bare(t)
	require.NoError(t, f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	for _, who := range []string{alice, bob, carol, custody} {
		f.bank.Give(f.ctx, who, coins("1000000lp1,1000000lp2,1000000lp3"))
	}
	f.bank.Give(f.ctx, owner, coins("1000000000uaa,1000000000ubb,1000000ucc"))
	f.bank.Give(f.ctx, f.pool.Address().String(), coins("1000uaa"))
	f.ok(f.msg.CreateProgram(f.ctx, f.createMsg()))
	return f
}

func (f *fixture) createMsg() *types.MsgCreateProgram {
	return &types.MsgCreateProgram{
		Owner: owner, Admin: admin, Id: program, Denoms: []string{"uaa", "ubb"}, ReturnTo: treasury,
		StartHeight: 100, EpochBlocks: 100, Epochs: 5, NoticeBlocks: 10,
	}
}

func (f *fixture) gauge(lp string) uint64 {
	f.Helper()
	res, err := f.msg.AddGauge(f.ctx, &types.MsgAddGauge{Owner: owner, Program: program, LpDenom: lp, MaxBps: 10_000})
	f.ok(res, err)
	return res.Gauge
}

// weight has a cap of whole units for one unit of stake.
func weight(gauge uint64, bps uint32, limit int64) types.Weight {
	return types.Weight{Gauge: gauge, Bps: bps, Caps: []types.Cap{
		{Denom: "uaa", Amount: types.Scale.MulRaw(limit)}, {Denom: "ubb", Amount: types.Scale.MulRaw(limit)},
	}}
}

func plan(emissions string, idle uint32, weights ...types.Weight) types.Plan {
	return types.Plan{Emissions: coins(emissions), Weights: weights, IdleBps: idle}
}

func (f *fixture) schedule(p types.Plan) {
	f.Helper()
	f.ok(f.msg.SchedulePlan(f.ctx, &types.MsgSchedulePlan{Owner: owner, Program: program, Plan: p}))
}

func (f *fixture) op() string {
	f.ops++
	return fmt.Sprintf("op-%d", f.ops)
}

func (f *fixture) fund(amount string) {
	f.Helper()
	f.ok(f.msg.Fund(f.ctx, &types.MsgFund{Funder: owner, OperationId: f.op(), Program: program, Amount: coins(amount)}))
}

func (f *fixture) stakeMsg(who string, gauge uint64, n int64) *types.MsgStake {
	return &types.MsgStake{Owner: who, OperationId: f.op(), Program: program, Gauge: gauge, Amount: sdkmath.NewInt(n)}
}

func (f *fixture) stake(who string, gauge uint64, n int64) {
	f.Helper()
	f.ok(f.msg.Stake(f.ctx, f.stakeMsg(who, gauge, n)))
}

func (f *fixture) unstake(who string, gauge uint64, n int64) {
	f.Helper()
	f.ok(f.msg.Unstake(f.ctx, &types.MsgUnstake{Owner: who, OperationId: f.op(), Program: program, Gauge: gauge, Amount: sdkmath.NewInt(n)}))
}

// claim returns what was paid in uaa. Nothing to claim is zero.
func (f *fixture) claim(who string, gauge uint64) int64 {
	f.Helper()
	res, err := f.msg.Claim(f.ctx, &types.MsgClaim{Owner: who, OperationId: f.op(), Program: program, Gauge: gauge})
	if err != nil {
		require.ErrorContains(f, err, "no whole unit")
		return 0
	}
	f.sound()
	return res.Paid.AmountOf("uaa").Int64()
}

func (f *fixture) at(height int64) { f.ctx = f.ctx.WithBlockHeight(height) }

func (f *fixture) budget(denom string) types.Budget {
	f.Helper()
	res, err := f.query.Program(f.ctx, &types.QueryProgramRequest{Id: program})
	require.NoError(f, err)
	require.Zero(f, res.Backlog)
	for _, b := range res.Budgets {
		if b.Denom == denom {
			return b
		}
	}
	return types.NewBudget(program, denom)
}

func (f *fixture) held(who, denom string) int64 {
	return f.bank.GetBalance(f.ctx, sdk.MustAccAddressFromBech32(who), denom).Amount.Int64()
}

func (f *fixture) ok(_ any, err error) {
	f.Helper()
	require.NoError(f, err)
	f.sound()
}

func (f *fixture) sound() {
	f.Helper()
	msg, broken := f.k.Invariant(f.ctx)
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
