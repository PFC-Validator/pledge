package keeper_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"testing"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/ticker/keeper"
	"github.com/terra-money/core/v2/x/ticker/types"
)

func addr(name string) string {
	b := make([]byte, 20)
	copy(b, name)
	return sdk.AccAddress(b).String()
}

var gov = addr("gov")

// contracts stands in for x/wasm. Each contract counts its ticks in the store
// before it does what its behaviour says.
type contracts struct {
	store     corestore.KVStoreService
	behaviour map[string]func(ctx sdk.Context) error
	order     []string
}

func (c *contracts) HasContractInfo(_ context.Context, a sdk.AccAddress) bool {
	_, ok := c.behaviour[a.String()]
	return ok
}

func (c *contracts) count(ctx context.Context, contract string) int {
	b, err := c.store.OpenKVStore(ctx).Get([]byte("count/" + contract))
	if err != nil {
		panic(err)
	}
	return len(b)
}

func (c *contracts) Sudo(goCtx context.Context, a sdk.AccAddress, msg []byte) ([]byte, error) {
	if string(msg) != `{"tick":{}}` {
		return nil, fmt.Errorf("unknown message %s", msg)
	}
	ctx, name := sdk.UnwrapSDKContext(goCtx), a.String()
	c.order = append(c.order, name)
	if err := c.store.OpenKVStore(ctx).Set([]byte("count/"+name), make([]byte, c.count(ctx, name)+1)); err != nil {
		return nil, err
	}
	ctx.EventManager().EmitEvent(sdk.NewEvent("contract", sdk.NewAttribute("address", name)))
	return nil, c.behaviour[name](ctx)
}

func succeed(sdk.Context) error  { return nil }
func fail(sdk.Context) error     { return errors.New("contract error") }
func explode(sdk.Context) error  { panic("contract panic") }
func burn(ctx sdk.Context) error { ctx.GasMeter().ConsumeGas(1<<40, "loop"); return nil }

type fixture struct {
	*require.Assertions
	ctx  sdk.Context
	k    *keeper.Keeper
	msg  types.MsgServer
	wasm *contracts
}

func newFixture(t *testing.T) *fixture {
	f := empty(t)
	f.NoError(f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	return f
}

func empty(t *testing.T) *fixture {
	t.Helper()
	keys := storetypes.NewKVStoreKeys(types.StoreKey, "contracts")
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	wasm := &contracts{store: runtime.NewKVStoreService(keys["contracts"]), behaviour: map[string]func(sdk.Context) error{}}
	k := keeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[types.StoreKey]), wasm, gov)
	ctx := testutil.DefaultContextWithKeys(keys, map[string]*storetypes.TransientStoreKey{}, nil).WithBlockHeight(100)
	return &fixture{require.New(t), ctx, k, keeper.NewMsgServerImpl(k), wasm}
}

// params makes the budget small enough to count by hand.
func (f *fixture) params(maxGas, overhead uint64) error {
	_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: types.Params{MaxTargets: 5, MaxBlockGas: maxGas, OverheadGas: overhead}})
	return err
}

func (f *fixture) register(name string, do func(sdk.Context) error, interval, gas uint64, threshold uint32) (uint64, error) {
	f.wasm.behaviour[addr(name)] = do
	res, err := f.msg.RegisterTarget(f.ctx, &types.MsgRegisterTarget{
		Authority: gov, Contract: addr(name), IntervalBlocks: interval, GasLimit: gas, FailureThreshold: threshold, Enabled: true,
	})
	if err != nil {
		return 0, err
	}
	return res.Id, nil
}

func (f *fixture) must(id uint64, err error) uint64 { f.NoError(err); return id }

func (f *fixture) update(id, interval, gas uint64, enabled bool) error {
	_, err := f.msg.UpdateTarget(f.ctx, &types.MsgUpdateTarget{Authority: gov, Id: id, IntervalBlocks: interval, GasLimit: gas, FailureThreshold: 3, Enabled: enabled})
	return err
}

func (f *fixture) target(id uint64) types.Target {
	t, err := f.k.Targets.Get(f.ctx, id)
	f.NoError(err)
	return t
}

// blocks runs n blocks and returns the events of the last one.
func (f *fixture) blocks(n int) sdk.Events {
	for range n {
		f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + 1).WithEventManager(sdk.NewEventManager())
		f.k.EndBlocker(f.ctx)
	}
	return f.ctx.EventManager().Events()
}

