package keeper_test

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"testing"
	"time"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	sdkmath "cosmossdk.io/math"
	codectestutil "github.com/cosmos/cosmos-sdk/codec/testutil"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	collateralkeeper "github.com/terra-money/core/v2/x/collateral/keeper"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/jobs/keeper"
	"github.com/terra-money/core/v2/x/jobs/types"
	operationalriskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	operationalrisk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

const (
	usd      = "utestusd"
	vault    = "dao/main"
	rewards  = "dao/rewards"
	pool     = "dao/pool"
	clock    = "dao/weekly"
	ledger   = "dao/power"
	scripted = "test.scripted"
)

var (
	stores = []string{types.StoreKey, collateral.StoreKey, policy.StoreKey, operationalrisk.StoreKey, "bank"}

	owner    = account("owner")
	alice    = account("alice")
	bob      = account("bob")
	keeper1  = account("keeper1")
	keeper2  = account("keeper2")
	guardian = account("guardian")
	recovery = account("recovery")
	gov      = account("gov")
	module   = authtypes.NewModuleAddress(types.ModuleName).String()

	errBank   = errors.New("bank send failed")
	errScript = errors.New("the script failed")
)

func account(name string) string { return sdk.AccAddress(pledgeway.Hash([]byte(name))[:20]).String() }

func addr(s string) sdk.AccAddress { return sdk.MustAccAddressFromBech32(s) }

// bank is a fake that keeps balances in its own store, so that a cached
// context discards them as it does the real bank's.
type bank struct {
	expected.Bank
	balances collections.Map[string, sdkmath.Int]
	fail     error
	blocked  string
	hook     func(sdk.Context)
}

func newBank(store corestore.KVStoreService) *bank {
	sb := collections.NewSchemaBuilder(store)
	b := &bank{balances: collections.NewMap(sb, collections.NewPrefix(1), "balances", collections.StringKey, sdk.IntValue)}
	if _, err := sb.Build(); err != nil {
		panic(err)
	}
	return b
}

func (b *bank) GetBalance(ctx context.Context, a sdk.AccAddress, denom string) sdk.Coin {
	v, err := b.balances.Get(ctx, a.String())
	if err != nil {
		v = sdkmath.ZeroInt()
	}
	return sdk.NewCoin(denom, v)
}
func (b *bank) BlockedAddr(a sdk.AccAddress) bool                     { return a.String() == b.blocked }
func (b *bank) IsSendEnabledCoins(context.Context, ...sdk.Coin) error { return nil }

func (b *bank) move(ctx context.Context, from, to sdk.AccAddress, amount sdk.Coins) error {
	c := amount[0]
	if b.GetBalance(ctx, from, c.Denom).IsLT(c) {
		return errors.New("insufficient funds")
	}
	if err := errors.Join(b.balances.Set(ctx, from.String(), b.GetBalance(ctx, from, c.Denom).Sub(c).Amount),
		b.balances.Set(ctx, to.String(), b.GetBalance(ctx, to, c.Denom).Add(c).Amount)); err != nil {
		return err
	}
	if b.hook != nil {
		b.hook(sdk.UnwrapSDKContext(ctx))
	}
	return b.fail
}

func (b *bank) SendCoinsFromAccountToModule(ctx context.Context, from sdk.AccAddress, name string, amt sdk.Coins) error {
	return b.move(ctx, from, authtypes.NewModuleAddress(name), amt)
}

func (b *bank) SendCoinsFromModuleToAccount(ctx context.Context, name string, to sdk.AccAddress, amt sdk.Coins) error {
	return b.move(ctx, authtypes.NewModuleAddress(name), to, amt)
}

type accounts struct{}

func (accounts) GetModuleAccount(_ context.Context, name string) sdk.ModuleAccountI {
	return authtypes.NewEmptyModuleAccount(name)
}

// script is a handler that does what a test tells it to. By default it is done
// after one unit.
type script struct {
	run    func(sdk.Context, expected.JobRequest) (expected.JobProgress, error)
	missed func(sdk.Context, expected.JobRequest) ([]pledgeway.EffectRef, error)
	calls  []expected.JobRequest
}

func (s *script) Validate(sdk.Context, types.Job) error { return nil }
func (s *script) Run(ctx sdk.Context, req expected.JobRequest) (expected.JobProgress, error) {
	s.calls = append(s.calls, req)
	if s.run != nil {
		return s.run(ctx, req)
	}
	return expected.JobProgress{Work: 1, Done: true}, nil
}
func (s *script) Missed(ctx sdk.Context, req expected.JobRequest) ([]pledgeway.EffectRef, error) {
	if s.missed != nil {
		return s.missed(ctx, req)
	}
	return nil, nil
}
func (s *script) CanRelease(sdk.Context, types.Job, string) error { return nil }

