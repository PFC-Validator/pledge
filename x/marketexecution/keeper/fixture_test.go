package keeper_test

import (
	"context"
	"encoding/hex"
	"errors"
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
	"github.com/terra-money/core/v2/x/marketexecution/keeper"
	"github.com/terra-money/core/v2/x/marketexecution/types"
	operationalriskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	operationalrisk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policy "github.com/terra-money/core/v2/x/policy/types"
	"github.com/terra-money/core/v2/x/vaults/vaultstest"
)

const (
	chainID = "Pledgeway-1"
	usd     = "utestusd"
	luna    = "utestluna"
	// One lot is 1,000 luna and one tick is 10 usd for a lot.
	lot, tick = 1_000, 10
	venue     = "desk/spot"
	orderType = "desk/order"
	quoteType = "desk/quote"
	takeType  = "desk/accept"
)

var (
	stores = []string{types.StoreKey, intents.StoreKey, collateral.StoreKey, policy.StoreKey, operationalrisk.StoreKey, fees.StoreKey, "bank"}

	desk   = vaultstest.NewAccount("desk")
	alice  = vaultstest.NewAccount("alice")
	bob    = vaultstest.NewAccount("bob")
	carol  = vaultstest.NewAccount("carol")
	solver = vaultstest.NewAccount("solver")
	wallet = vaultstest.NewAccount("wallet")
	gov    = vaultstest.NewAccount("gov").Addr
)

type account = vaultstest.Account

// feeBank is the bank with the community pool, as x/fees needs it.
type feeBank struct{ *vaultstest.Bank }

func (b feeBank) Balance(ctx context.Context, denom string) (sdkmath.LegacyDec, error) {
	return sdkmath.LegacyNewDecFromInt(b.Amount(ctx, community(), denom)), nil
}

func community() string { return authtypes.NewModuleAddress(vaultstest.CommunityPool).String() }

type fixture struct {
	testing.TB
	ctx     sdk.Context
	keys    map[string]*storetypes.KVStoreKey
	bank    *vaultstest.Bank
	policy  *policykeeper.Keeper
	funds   *collateralkeeper.Keeper
	intents *intentskeeper.Keeper
	fees    *feeskeeper.Keeper
	k       *keeper.Keeper
	msg     types.MsgServer
	query   types.QueryServer
	next    int
}

func bare(t testing.TB) *fixture {
	t.Helper()
	f := &fixture{TB: t, keys: storetypes.NewKVStoreKeys(stores...)}
	f.ctx = testutil.DefaultContextWithKeys(f.keys, nil, nil).
		WithChainID(chainID).WithBlockHeight(1).WithBlockTime(time.Unix(1_000, 0)).WithTxBytes([]byte("tx"))
	f.wire()
	return f
}

func (f *fixture) wire() {
	cdc := codectestutil.CodecOptions{}.NewCodec()
	at := func(name string) corestore.KVStoreService { return runtime.NewKVStoreService(f.keys[name]) }
	f.bank = vaultstest.NewBank(at("bank"))
	f.policy = policykeeper.NewKeeper(cdc, at(policy.StoreKey), gov)
	f.funds = collateralkeeper.NewKeeper(cdc, at(collateral.StoreKey), f.bank, f.policy,
		operationalriskkeeper.NewKeeper(cdc, at(operationalrisk.StoreKey), f.policy, gov).For(collateral.ModuleName, 1), gov)
	f.intents = intentskeeper.NewKeeper(cdc, at(intents.StoreKey), f.policy, gov)
	f.fees = feeskeeper.NewKeeper(cdc, at(fees.StoreKey), f.bank, feeBank{f.bank}, gov)
	f.k = keeper.NewKeeper(cdc, at(types.StoreKey), f.bank, f.funds, f.intents, f.policy, f.fees.TradeFees(), gov)
	f.intents.RegisterHandler(expected.HandlerOrder, f.k.OrderHandler())
	f.intents.RegisterHandler(expected.HandlerQuote, f.k.QuoteHandler())
	f.intents.RegisterHandler(expected.HandlerAccept, f.k.AcceptHandler())
	for _, name := range []string{expected.HandlerOrder, expected.HandlerQuote, expected.HandlerAccept} {
		f.funds.RegisterHandler(name, f.k)
	}
	f.msg, f.query = keeper.NewMsgServerImpl(f.k), keeper.NewQueryServerImpl(f.k)
}

