package keeper_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/agents/keeper"
	"github.com/terra-money/core/v2/x/agents/types"
	collateralkeeper "github.com/terra-money/core/v2/x/collateral/keeper"
	collateraltypes "github.com/terra-money/core/v2/x/collateral/types"
	intentskeeper "github.com/terra-money/core/v2/x/intents/keeper"
	intentstypes "github.com/terra-money/core/v2/x/intents/types"
	operationalriskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	operationalrisktypes "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

const (
	chainID   = "Pledgeway-1"
	usd       = "utusd"
	treasury  = "acme/treasury"
	payType   = "acme/payment"
	partType  = "acme/stream"
	looseType = "acme/loose"
	payer     = "test.pay"
	loose     = "test.loose"
	authority = "authority"
)

var errBank = errors.New("bank send failed")

type account struct {
	key  *secp256k1.PrivKey
	addr string
}

func newAccount(name string) account {
	key := secp256k1.GenPrivKeyFromSecret([]byte(name))
	return account{key, sdk.AccAddress(key.PubKey().Address()).String()}
}

// bank keeps balances in a store, so that a discarded context discards them.
type bank struct {
	balances collections.Map[collections.Pair[string, string], sdkmath.Int]
	fail     error
}

func newBank(store corestore.KVStoreService) *bank {
	sb := collections.NewSchemaBuilder(store)
	b := &bank{balances: collections.NewMap(sb, collections.NewPrefix(1), "balances",
		collections.PairKeyCodec(collections.StringKey, collections.StringKey), sdk.IntValue)}
	if _, err := sb.Build(); err != nil {
		panic(err)
	}
	return b
}

func (b *bank) GetBalance(ctx context.Context, a sdk.AccAddress, denom string) sdk.Coin {
	v, err := b.balances.Get(ctx, collections.Join(a.String(), denom))
	if err != nil {
		v = sdkmath.ZeroInt()
	}
	return sdk.NewCoin(denom, v)
}

func (b *bank) SpendableCoin(ctx context.Context, a sdk.AccAddress, denom string) sdk.Coin {
	return b.GetBalance(ctx, a, denom)
}
func (*bank) HasSupply(context.Context, string) bool                { return true }
func (*bank) BlockedAddr(sdk.AccAddress) bool                       { return false }
func (*bank) IsSendEnabledCoins(context.Context, ...sdk.Coin) error { return nil }

func (b *bank) set(ctx context.Context, a sdk.AccAddress, denom string, v sdkmath.Int) {
	if err := b.balances.Set(ctx, collections.Join(a.String(), denom), v); err != nil {
		panic(err)
	}
}

func (b *bank) SendCoins(ctx context.Context, from, to sdk.AccAddress, amt sdk.Coins) error {
	for _, c := range amt {
		have := b.GetBalance(ctx, from, c.Denom).Amount
		if have.LT(c.Amount) {
			return errors.New("insufficient funds")
		}
		b.set(ctx, from, c.Denom, have.Sub(c.Amount))
		b.set(ctx, to, c.Denom, b.GetBalance(ctx, to, c.Denom).Amount.Add(c.Amount))
	}
	return b.fail
}

func (b *bank) SendCoinsFromAccountToModule(ctx context.Context, from sdk.AccAddress, module string, amt sdk.Coins) error {
	return b.SendCoins(ctx, from, authtypes.NewModuleAddress(module), amt)
}

func (b *bank) SendCoinsFromModuleToAccount(ctx context.Context, module string, to sdk.AccAddress, amt sdk.Coins) error {
	return b.SendCoins(ctx, authtypes.NewModuleAddress(module), to, amt)
}

// releasable lets any reservation be released.
type releasable struct{ _ byte }

func (*releasable) CanRelease(sdk.Context, collateraltypes.Reservation) error { return nil }

// pay is an intent handler that pays from the reservation its payload names.
// The fields make it misbehave.
type pay struct {
	collateral expected.Collateral
	// swap replaces the request a nested call makes.
	swap func(*expected.ConsumeRequest)
	// instead replaces the payment.
	instead func(sdk.Context, intentstypes.Intent, expected.FillRequest) error
	// opening runs while an intent opens.
	opening func(sdk.Context, intentstypes.Intent) error
}

func (h *pay) Open(ctx sdk.Context, i intentstypes.Intent) error {
	if h.opening != nil {
		return h.opening(ctx, i)
	}
	return nil
}
func (h *pay) Closed(sdk.Context, intentstypes.Intent) error { return nil }

