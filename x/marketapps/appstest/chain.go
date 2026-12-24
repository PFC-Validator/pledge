// Package appstest runs the real modules around the shared markets for the
// tests of x/marketapps and x/marketprivacy. Only the bank is a stand-in.
package appstest

import (
	"context"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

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
	feeskeeper "github.com/terra-money/core/v2/x/fees/keeper"
	fees "github.com/terra-money/core/v2/x/fees/types"
	intentskeeper "github.com/terra-money/core/v2/x/intents/keeper"
	intents "github.com/terra-money/core/v2/x/intents/types"
	marketappskeeper "github.com/terra-money/core/v2/x/marketapps/keeper"
	marketapps "github.com/terra-money/core/v2/x/marketapps/types"
	marketexecutionkeeper "github.com/terra-money/core/v2/x/marketexecution/keeper"
	marketexecution "github.com/terra-money/core/v2/x/marketexecution/types"
	marketprivacykeeper "github.com/terra-money/core/v2/x/marketprivacy/keeper"
	marketprivacy "github.com/terra-money/core/v2/x/marketprivacy/types"
	operationalriskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	operationalrisk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policy "github.com/terra-money/core/v2/x/policy/types"
	"github.com/terra-money/core/v2/x/vaults/vaultstest"
)

const (
	ChainID = "Pledgeway-1"
	USD     = "utestusd"
	Luna    = "utestluna"
	// One lot is 1,000 luna and one tick is 10 usd for a lot.
	Lot, Tick = 1_000, 10
	Market    = "desk/spot"
	OrderType = "desk/order"
	QuoteType = "desk/quote"
	TakeType  = "desk/accept"
	// Endowment is what every trader's vault starts with, of each denom.
	Endowment = 1_000_000_000
)

var (
	Desk   = vaultstest.NewAccount("desk")
	Alice  = vaultstest.NewAccount("alice")
	Bob    = vaultstest.NewAccount("bob")
	Carol  = vaultstest.NewAccount("carol")
	Solver = vaultstest.NewAccount("solver")
	Wallet = vaultstest.NewAccount("wallet")
	Gov    = vaultstest.NewAccount("gov").Addr

	names  = []string{"alice", "bob", "carol"}
	stores = []string{
		marketapps.StoreKey, marketprivacy.StoreKey, marketexecution.StoreKey, intents.StoreKey, collateral.StoreKey,
		policy.StoreKey, operationalrisk.StoreKey, fees.StoreKey, "bank",
	}
)

type Account = vaultstest.Account

type feeBank struct{ *vaultstest.Bank }

func (b feeBank) Balance(ctx context.Context, denom string) (sdkmath.LegacyDec, error) {
	return sdkmath.LegacyNewDecFromInt(b.Amount(ctx, community(), denom)), nil
}

func community() string { return authtypes.NewModuleAddress(vaultstest.CommunityPool).String() }

// Code is what a contract of the fixture runs.
type Code struct {
	ID       uint64
	Checksum []byte
}

// Contracts are simulated contracts by address.
type Contracts map[string]Code

func (c Contracts) ContractCode(_ sdk.Context, address sdk.AccAddress) (uint64, []byte, bool) {
	code, ok := c[address.String()]
	return code.ID, code.Checksum, ok
}

// Chain has a market, three intent types, a fee of 10 basis points and three
// traders with a vault each.
type Chain struct {
	testing.TB
	Ctx       sdk.Context
	Bank      *vaultstest.Bank
	Contracts Contracts
	Policy    *policykeeper.Keeper
	Funds     *collateralkeeper.Keeper
	Risk      *operationalriskkeeper.Keeper
	Intents   *intentskeeper.Keeper
	Fees      *feeskeeper.Keeper
	Exec      *marketexecutionkeeper.Keeper
	Apps      *marketappskeeper.Keeper
	Privacy   *marketprivacykeeper.Keeper
	keys      map[string]*storetypes.KVStoreKey
	next      int
}

func bare(t testing.TB) *Chain {
	c := &Chain{TB: t, keys: storetypes.NewKVStoreKeys(stores...), Contracts: Contracts{}}
	c.Ctx = testutil.DefaultContextWithKeys(c.keys, nil, nil).
		WithChainID(ChainID).WithBlockHeight(1).WithBlockTime(time.Unix(1_000, 0)).WithTxBytes([]byte("tx"))
	c.wire()
	return c
}