// newFixture has a market, the three intent types, a fee of 10 basis points
// and accounts with a vault of both denoms.
func newFixture(t testing.TB) *fixture {
	t.Helper()
	f := bare(t)
	require.NoError(t, f.policy.InitGenesis(f.ctx, *policy.DefaultGenesis()))
	require.NoError(t, f.funds.InitGenesis(f.ctx, *collateral.DefaultGenesis()))
	require.NoError(t, f.intents.InitGenesis(f.ctx, *intents.DefaultGenesis()))
	g := fees.DefaultGenesis()
	g.Params.NoticeBlocks, g.Params.Guardian = 1, wallet.Addr
	require.NoError(t, f.fees.InitGenesis(f.ctx, *g))
	require.NoError(t, f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	for name, a := range map[string]account{"desk": desk, "alice": alice, "bob": bob, "carol": carol} {
		_, err := policykeeper.NewMsgServerImpl(f.policy).CreateNamespace(f.ctx, &policy.MsgCreateNamespace{Owner: a.Addr, Name: name})
		require.NoError(t, err)
		if name != "desk" {
			f.vault(a, name+"/funds", 1_000_000_000)
		}
	}
	for name, handler := range map[string]string{orderType: expected.HandlerOrder, quoteType: expected.HandlerQuote, takeType: expected.HandlerAccept} {
		rule := intents.FillRule_FILL_RULE_EXACT
		if name == orderType {
			rule = intents.FillRule_FILL_RULE_PARTIAL
		}
		_, err := f.intents.RegisterType(f.ctx, &intents.MsgRegisterType{Publisher: desk.Addr, Name: name, Version: 1, Schema: name, Handler: handler, FillRule: rule})
		require.NoError(t, err)
	}
	f.market(venue, 1, 1)
	f.setFee(10)
	return f
}

func (f *fixture) market(id string, minLots, every uint64) {
	f.Helper()
	_, err := f.msg.CreateMarket(f.ctx, &types.MsgCreateMarket{
		Owner: desk.Addr, Id: id, BaseDenom: luna, QuoteDenom: usd, Lot: sdkmath.NewInt(lot), Tick: sdkmath.NewInt(tick), MinLots: minLots, BatchBlocks: every,
	})
	require.NoError(f, err)
}

// setFee schedules a rate and goes to where it is in force.
func (f *fixture) setFee(bps uint32) {
	f.Helper()
	active, err := feeskeeper.NewQueryServerImpl(f.fees).Schedule(f.ctx, &fees.QueryScheduleRequest{})
	require.NoError(f, err)
	_, err = feeskeeper.NewMsgServerImpl(f.fees).SetSchedule(f.ctx, &fees.MsgSetSchedule{Authority: gov, Schedule: fees.Schedule{
		Predecessor: active.Active.Revision, EffectiveHeight: f.ctx.BlockHeight() + 1, Reference: "proposal/1",
		Rules: []fees.Rule{{Module: types.ModuleName, Action: "trade", Formula: fees.Formula_FORMULA_SHARE, RateBps: bps, Denoms: []string{luna, usd}}},
	}})
	require.NoError(f, err)
	f.block()
}

func (f *fixture) vault(a account, id string, amount int64) {
	f.Helper()
	require.NoError(f, f.funds.CreateVault(f.ctx, &collateral.MsgCreateVault{
		Owner: a.Addr, Id: id, Denoms: []string{luna, usd}, Backend: collateral.Backend_BACKEND_ESCROW,
		Handlers: []string{expected.HandlerAccept, expected.HandlerOrder, expected.HandlerQuote},
	}))
	for _, denom := range []string{luna, usd} {
		f.bank.Give(f.ctx, a.Addr, sdk.NewInt64Coin(denom, amount))
		_, err := f.funds.Deposit(f.ctx, &collateral.MsgDeposit{Depositor: a.Addr, OperationId: "fund-" + denom, Vault: id, Amount: sdk.NewInt64Coin(denom, amount)})
		require.NoError(f, err)
	}
}

func nameOf(a account) string {
	return map[string]string{alice.Addr: "alice", bob.Addr: "bob", carol.Addr: "carol"}[a.Addr]
}

func (f *fixture) id() string { f.next++; return fmt.Sprintf("n-%d", f.next) }

// reserve sets funds aside for one intent.
func (f *fixture) reserve(a account, handler string, amount sdk.Coin, partial bool) string {
	f.Helper()
	id := nameOf(a) + "/r-" + f.id()
	require.NoError(f, f.funds.Reserve(f.ctx, &collateral.MsgReserve{
		Signer: a.Addr, Id: id, Vault: nameOf(a) + "/funds", Amount: amount, Beneficiary: types.ClearingAddress().String(),
		Purpose: "trade", Handler: handler, Expires: pledgeway.Deadline{Height: 100_000}, AllowPartial: partial,
	}))
	return id
}

func (f *fixture) doc(a account, name string, spend sdk.Coin, payload pledgeway.Marshaler) intents.IntentDoc {
	f.Helper()
	b, err := payload.Marshal()
	require.NoError(f, err)
	return intents.IntentDoc{
		ChainId: chainID, Type: name, TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte(name)), Principal: a.Addr, Nonce: f.id(),
		Deadline: pledgeway.Deadline{Height: 10_000}, Denom: spend.Denom, Quantity: spend.Amount, Payload: b,
	}
}