func (h *pay) request(i intentstypes.Intent, req expected.FillRequest) expected.ConsumeRequest {
	var p collateraltypes.GuaranteePayload
	if err := pledgeway.DecodeCanonical(i.Doc.Payload, &p); err != nil {
		panic(err)
	}
	return expected.ConsumeRequest{
		Handler: payer, Reservation: p.Reservation, Operation: i.Id + "." + req.FillID, Vault: treasury,
		Beneficiary: p.Beneficiary, Denom: i.Doc.Denom, Amount: req.Quantity, Principal: i.Doc.Principal, Signer: req.Executor,
	}
}

func (h *pay) Fill(ctx sdk.Context, i intentstypes.Intent, req expected.FillRequest) ([]pledgeway.EffectRef, error) {
	if h.instead != nil {
		return nil, h.instead(ctx, i, req)
	}
	r := h.request(i, req)
	if h.swap != nil {
		h.swap(&r)
	}
	receipt, err := h.collateral.Consume(ctx, r)
	if err != nil {
		return nil, err
	}
	return []pledgeway.EffectRef{receipt.Effect}, nil
}

// signedIntents gives the real x/intents keeper the method that
// types.Intents asks for. It calls authorize and then submits with the
// principal's real signature, so everything else is what the chain runs.
type signedIntents struct {
	*intentskeeper.Keeper
	principals map[string]*secp256k1.PrivKey
}

func (s signedIntents) SubmitAuthorized(ctx sdk.Context, doc intentstypes.IntentDoc, authorize func(sdk.Context, string) error) (string, bool, error) {
	b, id, err := doc.SigningBytes()
	if err != nil {
		return "", false, err
	}
	if has, err := s.Intents.Has(ctx, id); err != nil || has {
		return id, has, err
	}
	params, err := s.Params.Get(ctx)
	if err != nil {
		return "", false, err
	}
	if err := doc.Validate(params); err != nil {
		return "", false, err
	}
	if err := authorize(ctx, id); err != nil {
		return "", false, err
	}
	key := s.principals[doc.Principal]
	sig, err := key.Sign(b)
	if err != nil {
		return "", false, err
	}
	return s.Submit(ctx, &intentstypes.MsgSubmitIntent{Submitter: doc.Principal, Doc: doc, PublicKey: key.PubKey().Bytes(), Signature: sig})
}