func names(events sdk.Events) (out []string) {
	for _, e := range events {
		out = append(out, e.Type)
	}
	return out
}

func TestTickAtTheInterval(t *testing.T) {
	f := newFixture(t)
	id := f.must(f.register("a", succeed, 3, 1_000_000, 3))
	f.EqualValues(103, f.target(id).NextHeight)
	f.Empty(f.blocks(2))
	f.Equal([]string{"contract", "TickSucceeded"}, names(f.blocks(1)))
	f.blocks(9)
	f.Equal(4, f.wasm.count(f.ctx, addr("a")))
	got := f.target(id)
	f.EqualValues(4, got.Successes)
	f.EqualValues(115, got.NextHeight)
	f.Equal(types.Result_RESULT_SUCCESS, got.LastResult)
	f.Positive(got.LastGasUsed)
}

func TestOnlyGovernance(t *testing.T) {
	f := newFixture(t)
	id := f.must(f.register("a", succeed, 1, 1000, 1))
	thief := addr("thief")
	for _, err := range []error{
		second(f.msg.RegisterTarget(f.ctx, &types.MsgRegisterTarget{Authority: thief, Contract: addr("a"), IntervalBlocks: 1, GasLimit: 1, FailureThreshold: 1})),
		second(f.msg.UpdateTarget(f.ctx, &types.MsgUpdateTarget{Authority: thief, Id: id, IntervalBlocks: 1, GasLimit: 1, FailureThreshold: 1})),
		second(f.msg.RemoveTarget(f.ctx, &types.MsgRemoveTarget{Authority: thief, Id: id})),
		second(f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: thief, Params: types.DefaultParams()})),
	} {
		f.ErrorIs(err, pledgeway.ErrUnauthorized)
	}
}

func second[T any](_ T, err error) error { return err }

// A target that fails in any way loses its writes and events, and the targets
// before and after it are ticked in the same block.
func TestFailuresAreIsolated(t *testing.T) {
	for name, c := range map[string]struct {
		do   func(sdk.Context) error
		want types.Result
	}{
		"error": {fail, types.Result_RESULT_ERROR},
		"panic": {explode, types.Result_RESULT_PANIC},
		"gas":   {burn, types.Result_RESULT_OUT_OF_GAS},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.must(f.register("before", succeed, 1, 1_000_000, 3))
			bad := f.must(f.register("bad", c.do, 1, 1_000_000, 3))
			f.must(f.register("after", succeed, 1, 1_000_000, 3))
			for i := 1; i <= 3; i++ {
				f.wasm.order = nil
				events := names(f.blocks(1))
				f.Equal([]string{addr("before"), addr("bad"), addr("after")}, f.wasm.order)
				want := []string{"contract", "TickSucceeded", "TickFailed", "contract", "TickSucceeded"}
				if i == 3 {
					want = []string{"contract", "TickSucceeded", "TickFailed", "TickTargetSuspended", "contract", "TickSucceeded"}
				}
				f.Equal(want, events)
				f.Zero(f.wasm.count(f.ctx, addr("bad")))
				f.Equal(i, f.wasm.count(f.ctx, addr("before")))
				f.Equal(i, f.wasm.count(f.ctx, addr("after")))
				f.Equal(c.want, f.target(bad).LastResult)
				f.LessOrEqual(f.target(bad).LastGasUsed, uint64(1_000_000))
			}
			got := f.target(bad)
			f.False(got.Enabled)
			f.True(got.Suspended)
			f.Zero(got.NextHeight)
			f.blocks(5)
			f.EqualValues(3, f.target(bad).Failures)

			// Only governance starts it again, with a new count.
			f.wasm.behaviour[addr("bad")] = succeed
			f.NoError(f.update(bad, 1, 1_000_000, true))
			f.Zero(f.target(bad).ConsecutiveFailures)
			f.blocks(1)
			f.Equal(1, f.wasm.count(f.ctx, addr("bad")))
		})
	}
}

func TestSuccessResetsTheCount(t *testing.T) {
	f := newFixture(t)
	calls := 0
	id := f.must(f.register("a", func(sdk.Context) error {
		if calls++; calls%3 != 0 {
			return errors.New("not yet")
		}
		return nil
	}, 1, 1_000_000, 3))
	f.blocks(30)
	got := f.target(id)
	f.True(got.Enabled)
	f.EqualValues(20, got.Failures)
	f.EqualValues(10, got.Successes)
}