func (f *fixture) submit(a account, doc intents.IntentDoc) (string, error) {
	f.Helper()
	b, _, err := doc.SigningBytes()
	require.NoError(f, err)
	signature, err := a.Key.Sign(b)
	require.NoError(f, err)
	id, _, err := f.intents.Submit(f.ctx, &intents.MsgSubmitIntent{Submitter: solver.Addr, Doc: doc, PublicKey: a.Key.PubKey().Bytes(), Signature: signature})
	return id, err
}

func (f *fixture) terms(market string) types.FeeTerms {
	f.Helper()
	res, err := f.query.Fee(f.ctx, &types.QueryFeeRequest{Market: market})
	require.NoError(f, err)
	return res.Fee
}

// order prepares a signed order and its funds.
func (f *fixture) order(a account, side types.Side, lots, price, least uint64) (types.OrderPayload, sdk.Coin) {
	f.Helper()
	p := types.OrderPayload{
		Market: venue, Side: side, Lots: lots, Price: price, MinLots: least, Beneficiary: a.Addr, Vault: nameOf(a) + "/funds", Fee: f.terms(venue),
	}
	m, err := f.query.Market(f.ctx, &types.QueryMarketRequest{Id: venue})
	require.NoError(f, err)
	most, err := p.MaxDebit(m.Market)
	require.NoError(f, err)
	p.Reservation = f.reserve(a, expected.HandlerOrder, most, true)
	return p, most
}

// place puts an order in the book.
func (f *fixture) place(a account, side types.Side, lots, price, least uint64) string {
	f.Helper()
	p, most := f.order(a, side, lots, price, least)
	id, err := f.submit(a, f.doc(a, orderType, most, &p))
	require.NoError(f, err)
	return id
}

func (f *fixture) buy(a account, lots, price uint64) string {
	return f.place(a, types.Side_SIDE_BUY, lots, price, 0)
}

func (f *fixture) sell(a account, lots, price uint64) string {
	return f.place(a, types.Side_SIDE_SELL, lots, price, 0)
}

func (f *fixture) block() {
	f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + 1).WithBlockTime(f.ctx.BlockTime().Add(5 * time.Second))
}

func (f *fixture) settle(number uint64) (*types.MsgSettleBatchResponse, error) {
	return f.msg.SettleBatch(f.ctx, &types.MsgSettleBatch{Executor: solver.Addr, Market: venue, Number: number})
}

func (f *fixture) cancel(a account, id string) (*types.MsgCancelOrderResponse, error) {
	return f.msg.CancelOrder(f.ctx, &types.MsgCancelOrder{Principal: a.Addr, OrderId: id})
}

func (f *fixture) get(id string) types.Order {
	f.Helper()
	res, err := f.query.Order(f.ctx, &types.QueryOrderRequest{Id: id})
	require.NoError(f, err)
	return res.Order
}