// wire is the wiring that the application needs.
func (c *Chain) wire() {
	cdc := codectestutil.CodecOptions{}.NewCodec()
	at := func(name string) corestore.KVStoreService { return runtime.NewKVStoreService(c.keys[name]) }
	c.Bank = vaultstest.NewBank(at("bank"))
	c.Policy = policykeeper.NewKeeper(cdc, at(policy.StoreKey), Gov)
	c.Risk = operationalriskkeeper.NewKeeper(cdc, at(operationalrisk.StoreKey), c.Policy, Gov)
	c.Funds = collateralkeeper.NewKeeper(cdc, at(collateral.StoreKey), c.Bank, c.Policy, c.Risk.For(collateral.ModuleName, 1), Gov)
	c.Intents = intentskeeper.NewKeeper(cdc, at(intents.StoreKey), c.Policy, Gov)
	c.Fees = feeskeeper.NewKeeper(cdc, at(fees.StoreKey), c.Bank, feeBank{c.Bank}, Gov)
	c.Privacy = marketprivacykeeper.NewKeeper(cdc, at(marketprivacy.StoreKey), c.Intents, Gov)
	c.Exec = marketexecutionkeeper.NewKeeper(cdc, at(marketexecution.StoreKey), c.Bank, c.Funds, c.Intents, c.Privacy.GuardPolicy(c.Policy), c.Fees.TradeFees(), Gov)
	c.Privacy.SetExecution(marketprivacykeeper.ExecutionOf(c.Exec))
	c.Apps = marketappskeeper.NewKeeper(cdc, at(marketapps.StoreKey), c.Policy, c.Risk.For(marketapps.ModuleName, 1),
		c.Intents, marketappskeeper.MarketsOf(c.Exec), c.Contracts, Gov)
	c.Intents.RegisterHandler(expected.HandlerOrder, c.Privacy.Guard(c.Apps.Guard(expected.HandlerOrder, c.Exec.OrderHandler())))
	c.Intents.RegisterHandler(expected.HandlerQuote, c.Apps.Guard(expected.HandlerQuote, c.Exec.QuoteHandler()))
	c.Intents.RegisterHandler(expected.HandlerAccept, c.Apps.Guard(expected.HandlerAccept, c.Exec.AcceptHandler()))
	for _, name := range []string{expected.HandlerOrder, expected.HandlerQuote, expected.HandlerAccept} {
		c.Funds.RegisterHandler(name, c.Exec)
	}
}

// New starts a chain.
func New(t testing.TB) *Chain {
	t.Helper()
	c := bare(t)
	require.NoError(t, c.Policy.InitGenesis(c.Ctx, *policy.DefaultGenesis()))
	require.NoError(t, c.Risk.InitGenesis(c.Ctx, *operationalrisk.DefaultGenesis()))
	require.NoError(t, c.Funds.InitGenesis(c.Ctx, *collateral.DefaultGenesis()))
	require.NoError(t, c.Intents.InitGenesis(c.Ctx, *intents.DefaultGenesis()))
	g := fees.DefaultGenesis()
	g.Params.NoticeBlocks, g.Params.Guardian = 1, Wallet.Addr
	require.NoError(t, c.Fees.InitGenesis(c.Ctx, *g))
	require.NoError(t, c.Exec.InitGenesis(c.Ctx, *marketexecution.DefaultGenesis()))
	require.NoError(t, c.Apps.InitGenesis(c.Ctx, *marketapps.DefaultGenesis()))
	require.NoError(t, c.Privacy.InitGenesis(c.Ctx, *marketprivacy.DefaultGenesis()))
	c.Namespace(Desk, "desk")
	for _, name := range names {
		a := vaultstest.NewAccount(name)
		c.Namespace(a, name)
		require.NoError(t, c.Funds.CreateVault(c.Ctx, &collateral.MsgCreateVault{
			Owner: a.Addr, Id: name + "/funds", Denoms: []string{Luna, USD}, Backend: collateral.Backend_BACKEND_ESCROW,
			Handlers: []string{expected.HandlerAccept, expected.HandlerOrder, expected.HandlerQuote},
		}))
		for _, denom := range []string{Luna, USD} {
			amount := sdk.NewInt64Coin(denom, Endowment)
			c.Bank.Give(c.Ctx, a.Addr, amount)
			_, err := c.Funds.Deposit(c.Ctx, &collateral.MsgDeposit{Depositor: a.Addr, OperationId: "fund-" + denom, Vault: name + "/funds", Amount: amount})
			require.NoError(t, err)
		}
	}
	c.Type(OrderType, 1, expected.HandlerOrder)
	c.Type(QuoteType, 1, expected.HandlerQuote)
	c.Type(TakeType, 1, expected.HandlerAccept)
	c.Market(Market)
	c.SetFee(10)
	return c
}

