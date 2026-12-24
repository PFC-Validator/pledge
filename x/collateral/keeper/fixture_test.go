package keeper_test

import (
	"context"
	"encoding/hex"
	"errors"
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

	"github.com/terra-money/core/v2/x/collateral/keeper"
	"github.com/terra-money/core/v2/x/collateral/types"
	intentstypes "github.com/terra-money/core/v2/x/intents/types"
	operationalrisktypes "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

const (
	usd   = "utest"
	vault = "acme/vault"
	r1    = "acme/r1"
)

var (
	owner    = account("owner")
	funder   = account("funder")
	supplier = account("supplier")
	stranger = account("stranger")
	executor = account("executor")
	blocked  = account("blocked")
	gov      = account("gov")

	escrow = authtypes.NewModuleAddress(types.ModuleName)
)

func account(name string) string {
	return sdk.AccAddress(append([]byte(name), make([]byte, 20-len(name))...)).String()
}

func addr(s string) sdk.AccAddress { return sdk.MustAccAddressFromBech32(s) }

func n(v int64) sdkmath.Int { return sdkmath.NewInt(v) }

func coin(v int64) sdk.Coin { return sdk.NewInt64Coin(usd, v) }

// fakeBank keeps balances in a store of its own, so that a cached context
// discards them as it does the real bank's.
// openRisk has no registered scopes.
type openRisk struct{ expected.OperationalRisk }

func (openRisk) AuthorizeAndConsume(sdk.Context, operationalrisktypes.Request) (operationalrisktypes.Operation, bool, error) {
	return operationalrisktypes.Operation{}, false, nil
}

type fakeBank struct {
	balances collections.Map[collections.Pair[string, string], sdkmath.Int]

	fail     error          // returned by the next sends, after they moved funds
	disabled bool           // SendEnabled is off
	short    int64          // how much less than sent arrives
	redirect sdk.AccAddress // where a send restriction sends the funds
	hook     func(ctx sdk.Context) error
}

func newFakeBank(store corestore.KVStoreService) *fakeBank {
	sb := collections.NewSchemaBuilder(store)
	b := &fakeBank{balances: collections.NewMap(sb, collections.NewPrefix(1), "balances",
		collections.PairKeyCodec(collections.StringKey, collections.StringKey), sdk.IntValue)}
	if _, err := sb.Build(); err != nil {
		panic(err)
	}
	return b
}

func (b *fakeBank) GetBalance(ctx context.Context, a sdk.AccAddress, denom string) sdk.Coin {
	v, err := b.balances.Get(ctx, collections.Join(a.String(), denom))
	if errors.Is(err, collections.ErrNotFound) {
		return sdk.NewCoin(denom, sdkmath.ZeroInt())
	} else if err != nil {
		panic(err)
	}
	return sdk.NewCoin(denom, v)
}

func (b *fakeBank) SpendableCoin(ctx context.Context, a sdk.AccAddress, denom string) sdk.Coin {
	return b.GetBalance(ctx, a, denom)
}
func (b *fakeBank) HasSupply(context.Context, string) bool { return true }
func (b *fakeBank) BlockedAddr(a sdk.AccAddress) bool      { return a.String() == blocked }
func (b *fakeBank) add(ctx context.Context, a sdk.AccAddress, c sdk.Coin) {
	if err := b.balances.Set(ctx, collections.Join(a.String(), c.Denom), b.GetBalance(ctx, a, c.Denom).Amount.Add(c.Amount)); err != nil {
		panic(err)
	}
}

func (b *fakeBank) IsSendEnabledCoins(context.Context, ...sdk.Coin) error {
	if b.disabled {
		return errors.New("sends are disabled")
	}
	return nil
}

func (b *fakeBank) SendCoins(ctx context.Context, from, to sdk.AccAddress, amt sdk.Coins) error {
	if b.hook != nil {
		if err := b.hook(sdk.UnwrapSDKContext(ctx)); err != nil {
			return err
		}
	}
	if b.redirect != nil {
		to = b.redirect
	}
	for _, c := range amt {
		if b.GetBalance(ctx, from, c.Denom).Amount.LT(c.Amount) {
			return errors.New("insufficient funds")
		}
		b.add(ctx, from, sdk.Coin{Denom: c.Denom, Amount: c.Amount.Neg()})
		b.add(ctx, to, sdk.Coin{Denom: c.Denom, Amount: c.Amount.SubRaw(b.short)})
	}
	return b.fail
}

func (b *fakeBank) SendCoinsFromAccountToModule(ctx context.Context, from sdk.AccAddress, module string, amt sdk.Coins) error {
	return b.SendCoins(ctx, from, authtypes.NewModuleAddress(module), amt)
}

// The real keeper refuses a blocked recipient here. This one does not, so the
// tests show that the module checks for itself.
func (b *fakeBank) SendCoinsFromModuleToAccount(ctx context.Context, module string, to sdk.AccAddress, amt sdk.Coins) error {
	return b.SendCoins(ctx, authtypes.NewModuleAddress(module), to, amt)
}

// fakePolicy allows everything unless told otherwise, and writes down what it
// charged in a store of its own.
type fakePolicy struct {
	expected.Policy
	charged collections.Map[string, sdkmath.Int]
	scopes  collections.Map[string, string] // by scope, who may write its rules

	owners  map[string]string
	granted map[string]bool // "principal action"
	refuse  error
	reasons []string
	last    policytypes.Action
}

func newFakePolicy(store corestore.KVStoreService) *fakePolicy {
	sb := collections.NewSchemaBuilder(store)
	p := &fakePolicy{
		charged: collections.NewMap(sb, collections.NewPrefix(1), "charged", collections.StringKey, sdk.IntValue),
		scopes:  collections.NewMap(sb, collections.NewPrefix(2), "scopes", collections.StringKey, collections.StringValue),
		owners:  map[string]string{"acme": owner, "other": stranger}, granted: map[string]bool{},
	}
	if _, err := sb.Build(); err != nil {
		panic(err)
	}
	return p
}

func (p *fakePolicy) NamespaceOwner(_ sdk.Context, namespace string) (sdk.AccAddress, error) {
	if o, ok := p.owners[namespace]; ok {
		return addr(o), nil
	}
	return nil, pledgeway.ErrNotFound.Wrap(namespace)
}

func (p *fakePolicy) ClaimScope(ctx sdk.Context, scope string, owner sdk.AccAddress) error {
	if err := p.scopes.Set(ctx, scope, owner.String()); err != nil {
		return err
	}
	return p.refuse
}

func (p *fakePolicy) Evaluate(_ sdk.Context, a policytypes.Action) (policytypes.Decision, error) {
	p.last = a
	if err := a.Validate(); err != nil {
		return policytypes.Decision{}, err
	}
	d := policytypes.Decision{Outcome: policytypes.Outcome_OUTCOME_ALLOW, Granted: p.granted[a.Principal+" "+a.Action]}
	if errors.Is(p.refuse, pledgeway.ErrHeld) {
		d.Outcome = policytypes.Outcome_OUTCOME_HOLD
	} else if p.refuse != nil {
		d.Outcome = policytypes.Outcome_OUTCOME_DENY
	}
	if p.refuse != nil {
		d.Reasons = p.reasons
	}
	return d, nil
}

func (p *fakePolicy) Authorize(ctx sdk.Context, a policytypes.Action) (policytypes.Decision, error) {
	d, err := p.Evaluate(ctx, a)
	if err != nil {
		return d, err
	}
	if has, err := p.charged.Has(ctx, a.Operation); err != nil || has {
		return d, errors.New("operation " + a.Operation + " was charged before")
	}
	if err := p.charged.Set(ctx, a.Operation, a.Amount); err != nil {
		return d, err
	}
	return d, p.refuse
}

// fakeGuard stands for x/obligations.
type fakeGuard struct{ refuse error }

func (g *fakeGuard) CanRelease(sdk.Context, types.Reservation) error { return g.refuse }

type fixture struct {
	*testing.T
	ctx    sdk.Context
	keys   map[string]*storetypes.KVStoreKey
	bank   *fakeBank
	policy *fakePolicy
	guard  *fakeGuard
	k      *keeper.Keeper
	msg    types.MsgServer
	query  types.QueryServer
	ops    int
}

// bare is a keeper without state.
func bare(t *testing.T) *fixture {
	t.Helper()
	keys := storetypes.NewKVStoreKeys(types.StoreKey, "bank", "policy")
	f := &fixture{T: t, keys: keys, guard: &fakeGuard{}}
	f.ctx = testutil.DefaultContextWithKeys(keys, nil, nil).WithBlockHeight(10).WithBlockTime(time.Unix(1_000, 0))
	f.bank = newFakeBank(runtime.NewKVStoreService(keys["bank"]))
	f.policy = newFakePolicy(runtime.NewKVStoreService(keys["policy"]))
	cdc := codectestutil.CodecOptions{}.NewCodec()
	f.k = keeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[types.StoreKey]), f.bank, f.policy, openRisk{}, gov)
	f.k.RegisterHandler(expected.HandlerFund, f.guard)
	f.msg, f.query = keeper.NewMsgServerImpl(f.k), keeper.NewQueryServerImpl(f.k)
	return f
}