type fixture struct {
	*testing.T
	ctx        sdk.Context
	k          *keeper.Keeper
	msg        types.MsgServer
	query      types.QueryServer
	policy     expected.Policy
	rules      policytypes.MsgServer
	budgets    policytypes.QueryServer
	intents    *intentskeeper.Keeper
	collateral *collateralkeeper.Keeper
	bank       *bank
	handler    *pay
	n          int

	owner, agent, admin, revoker, supplier, stranger, executor, gov account
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := bareFixture(t)
	require.NoError(t, f.intents.InitGenesis(f.ctx, *intentstypes.DefaultGenesis()))
	require.NoError(t, f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	require.NoError(t, f.collateral.InitGenesis(f.ctx, *collateraltypes.DefaultGenesis()))
	_, err := f.rules.CreateNamespace(f.ctx, &policytypes.MsgCreateNamespace{Owner: f.owner.addr, Name: "acme"})
	require.NoError(t, err)
	for name, h := range map[string]string{payType: payer, partType: payer, looseType: loose} {
		rule := intentstypes.FillRule_FILL_RULE_EXACT
		if name == partType {
			rule = intentstypes.FillRule_FILL_RULE_PARTIAL
		}
		_, err := f.intents.RegisterType(f.ctx, &intentstypes.MsgRegisterType{
			Publisher: f.owner.addr, Name: name, Version: 1, Schema: name, Handler: h, FillRule: rule,
		})
		require.NoError(t, err)
	}
	require.NoError(t, f.collateral.CreateVault(f.ctx, &collateraltypes.MsgCreateVault{
		Owner: f.owner.addr, Id: treasury, Handlers: []string{payer}, Denoms: []string{usd, "uother"}, Backend: collateraltypes.Backend_BACKEND_ESCROW,
	}))
	owner := sdk.MustAccAddressFromBech32(f.owner.addr)
	for _, denom := range []string{usd, "uother"} {
		f.bank.set(f.ctx, owner, denom, sdkmath.NewInt(1_000_000))
		_, err = f.collateral.Deposit(f.ctx, &collateraltypes.MsgDeposit{
			Depositor: f.owner.addr, OperationId: "d-" + denom, Vault: treasury, Amount: sdk.NewInt64Coin(denom, 1_000_000),
		})
		require.NoError(t, err)
	}
	f.reserve("acme/supplier", f.supplier.addr, usd)
	f.reserve("acme/stranger", f.stranger.addr, usd)
	f.reserve("acme/other", f.supplier.addr, "uother")
	return f
}

// bareFixture has empty stores.
func bareFixture(t *testing.T) *fixture {
	names := []string{types.StoreKey, policytypes.StoreKey, intentstypes.StoreKey, collateraltypes.StoreKey, operationalrisktypes.StoreKey, "bank"}
	keys := map[string]*storetypes.KVStoreKey{}
	for _, n := range names {
		keys[n] = storetypes.NewKVStoreKey(n)
	}
	store := func(n string) corestore.KVStoreService { return runtime.NewKVStoreService(keys[n]) }
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	f := &fixture{
		T: t, owner: newAccount("owner"), agent: newAccount("agent"), admin: newAccount("admin"), revoker: newAccount("revoker"),
		supplier: newAccount("supplier"), stranger: newAccount("stranger"), executor: newAccount("executor"), gov: newAccount("gov"),
		ctx: testutil.DefaultContextWithKeys(keys, nil, nil).WithChainID(chainID).WithBlockHeight(10).WithBlockTime(time.Unix(1_000, 0)),
	}
	f.k = keeper.NewKeeper(cdc, store(types.StoreKey), authority)
	policy := policykeeper.NewKeeper(cdc, store(policytypes.StoreKey), f.gov.addr)
	require.NoError(t, policy.InitGenesis(f.ctx, *policytypes.DefaultGenesis()))
	f.rules, f.budgets = policykeeper.NewMsgServerImpl(policy), policykeeper.NewQueryServerImpl(policy)
	f.policy = f.k.GuardPolicy(policy)
	f.bank = newBank(store("bank"))
	f.collateral = collateralkeeper.NewKeeper(cdc, store(collateraltypes.StoreKey), f.bank, f.policy,
		operationalriskkeeper.NewKeeper(cdc, store(operationalrisktypes.StoreKey), policy, f.gov.addr).For(collateraltypes.ModuleName, 1), f.gov.addr)
	f.collateral.RegisterHandler(payer, &releasable{})
	f.intents = intentskeeper.NewKeeper(cdc, store(intentstypes.StoreKey), policy, f.gov.addr)
	f.handler = &pay{collateral: f.collateral}
	f.intents.RegisterHandler(payer, f.k.Guard(payer, f.handler))
	f.intents.RegisterHandler(loose, f.handler)
	f.k.SetIntents(signedIntents{f.intents, map[string]*secp256k1.PrivKey{f.owner.addr: f.owner.key, f.agent.addr: f.agent.key}})
	f.msg, f.query = keeper.NewMsgServerImpl(f.k), keeper.NewQueryServerImpl(f.k)
	return f
}

func (f *fixture) reserve(id, beneficiary, denom string) {
	f.Helper()
	require.NoError(f, f.collateral.Reserve(f.ctx, &collateraltypes.MsgReserve{
		Signer: f.owner.addr, Id: id, Vault: treasury, Amount: sdk.NewInt64Coin(denom, 400_000), Beneficiary: beneficiary,
		Purpose: "acme/purchases", Handler: payer, Expires: pledgeway.Deadline{Height: 1_000_000}, AllowPartial: true,
	}))
}

func limit(denom string, each, total int64) types.Limit {
	return types.Limit{Denom: denom, MaxPerOperation: sdkmath.NewInt(each), MaxTotal: sdkmath.NewInt(total)}
}

// terms is the mandate of the specification: 2,000 for each payment and
// 5,000 in all, to one supplier.
func (f *fixture) terms() types.MandateTerms {
	f.n++
	return types.MandateTerms{
		ChainId: chainID, Principal: f.owner.addr, Delegate: f.agent.addr, Revoker: f.revoker.addr, Nonce: fmt.Sprintf("g%d", f.n),
		Scope: types.Scope{
			Vaults: []string{treasury}, Actions: []string{expected.ActionConsume}, Handlers: []string{payer},
			Beneficiaries: []string{f.supplier.addr}, Limits: []types.Limit{limit(usd, 2_000, 5_000)},
			Expires: pledgeway.Deadline{Height: 1_000},
		},
	}
}

func (f *fixture) grant(change func(*types.MandateTerms)) string {
	f.Helper()
	t := f.terms()
	if change != nil {
		change(&t)
	}
	res, err := f.msg.GrantMandate(f.ctx, &types.MsgGrantMandate{Granter: t.Principal, Terms: t})
	require.NoError(f, err)
	require.False(f, res.Existing)
	return res.MandateId
}

func (f *fixture) doc(mandate, name string, amount int64) intentstypes.IntentDoc {
	f.Helper()
	f.n++
	payload, err := (&collateraltypes.GuaranteePayload{Reservation: "acme/supplier", Beneficiary: f.supplier.addr}).Marshal()
	require.NoError(f, err)
	return intentstypes.IntentDoc{
		ChainId: chainID, Type: name, TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte(name)), Principal: f.owner.addr,
		Nonce: types.NoncePrefix(mandate) + fmt.Sprint(f.n), Deadline: pledgeway.Deadline{Height: 900},
		Denom: usd, Quantity: sdkmath.NewInt(amount), Payload: payload,
	}
}