// fixture runs the real policy and collateral keepers around the module.
type fixture struct {
	*testing.T
	ctx    sdk.Context
	keys   map[string]*storetypes.KVStoreKey
	bank   *bank
	policy *policykeeper.Keeper
	vaults *collateralkeeper.Keeper
	script *script
	k      *keeper.Keeper
	msg    types.MsgServer
	query  types.QueryServer
}

func bare(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{T: t, keys: storetypes.NewKVStoreKeys(stores...), script: &script{}}
	f.ctx = testutil.DefaultContextWithKeys(f.keys, nil, nil).WithChainID("Pledgeway-1").WithBlockHeight(1).WithBlockTime(time.Unix(1_000, 0))
	cdc := codectestutil.CodecOptions{}.NewCodec()
	at := func(name string) corestore.KVStoreService { return runtime.NewKVStoreService(f.keys[name]) }
	f.bank = newBank(at("bank"))
	f.policy = policykeeper.NewKeeper(cdc, at(policy.StoreKey), gov)
	f.vaults = collateralkeeper.NewKeeper(cdc, at(collateral.StoreKey), f.bank, f.policy,
		operationalriskkeeper.NewKeeper(cdc, at(operationalrisk.StoreKey), f.policy, gov).For(collateral.ModuleName, 1), gov)
	f.k = keeper.NewKeeper(cdc, at(types.StoreKey), accounts{}, f.bank, f.policy, f.vaults, gov)
	f.k.RegisterHandler(scripted, f.script)
	f.vaults.RegisterHandler(expected.HandlerJobPay, f.k)
	f.msg, f.query = keeper.NewMsgServerImpl(f.k), keeper.NewQueryServerImpl(f.k)
	return f
}

// newFixture has a clock with epochs of 100 blocks from height 100 and the
// cutoff 20 blocks in, a ledger on it, and two funded reservations.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := bare(t)
	require.NoError(t, f.policy.InitGenesis(f.ctx, *policy.DefaultGenesis()))
	require.NoError(t, f.vaults.InitGenesis(f.ctx, *collateral.DefaultGenesis()))
	require.NoError(t, f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	names := policykeeper.NewMsgServerImpl(f.policy)
	for name, who := range map[string]string{"dao": owner, "alice": alice} {
		_, err := names.CreateNamespace(f.ctx, &policy.MsgCreateNamespace{Owner: who, Name: name})
		require.NoError(t, err)
	}
	require.NoError(t, f.bank.balances.Set(f.ctx, owner, sdkmath.NewInt(10_000)))
	m := collateralkeeper.NewMsgServerImpl(f.vaults)
	_, err := m.CreateVault(f.ctx, &collateral.MsgCreateVault{
		Owner: owner, Id: vault, Denoms: []string{usd}, Handlers: []string{expected.HandlerJobPay, expected.HandlerSettle}, Backend: collateral.Backend_BACKEND_ESCROW,
	})
	require.NoError(t, err)
	_, err = m.Deposit(f.ctx, &collateral.MsgDeposit{Depositor: owner, OperationId: "fund", Vault: vault, Amount: sdk.NewInt64Coin(usd, 10_000)})
	require.NoError(t, err)
	require.NoError(t, f.reserve(rewards, 100))
	require.NoError(t, f.reserve(pool, 3_000))
	_, err = f.msg.CreateClock(f.ctx, &types.MsgCreateClock{Owner: owner, Id: clock, Unit: types.Unit_UNIT_HEIGHT, Start: 100, Length: 100, CutoffAfter: 20})
	require.NoError(t, err)
	_, err = f.msg.CreateLedger(f.ctx, &types.MsgCreateLedger{Owner: owner, Id: ledger, Clock: clock})
	require.NoError(t, err)
	return f
}

func (f *fixture) reserve(id string, amount int64) error {
	return f.vaults.Reserve(f.ctx, &collateral.MsgReserve{
		Signer: owner, Id: id, Vault: vault, Amount: sdk.NewInt64Coin(usd, amount), Beneficiary: module, Purpose: "jobs",
		Handler: expected.HandlerJobPay, Expires: pledgeway.Deadline{Height: 100_000}, AllowPartial: true,
	})
}

func (f *fixture) release(id string) error {
	_, err := f.vaults.Release(f.ctx, &collateral.MsgRelease{Owner: owner, Reservation: id})
	return err
}

// at moves the chain to a height.
func (f *fixture) at(height int64) {
	f.ctx = f.ctx.WithBlockHeight(height).WithBlockTime(time.Unix(1_000+height, 0))
}