func (c *Chain) Namespace(owner Account, name string) {
	c.Helper()
	_, err := policykeeper.NewMsgServerImpl(c.Policy).CreateNamespace(c.Ctx, &policy.MsgCreateNamespace{Owner: owner.Addr, Name: name})
	require.NoError(c, err)
}

// Type registers an intent type of the desk.
func (c *Chain) Type(name string, version uint32, handler string) {
	c.Helper()
	rule := intents.FillRule_FILL_RULE_EXACT
	if handler == expected.HandlerOrder {
		rule = intents.FillRule_FILL_RULE_PARTIAL
	}
	_, err := c.Intents.RegisterType(c.Ctx, &intents.MsgRegisterType{Publisher: Desk.Addr, Name: name, Version: version, Schema: name, Handler: handler, FillRule: rule})
	require.NoError(c, err)
}

func (c *Chain) Market(id string) {
	c.Helper()
	require.NoError(c, c.Exec.CreateMarket(c.Ctx, &marketexecution.MsgCreateMarket{
		Owner: Desk.Addr, Id: id, BaseDenom: Luna, QuoteDenom: USD, Lot: sdkmath.NewInt(Lot), Tick: sdkmath.NewInt(Tick), MinLots: 1, BatchBlocks: 1,
	}))
}

// SetFee schedules a community fee and goes to where it is in force.
func (c *Chain) SetFee(bps uint32) {
	c.Helper()
	active, err := feeskeeper.NewQueryServerImpl(c.Fees).Schedule(c.Ctx, &fees.QueryScheduleRequest{})
	require.NoError(c, err)
	_, err = feeskeeper.NewMsgServerImpl(c.Fees).SetSchedule(c.Ctx, &fees.MsgSetSchedule{Authority: Gov, Schedule: fees.Schedule{
		Predecessor: active.Active.Revision, EffectiveHeight: c.Ctx.BlockHeight() + 1, Reference: "proposal/1",
		Rules: []fees.Rule{{Module: marketexecution.ModuleName, Action: "trade", Formula: fees.Formula_FORMULA_SHARE, RateBps: bps, Denoms: []string{Luna, USD}}},
	}})
	require.NoError(c, err)
	c.Block()
}

// Block goes to the next block and At to a later one.
func (c *Chain) Block() { c.At(c.Ctx.BlockHeight() + 1) }

func (c *Chain) At(height int64) {
	passed := time.Duration(height-c.Ctx.BlockHeight()) * 5 * time.Second
	c.Ctx = c.Ctx.WithBlockHeight(height).WithBlockTime(c.Ctx.BlockTime().Add(passed))
}

func nameOf(a Account) string {
	for _, name := range names {
		if vaultstest.NewAccount(name).Addr == a.Addr {
			return name
		}
	}
	panic("not a trader")
}

// Vault is a trader's vault.
func Vault(a Account) string { return nameOf(a) + "/funds" }

// ID returns a name that was not used before.
func (c *Chain) ID() string { c.next++; return fmt.Sprintf("n-%d", c.next) }

// Reserve sets funds aside for one intent.
func (c *Chain) Reserve(a Account, handler string, amount sdk.Coin) string {
	c.Helper()
	id := nameOf(a) + "/r-" + c.ID()
	require.NoError(c, c.Funds.Reserve(c.Ctx, &collateral.MsgReserve{
		Signer: a.Addr, Id: id, Vault: Vault(a), Amount: amount, Beneficiary: marketexecution.ClearingAddress().String(),
		Purpose: "trade", Handler: handler, Expires: pledgeway.Deadline{Height: 100_000}, AllowPartial: handler == expected.HandlerOrder,
	}))
	return id
}

// Doc wraps a payload in an intent.
func (c *Chain) Doc(a Account, name string, spend sdk.Coin, deadline int64, payload pledgeway.Marshaler) intents.IntentDoc {
	c.Helper()
	b, err := payload.Marshal()
	require.NoError(c, err)
	return intents.IntentDoc{
		ChainId: ChainID, Type: name, TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte(name)), Principal: a.Addr, Nonce: c.ID(),
		Deadline: pledgeway.Deadline{Height: deadline}, Denom: spend.Denom, Quantity: spend.Amount, Payload: b,
	}
}