func (f *fixture) signed(by account, mandate string, doc intentstypes.IntentDoc) *types.MsgSubmitDelegated {
	f.Helper()
	b, err := types.DelegatedIntent{MandateId: mandate, Doc: doc}.SigningBytes()
	require.NoError(f, err)
	sig, err := by.key.Sign(b)
	require.NoError(f, err)
	return &types.MsgSubmitDelegated{Submitter: f.executor.addr, MandateId: mandate, Doc: doc, PublicKey: by.key.PubKey().Bytes(), Signature: sig}
}

func (f *fixture) submit(mandate string, doc intentstypes.IntentDoc) (string, error) {
	f.Helper()
	res, err := f.msg.SubmitDelegated(f.ctx, f.signed(f.agent, mandate, doc))
	if err != nil {
		return "", err
	}
	return res.IntentId, nil
}

func (f *fixture) open(mandate string, doc intentstypes.IntentDoc) string {
	f.Helper()
	id, err := f.submit(mandate, doc)
	require.NoError(f, err)
	return id
}

func (f *fixture) fill(id, fillID string, amount int64) error {
	_, _, err := f.intents.Fill(f.ctx, f.executor.addr, intentstypes.FillCommand{IntentId: id, FillId: fillID, Quantity: sdkmath.NewInt(amount)})
	return err
}

func (f *fixture) paid(a account) int64 {
	return f.bank.GetBalance(f.ctx, sdk.MustAccAddressFromBech32(a.addr), usd).Amount.Int64()
}

// used returns what a mandate has spent, reserved and left.
func (f *fixture) used(mandate string) [3]int64 {
	f.Helper()
	res, err := f.query.Remaining(f.ctx, &types.QueryRemainingRequest{Id: mandate})
	require.NoError(f, err)
	require.Len(f, res.Allowances, 1)
	a := res.Allowances[0]
	return [3]int64{a.Spent.Int64(), a.Reserved.Int64(), a.Remaining.Int64()}
}

// state is everything stored in the modules a payment touches.
func (f *fixture) state() string {
	f.Helper()
	a, err := f.k.ExportGenesis(f.ctx)
	require.NoError(f, err)
	i, err := f.intents.ExportGenesis(f.ctx)
	require.NoError(f, err)
	c, err := f.collateral.ExportGenesis(f.ctx)
	require.NoError(f, err)
	b, err := json.Marshal([]any{a, i, c, f.paid(f.supplier), f.paid(f.stranger)})
	require.NoError(f, err)
	return string(b)
}

// refuses checks that do fails with target and changes nothing, although the
// context is not discarded.
func (f *fixture) refuses(target error, terminal bool, do func() error) {
	f.Helper()
	before, events := f.state(), len(f.ctx.EventManager().Events())
	err := do()
	require.ErrorIs(f, err, target)
	require.Equal(f, terminal, pledgeway.IsTerminal(err), err)
	require.Equal(f, before, f.state())
	require.Len(f, f.ctx.EventManager().Events(), events)
}

func (f *fixture) refusesFill(target error, terminal bool, id string, amount int64) {
	f.Helper()
	f.refuses(target, terminal, func() error { return f.fill(id, "f", amount) })
}

func (f *fixture) count(event string) (n int) {
	for _, e := range f.ctx.EventManager().Events() {
		if e.Type == event {
			n++
		}
	}
	return n
}