// TR10: the sum counts, whatever the intervals are.
func TestCapacity(t *testing.T) {
	f := newFixture(t)
	f.NoError(f.params(100, 5))
	first := f.must(f.register("a", succeed, 2, 70, 3))
	_, err := f.register("b", succeed, 3, 70, 3)
	f.ErrorIs(err, pledgeway.ErrLimit)
	f.NoError(f.update(first, 2, 45, true))
	b := f.must(f.register("b", succeed, 3, 45, 3))
	f.EqualValues(2, b, "a refused registration uses no ID")
	f.ErrorIs(f.params(99, 5), pledgeway.ErrLimit)
	f.ErrorIs(f.update(b, 3, 46, true), pledgeway.ErrLimit)
	f.EqualValues(45, f.target(b).GasLimit)

	// A disabled target needs no room until it is enabled again.
	f.NoError(f.update(b, 3, 45, false))
	c := f.must(f.register("c", succeed, 1, 45, 3))
	f.ErrorIs(f.update(b, 3, 45, true), pledgeway.ErrLimit)
	_, err = f.msg.RemoveTarget(f.ctx, &types.MsgRemoveTarget{Authority: gov, Id: c})
	f.NoError(err)
	f.NoError(f.update(b, 3, 45, true))
	capacity, err := f.k.CheckCapacity(f.ctx)
	f.NoError(err)
	f.EqualValues(100, capacity.ReservedGas)
}

func TestRegistration(t *testing.T) {
	f := newFixture(t)
	f.NoError(f.params(1_000_000, 1))
	id := f.must(f.register("a", succeed, 5, 1000, 3))
	_, err := f.register("a", succeed, 5, 1000, 3)
	f.ErrorIs(err, pledgeway.ErrConflict)
	_, err = f.msg.RegisterTarget(f.ctx, &types.MsgRegisterTarget{Authority: gov, Contract: addr("none"), IntervalBlocks: 1, GasLimit: 1, FailureThreshold: 1})
	f.ErrorIs(err, pledgeway.ErrNotFound)
	for _, bad := range []types.MsgRegisterTarget{
		{IntervalBlocks: 0, GasLimit: 1, FailureThreshold: 1},
		{IntervalBlocks: 1 << 63, GasLimit: 1, FailureThreshold: 1},
		{IntervalBlocks: 1, GasLimit: 0, FailureThreshold: 1},
		{IntervalBlocks: 1, GasLimit: 1 << 63, FailureThreshold: 1},
		{IntervalBlocks: 1, GasLimit: 1, FailureThreshold: 0},
		{IntervalBlocks: 1, GasLimit: 1, FailureThreshold: 1, AnchorHeight: 100},
		{IntervalBlocks: 1, GasLimit: 1, FailureThreshold: 1, AnchorHeight: -1},
	} {
		f.wasm.behaviour[addr("b")] = succeed
		bad.Authority, bad.Contract, bad.Enabled = gov, addr("b"), true
		_, err := f.msg.RegisterTarget(f.ctx, &bad)
		f.Error(err, "%+v", bad)
	}
	for i := range 4 {
		f.must(f.register(fmt.Sprint("more", i), succeed, 1, 1, 1))
	}
	_, err = f.register("sixth", succeed, 1, 1, 1)
	f.ErrorIs(err, pledgeway.ErrLimit)

	// A change keeps the anchor unless it names another.
	f.blocks(2)
	f.NoError(f.update(id, 5, 1000, false))
	f.NoError(f.update(id, 5, 1000, true))
	f.EqualValues(105, f.target(id).NextHeight)
}