func (f *fixture) weigh(weights ...any) *types.MsgSetWeightsResponse {
	f.Helper()
	res, err := f.msg.SetWeights(f.ctx, &types.MsgSetWeights{Owner: owner, Ledger: ledger, Weights: members(weights...)})
	require.NoError(f, err)
	return res
}

func members(weights ...any) (list []types.MemberWeight) {
	for pair := range slices.Chunk(weights, 2) {
		list = append(list, types.MemberWeight{Member: pair[0].(string), Weight: sdkmath.NewInt(int64(pair[1].(int)))})
	}
	return list
}

type marshaler interface{ Marshal() ([]byte, error) }

func (f *fixture) encode(m marshaler) []byte {
	b, err := m.Marshal()
	require.NoError(f, err)
	return b
}

// terms open 30 blocks into an epoch, close at its end, and pay ten.
func (f *fixture) terms(handler string, change func(*types.Terms)) types.Terms {
	t := types.Terms{
		Clock: clock, Handler: handler, OpenAfter: 30, CloseAfter: 100, MissedRule: types.MissedRule_MISSED_RULE_FALLBACK,
		MaxEpochs: 3, MaxWork: 10, MaxGas: 1_000_000, Reward: sdkmath.NewInt(10),
	}
	switch handler {
	case expected.HandlerVote:
		t.Payload = f.encode(&types.VotePlan{Ledger: ledger, Choice: "yes", FallbackChoice: "abstain"})
	case expected.HandlerShare:
		t.Payload = f.encode(&types.SharePlan{Ledger: ledger, Reservation: pool, Amount: sdkmath.NewInt(1_000), ClaimFor: 250})
	}
	if change != nil {
		change(&t)
	}
	return t
}

func (f *fixture) create(id string, t types.Terms) error {
	m := &types.MsgCreateJob{Owner: owner, Id: id, Terms: t}
	if t.Reward.IsPositive() {
		m.RewardReservation = rewards
	}
	_, err := f.msg.CreateJob(f.ctx, m)
	return err
}

func (f *fixture) run(who, job string, epoch uint64) (*types.MsgRunJobResponse, error) {
	return f.msg.RunJob(f.ctx, &types.MsgRunJob{Keeper: who, Job: job, Epoch: epoch})
}

func (f *fixture) runs(who, job string, epoch uint64) *types.MsgRunJobResponse {
	f.Helper()
	res, err := f.run(who, job, epoch)
	require.NoError(f, err)
	return res
}

func (f *fixture) job(id string) types.Job {
	f.Helper()
	j, err := f.k.GetJob(f.ctx, id)
	require.NoError(f, err)
	return j
}

func (f *fixture) balance(who string) int64 {
	return f.bank.GetBalance(f.ctx, addr(who), usd).Amount.Int64()
}

// events counts the events of a type so far.
func (f *fixture) events(name string) (n int) {
	for _, e := range f.ctx.EventManager().Events() {
		if e.Type == name {
			n++
		}
	}
	return n
}

func (f *fixture) dump() []string {
	var out []string
	for _, name := range stores {
		it := f.ctx.KVStore(f.keys[name]).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			out = append(out, name+" "+hex.EncodeToString(it.Key())+"="+hex.EncodeToString(it.Value()))
		}
		require.NoError(f, it.Close())
	}
	return out
}

// refused requires that do fails with want and leaves every store and the
// events as they were, although the context is not discarded.
func (f *fixture) refused(want error, do func() error) {
	f.Helper()
	before, events := f.dump(), len(f.ctx.EventManager().Events())
	err := do()
	require.Error(f, err)
	if want != nil {
		require.ErrorIs(f, err, want)
	}
	require.Equal(f, before, f.dump(), "a refused operation left writes behind")
	require.Len(f, f.ctx.EventManager().Events(), events)
}

// restart exports the modules, imports them into an empty chain and requires
// the same state there. It returns the new chain.
func (f *fixture) restart() *fixture {
	f.Helper()
	g := bare(f.T)
	g.ctx = f.ctx.WithMultiStore(g.ctx.MultiStore())
	require.NoError(f, f.bank.balances.Walk(f.ctx, nil, func(a string, v sdkmath.Int) (bool, error) { return false, g.bank.balances.Set(g.ctx, a, v) }))
	p, err := f.policy.ExportGenesis(f.ctx)
	require.NoError(f, err)
	require.NoError(f, g.policy.InitGenesis(g.ctx, *p))
	c, err := f.vaults.ExportGenesis(f.ctx)
	require.NoError(f, err)
	require.NoError(f, g.vaults.InitGenesis(g.ctx, *c))
	j, err := f.k.ExportGenesis(f.ctx)
	require.NoError(f, err)
	require.NoError(f, g.k.InitGenesis(g.ctx, *j))
	require.Equal(f, f.dump(), g.dump())
	return g
}