// has is what an account has, in its wallet and its vault.
func (f *fixture) has(a account, denom string) int64 {
	f.Helper()
	res, err := collateralkeeper.NewQueryServerImpl(f.funds).Available(f.ctx, &collateral.QueryAvailableRequest{Vault: nameOf(a) + "/funds", Denom: denom})
	require.NoError(f, err)
	return res.Credited.Add(f.bank.Amount(f.ctx, a.Addr, denom)).Int64()
}

func (f *fixture) reserved(a account, denom string) int64 {
	f.Helper()
	res, err := collateralkeeper.NewQueryServerImpl(f.funds).Available(f.ctx, &collateral.QueryAvailableRequest{Vault: nameOf(a) + "/funds", Denom: denom})
	require.NoError(f, err)
	return res.Reserved.Int64()
}

func (f *fixture) balance(address, denom string) int64 {
	return f.bank.Amount(f.ctx, address, denom).Int64()
}

// sound requires that the clearing account is empty, that no coin was made or
// lost, and that the module's state passes its own checks.
func (f *fixture) sound() {
	f.Helper()
	for _, denom := range []string{luna, usd} {
		require.Zero(f, f.balance(types.ClearingAddress().String(), denom))
		sum := f.balance(community(), denom) + f.balance(wallet.Addr, denom)
		for _, a := range []account{alice, bob, carol} {
			sum += f.has(a, denom)
		}
		require.EqualValues(f, 3_000_000_000, sum, denom)
	}
	message, broken := f.funds.Invariant(f.ctx)
	require.False(f, broken, message)
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(f, err)
	require.NoError(f, g.Validate())
}

// restart exports every module and imports it into new stores.
func (f *fixture) restart() {
	f.Helper()
	next := bare(f.TB)
	next.ctx = next.ctx.WithBlockHeight(f.ctx.BlockHeight()).WithBlockTime(f.ctx.BlockTime())
	it := f.ctx.KVStore(f.keys["bank"]).Iterator(nil, nil)
	for ; it.Valid(); it.Next() {
		next.ctx.KVStore(next.keys["bank"]).Set(it.Key(), it.Value())
	}
	require.NoError(f, it.Close())
	rules, err := f.policy.ExportGenesis(f.ctx)
	require.NoError(f, err)
	require.NoError(f, next.policy.InitGenesis(next.ctx, *rules))
	escrow, err := f.funds.ExportGenesis(f.ctx)
	require.NoError(f, err)
	require.NoError(f, next.funds.InitGenesis(next.ctx, *escrow))
	signed, err := f.intents.ExportGenesis(f.ctx)
	require.NoError(f, err)
	require.NoError(f, next.intents.InitGenesis(next.ctx, *signed))
	schedule, err := f.fees.ExportGenesis(f.ctx)
	require.NoError(f, err)
	require.NoError(f, next.fees.InitGenesis(next.ctx, *schedule))
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(f, err)
	require.NoError(f, next.k.InitGenesis(next.ctx, *g))
	again, err := next.k.ExportGenesis(next.ctx)
	require.NoError(f, err)
	require.Equal(f, g, again)
	f.ctx, f.keys = next.ctx, next.keys
	f.wire()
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

// refused requires that do fails and leaves nothing behind.
func (f *fixture) refused(want error, do func() error) error {
	f.Helper()
	before, events := f.dump(), len(f.ctx.EventManager().Events())
	err := do()
	require.Error(f, err)
	if want != nil {
		require.ErrorIs(f, err, want)
	}
	require.Equal(f, before, f.dump(), "a refused operation left writes behind")
	require.Len(f, f.ctx.EventManager().Events(), events)
	return err
}

var errTransfer = errors.New("the transfer fails")

// failTo makes every transfer to an address fail.
func (f *fixture) failTo(addresses ...string) {
	f.bank.Fail = func(_, to string, _ sdk.Coin) error {
		for _, a := range addresses {
			if a == to {
				return errTransfer
			}
		}
		return nil
	}
}

func depositOf(a account, denom string, amount int64) *collateral.MsgDeposit {
	return &collateral.MsgDeposit{Depositor: a.Addr, OperationId: "more-" + denom, Vault: nameOf(a) + "/funds", Amount: sdk.NewInt64Coin(denom, amount)}
}