// As gives an intent another type.
func As(doc intents.IntentDoc, name string, version uint32) intents.IntentDoc {
	doc.Type, doc.TypeVersion, doc.SchemaHash = name, version, pledgeway.Hash([]byte(name))
	return doc
}

// Sign returns the principal's signature of an intent.
func (c *Chain) Sign(a Account, doc intents.IntentDoc) []byte {
	c.Helper()
	b, _, err := doc.SigningBytes()
	require.NoError(c, err)
	signature, err := a.Key.Sign(b)
	require.NoError(c, err)
	return signature
}

// Submit sends a signed intent.
func (c *Chain) Submit(a Account, doc intents.IntentDoc) (string, error) {
	c.Helper()
	id, _, err := c.Intents.Submit(c.Ctx, &intents.MsgSubmitIntent{Submitter: Solver.Addr, Doc: doc, PublicKey: a.Key.PubKey().Bytes(), Signature: c.Sign(a, doc)})
	return id, err
}

// Fee is the community fee in force.
func (c *Chain) Fee(market string) marketexecution.FeeTerms {
	c.Helper()
	revision, bps, err := c.Fees.TradeFees().TradeFee(c.Ctx, market)
	require.NoError(c, err)
	return marketexecution.FeeTerms{Revision: revision, Bps: bps}
}

// Order prepares an order and its funds.
func (c *Chain) Order(a Account, market string, side marketexecution.Side, lots, price uint64, deadline int64) intents.IntentDoc {
	c.Helper()
	p := marketexecution.OrderPayload{Market: market, Side: side, Lots: lots, Price: price, Beneficiary: a.Addr, Vault: Vault(a), Fee: c.Fee(market)}
	m, err := c.Exec.Markets.Get(c.Ctx, market)
	require.NoError(c, err)
	most, err := p.MaxDebit(m)
	require.NoError(c, err)
	p.Reservation = c.Reserve(a, expected.HandlerOrder, most)
	return c.Doc(a, OrderType, most, deadline, &p)
}

// Quote prepares a maker's quote: input for output.
func (c *Chain) Quote(maker Account, taker string, input, output sdk.Coin, deadline int64) intents.IntentDoc {
	c.Helper()
	return c.Doc(maker, QuoteType, output, deadline, &marketexecution.QuotePayload{
		Input: input, Taker: taker, Beneficiary: maker.Addr, Vault: Vault(maker), Reservation: c.Reserve(maker, expected.HandlerQuote, output),
	})
}

// Accept prepares a taker's acceptance.
func (c *Chain) Accept(taker Account, quote string, input, least sdk.Coin, deadline int64, outputFees ...marketexecution.OutputFee) intents.IntentDoc {
	c.Helper()
	fee := c.Fee(marketexecution.QuoteMarket)
	debit := input.AddAmount(marketexecution.Share(input.Amount, fee.Bps))
	return c.Doc(taker, TakeType, debit, deadline, &marketexecution.AcceptPayload{
		Quote: quote, Input: input, OutputDenom: least.Denom, MinOutput: least.Amount, Fee: fee, OutputFees: outputFees,
		Beneficiary: taker.Addr, Vault: Vault(taker), Reservation: c.Reserve(taker, expected.HandlerAccept, debit),
	})
}

// Has is what a trader has, in its wallet and its vault.
func (c *Chain) Has(a Account, denom string) int64 {
	c.Helper()
	res, err := collateralkeeper.NewQueryServerImpl(c.Funds).Available(c.Ctx, &collateral.QueryAvailableRequest{Vault: Vault(a), Denom: denom})
	require.NoError(c, err)
	return res.Credited.Add(c.Bank.Amount(c.Ctx, a.Addr, denom)).Int64()
}

// Reserved is how much of a trader's vault is spoken for.
func (c *Chain) Reserved(a Account, denom string) int64 {
	c.Helper()
	res, err := collateralkeeper.NewQueryServerImpl(c.Funds).Available(c.Ctx, &collateral.QueryAvailableRequest{Vault: Vault(a), Denom: denom})
	require.NoError(c, err)
	return res.Reserved.Int64()
}

// Community is what the community pool has.
func (c *Chain) Community(denom string) int64 {
	return c.Bank.Amount(c.Ctx, community(), denom).Int64()
}