// newFixture has an empty vault and an owner and a funder with money.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := bare(t)
	require.NoError(t, f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	f.bank.add(f.ctx, addr(owner), coin(1_000_000))
	f.bank.add(f.ctx, addr(funder), coin(1_000_000))
	f.ok(f.msg.CreateVault(f.ctx, f.vaultMsg()))
	return f
}

func (f *fixture) vaultMsg() *types.MsgCreateVault {
	return &types.MsgCreateVault{
		Owner: owner, Id: vault, Funders: []string{funder}, Denoms: []string{usd, "other"},
		Handlers: []string{expected.HandlerFund, expected.HandlerGuarantee, "nobody.home"}, Backend: types.Backend_BACKEND_ESCROW,
	}
}

func (f *fixture) reserveMsg(id string, amount int64) *types.MsgReserve {
	return &types.MsgReserve{
		Signer: owner, Id: id, Vault: vault, Amount: coin(amount), Beneficiary: supplier, Purpose: "acme/invoice-1",
		Handler: expected.HandlerFund, Expires: pledgeway.Deadline{Height: 100},
	}
}

func (f *fixture) guaranteeMsg(id string, amount int64) *types.MsgReserve {
	m := f.reserveMsg(id, amount)
	m.Handler, m.AllowPartial = expected.HandlerGuarantee, true
	return m
}