// Two intervals that collide give both targets their tick at the due height,
// also after an export and import in between.
func TestRandomSchedulesSurviveRestart(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	for range 25 {
		f := newFixture(t)
		f.NoError(f.params(1_000_000, 1))
		type plan struct {
			id, interval uint64
			due, ran     int
		}
		var plans []*plan
		var log []int64
		for i := range 5 {
			p := &plan{interval: uint64(1 + r.Intn(7))}
			flaky := i%2 == 1
			p.id = f.must(f.register(fmt.Sprint("c", i), func(ctx sdk.Context) error {
				p.ran++
				log = append(log, ctx.BlockHeight())
				if flaky && p.ran%2 == 1 {
					return errors.New("flaky")
				}
				return nil
			}, p.interval, 100_000, 2))
			plans = append(plans, p)
		}
		for height := int64(101); height <= 160; height++ {
			f.blocks(1)
			for _, p := range plans {
				if uint64(height-100)%p.interval == 0 {
					p.due++
				}
				f.Equal(p.due, p.ran, "target %d at %d", p.id, height)
			}
			if r.Intn(10) == 0 {
				g, err := f.k.ExportGenesis(f.ctx)
				f.NoError(err)
				next := empty(t)
				next.wasm.behaviour = f.wasm.behaviour
				next.ctx = next.ctx.WithBlockHeight(height)
				f.NoError(next.k.InitGenesis(next.ctx, *g))
				again, err := next.k.ExportGenesis(next.ctx)
				f.NoError(err)
				f.Equal(g, again)
				f = next
			}
		}
	}
}

func TestGenesisRefusesInconsistentState(t *testing.T) {
	good := func() types.GenesisState {
		return types.GenesisState{Params: types.Params{MaxTargets: 2, MaxBlockGas: 100, OverheadGas: 5}, NextId: 3, Targets: []types.Target{
			{Id: 1, Contract: addr("a"), IntervalBlocks: 5, AnchorHeight: 10, GasLimit: 45, FailureThreshold: 2, Enabled: true, NextHeight: 105},
			{Id: 2, Contract: addr("b"), IntervalBlocks: 5, AnchorHeight: 10, GasLimit: 45, FailureThreshold: 1, Suspended: true, ConsecutiveFailures: 1, Failures: 1, LastHeight: 95, LastResult: types.Result_RESULT_PANIC},
		}}
	}
	f := empty(t)
	f.wasm.behaviour = map[string]func(sdk.Context) error{addr("a"): succeed, addr("b"): succeed}
	f.NoError(f.k.InitGenesis(f.ctx, good()))
	for name, change := range map[string]func(*types.GenesisState){
		"capacity":        func(g *types.GenesisState) { g.Targets[0].GasLimit = 96 },
		"repeated ID":     func(g *types.GenesisState) { g.Targets[1].Id = 1 },
		"next ID":         func(g *types.GenesisState) { g.NextId = 2 },
		"same contract":   func(g *types.GenesisState) { g.Targets[1].Contract = addr("a") },
		"off schedule":    func(g *types.GenesisState) { g.Targets[0].NextHeight = 106 },
		"enabled failure": func(g *types.GenesisState) { g.Targets[1].Enabled, g.Targets[1].NextHeight = true, 105 },
		"no result":       func(g *types.GenesisState) { g.Targets[1].LastResult = 0 },
		"unknown result":  func(g *types.GenesisState) { g.Targets[1].LastResult = 9 },
		"future":          func(g *types.GenesisState) { g.Targets[1].LastHeight = 101 },
		"no contract":     func(g *types.GenesisState) { g.Targets[0].Contract = addr("c") },
		"too many":        func(g *types.GenesisState) { g.Params.MaxTargets = 1 },
	} {
		g := good()
		change(&g)
		f := empty(t)
		f.wasm.behaviour = map[string]func(sdk.Context) error{addr("a"): succeed, addr("b"): succeed}
		f.Error(f.k.InitGenesis(f.ctx, g), name)
	}
}

func TestQueries(t *testing.T) {
	f := newFixture(t)
	id := f.must(f.register("a", succeed, 5, 1000, 3))
	q := keeper.NewQueryServerImpl(f.k)
	all, err := q.Targets(f.ctx, &types.QueryTargetsRequest{})
	f.NoError(err)
	f.Len(all.Targets, 1)
	f.EqualValues(101_000, all.Capacity.ReservedGas)
	one, err := q.Target(f.ctx, &types.QueryTargetRequest{Id: id})
	f.NoError(err)
	f.Equal(all.Targets[0], one.Target)
	_, err = q.Target(f.ctx, &types.QueryTargetRequest{Id: 9})
	f.Error(err)
	_, err = f.k.Targets.Get(f.ctx, 9)
	f.ErrorIs(err, collections.ErrNotFound)
}