// Sound requires that nothing stays in the clearing account, that no coin was
// made or lost, and that the state of both modules passes its own checks.
func (c *Chain) Sound() {
	c.Helper()
	for _, denom := range []string{Luna, USD} {
		require.True(c, c.Bank.Amount(c.Ctx, marketexecution.ClearingAddress().String(), denom).IsZero())
		sum := c.Community(denom) + c.Bank.Amount(c.Ctx, Wallet.Addr, denom).Int64()
		for _, name := range names {
			sum += c.Has(vaultstest.NewAccount(name), denom)
		}
		require.EqualValues(c, int64(len(names))*Endowment, sum, denom)
	}
	message, broken := c.Funds.Invariant(c.Ctx)
	require.False(c, broken, message)
	apps, err := c.Apps.ExportGenesis(c.Ctx)
	require.NoError(c, err)
	require.NoError(c, apps.Validate())
	privacy, err := c.Privacy.ExportGenesis(c.Ctx)
	require.NoError(c, err)
	require.NoError(c, privacy.Validate())
	require.NoError(c, privacy.CheckDigests(ChainID))
}

type genesis[G any] interface {
	ExportGenesis(sdk.Context) (*G, error)
	InitGenesis(sdk.Context, G) error
}

func move[G any](c *Chain, to sdk.Context, old, next genesis[G]) {
	c.Helper()
	g, err := old.ExportGenesis(c.Ctx)
	require.NoError(c, err)
	require.NoError(c, next.InitGenesis(to, *g))
	again, err := next.ExportGenesis(to)
	require.NoError(c, err)
	require.Equal(c, g, again)
}

// Restart exports every module and imports it into new stores.
func (c *Chain) Restart() {
	c.Helper()
	n := bare(c.TB)
	n.Contracts = c.Contracts
	n.wire()
	n.Ctx = n.Ctx.WithBlockHeight(c.Ctx.BlockHeight()).WithBlockTime(c.Ctx.BlockTime())
	it := c.Ctx.KVStore(c.keys["bank"]).Iterator(nil, nil)
	for ; it.Valid(); it.Next() {
		n.Ctx.KVStore(n.keys["bank"]).Set(it.Key(), it.Value())
	}
	require.NoError(c, it.Close())
	move[policy.GenesisState](c, n.Ctx, c.Policy, n.Policy)
	move[operationalrisk.GenesisState](c, n.Ctx, c.Risk, n.Risk)
	move[collateral.GenesisState](c, n.Ctx, c.Funds, n.Funds)
	move[intents.GenesisState](c, n.Ctx, c.Intents, n.Intents)
	move[fees.GenesisState](c, n.Ctx, c.Fees, n.Fees)
	move[marketexecution.GenesisState](c, n.Ctx, c.Exec, n.Exec)
	move[marketapps.GenesisState](c, n.Ctx, c.Apps, n.Apps)
	move[marketprivacy.GenesisState](c, n.Ctx, c.Privacy, n.Privacy)
	n.next = c.next
	*c = *n
}

// Dump lists every entry of every store.
func (c *Chain) Dump() []string {
	var out []string
	for _, name := range stores {
		it := c.Ctx.KVStore(c.keys[name]).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			out = append(out, name+" "+hex.EncodeToString(it.Key())+"="+hex.EncodeToString(it.Value()))
		}
		require.NoError(c, it.Close())
	}
	return out
}

// Refused requires that do fails and leaves nothing behind.
func (c *Chain) Refused(want error, do func() error) error {
	c.Helper()
	before, events := c.Dump(), len(c.Ctx.EventManager().Events())
	err := do()
	require.Error(c, err)
	if want != nil {
		require.ErrorIs(c, err, want)
	}
	require.Equal(c, before, c.Dump(), "a refused operation left writes behind")
	require.Len(c, c.Ctx.EventManager().Events(), events)
	return err
}

// Rules writes the first policy rules of one of the desk's objects.
func (c *Chain) Rules(scope string, grants ...policy.Grant) {
	c.Helper()
	_, err := policykeeper.NewMsgServerImpl(c.Policy).SetRules(c.Ctx, &policy.MsgSetRules{Signer: Desk.Addr, Rules: policy.Rules{
		Scope: scope, Admin: Desk.Addr, Recovery: []string{Wallet.Addr}, RecoveryThreshold: 1, RelaxationDelayBlocks: 1, Grants: grants,
	}})
	require.NoError(c, err)
}

// Pause stops an action in a scope that has rules.
func (c *Chain) Pause(scope, action string) {
	c.Helper()
	_, err := policykeeper.NewMsgServerImpl(c.Policy).Pause(c.Ctx, &policy.MsgPause{Signer: Desk.Addr, Scope: scope, Action: action})
	require.NoError(c, err)
}