func (f *fixture) consumeReq(id, op string, amount int64) expected.ConsumeRequest {
	return expected.ConsumeRequest{
		Handler: expected.HandlerFund, Reservation: id, Operation: op, Vault: vault, Beneficiary: supplier,
		Denom: usd, Amount: n(amount), Principal: owner, Signer: executor,
	}
}

func (f *fixture) op() string {
	f.ops++
	return "op-" + sdkmath.NewInt(int64(f.ops)).String()
}

func (f *fixture) deposit(amount int64) {
	f.Helper()
	f.ok(f.msg.Deposit(f.ctx, &types.MsgDeposit{Depositor: funder, OperationId: f.op(), Vault: vault, Amount: coin(amount)}))
}

func (f *fixture) claim(id, claim string, amount int64) {
	f.Helper()
	f.ok(f.msg.OpenClaim(f.ctx, &types.MsgOpenClaim{Beneficiary: supplier, Reservation: id, ClaimId: claim, Amount: n(amount)}))
}

// ok requires success and that the invariant holds afterwards.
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
	before := f.dump()
	_, err := do()
	require.Error(f, err)
	if want != nil {
		require.ErrorIs(f, err, want)
	}
	require.Equal(f, before, f.dump(), "a refused operation left writes behind")
	f.sound()
}

// dump lists every key and value of every store.
func (f *fixture) dump() []string {
	var out []string
	for _, name := range []string{types.StoreKey, "bank", "policy"} {
		it := f.ctx.KVStore(f.keys[name]).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			out = append(out, name+" "+hex.EncodeToString(it.Key())+"="+hex.EncodeToString(it.Value()))
		}
		require.NoError(f, it.Close())
	}
	return out
}

func (f *fixture) available() int64 {
	f.Helper()
	res, err := f.query.Available(f.ctx, &types.QueryAvailableRequest{Vault: vault, Denom: usd})
	require.NoError(f, err)
	require.Equal(f, res.Credited.Sub(res.Reserved), res.Available)
	return res.Available.Int64()
}

func (f *fixture) balance(a string) int64 {
	return f.bank.GetBalance(f.ctx, addr(a), usd).Amount.Int64()
}

func (f *fixture) reservation(id string) types.Reservation {
	f.Helper()
	r, err := f.k.GetReservation(f.ctx, id)
	require.NoError(f, err)
	return r
}

func (f *fixture) at(height int64) { f.ctx = f.ctx.WithBlockHeight(height) }

func (f *fixture) intent(id, claim string, amount int64) intentstypes.Intent {
	payload, err := (&types.GuaranteePayload{Reservation: id, ClaimId: claim, Beneficiary: supplier}).Marshal()
	require.NoError(f, err)
	return intentstypes.Intent{Id: "i", Doc: intentstypes.IntentDoc{Principal: owner, Denom: usd, Quantity: n(amount), Payload: payload}}
}

func (f *fixture) fill(i intentstypes.Intent) ([]pledgeway.EffectRef, error) {
	return f.k.GuaranteeHandler().Fill(f.ctx, i, expected.FillRequest{FillID: "f", Executor: executor, Quantity: i.Doc.Quantity})
}
