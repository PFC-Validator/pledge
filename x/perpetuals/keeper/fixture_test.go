package keeper_test

import (
	"context"
	"encoding/hex"
	"slices"
	"strconv"
	"testing"
	"time"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	feeskeeper "github.com/terra-money/core/v2/x/fees/keeper"
	fees "github.com/terra-money/core/v2/x/fees/types"
	intentskeeper "github.com/terra-money/core/v2/x/intents/keeper"
	intents "github.com/terra-money/core/v2/x/intents/types"
	riskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	risktypes "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/perpetuals/keeper"
	"github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
	"github.com/terra-money/core/v2/x/vaults/vaultstest"
)

const (
	usd   = "uusd"
	idx   = "uidx"
	idx2  = "uother"
	mkt   = "acme/perp"
	mkt2  = "acme/other"
	otype = "acme/order"
	// A lot is 1,000 of the index and a tick 10 usd for a lot, so a price of
	// 100 ticks for a lot is 1 usd for one of the index.
	lot, tick = 1_000, 10
	feeBps    = 10
	wealth    = 1_000_000_000
)

var (
	owner      = markettest.Account("owner")
	riskAuth   = markettest.Account("riskauth")
	settleAuth = markettest.Account("settleauth")
	gov        = markettest.Account("gov")
	matcher    = markettest.Account("matcher")
	keep       = markettest.Account("keeper")
	community  = markettest.Account("community")

	alice = vaultstest.NewAccount("alice")
	bob   = vaultstest.NewAccount("bob")
	carol = vaultstest.NewAccount("carol")
	dave  = vaultstest.NewAccount("dave")
	stock = []string{types.StoreKey, intents.StoreKey, risktypes.StoreKey, fees.StoreKey, "bank"}
)

type account = vaultstest.Account

func n(v int64) sdkmath.Int { return sdkmath.NewInt(v) }

// pool is the community pool on top of the simulated bank.
type pool struct{ *markettest.Bank }

func (p pool) Balance(ctx context.Context, denom string) (sdkmath.LegacyDec, error) {
	return sdkmath.LegacyNewDecFromInt(p.Of(ctx, community, denom)), nil
}

func (p pool) FundCommunityPool(ctx context.Context, amount sdk.Coins, from sdk.AccAddress) error {
	return p.SendCoins(ctx, from, markettest.Addr(community), amount)
}

// fixture has the real modules for signed orders, fees and restrictions. The
// bank, the policy and the prices are simulated.
type fixture struct {
	*require.Assertions
	t       testing.TB
	ctx     sdk.Context
	keys    map[string]*storetypes.KVStoreKey
	bank    *markettest.Bank
	policy  *markettest.Policy
	prices  *markettest.Prices
	risk    *markettest.Risk
	intents *intentskeeper.Keeper
	fees    *feeskeeper.Keeper
	k       *keeper.Keeper
	msg     types.MsgServer
	qry     types.QueryServer
	ops     int
	// before is what refused compares with. An accepted order renews it.
	before []string
	events int
}

func bare(t testing.TB) *fixture {
	ctx, keys := markettest.Stores(stock...)
	f := &fixture{
		Assertions: require.New(t), t: t, ctx: ctx, keys: keys, bank: markettest.NewBank(keys["bank"]), prices: markettest.NewPrices(),
		policy: markettest.NewPolicy(map[string]string{"acme": owner}),
	}
	cdc := markettest.Codec()
	f.risk = markettest.NewRisk(ctx, keys[risktypes.StoreKey], f.policy)
	f.intents = intentskeeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[intents.StoreKey]), f.policy, gov)
	f.fees = feeskeeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[fees.StoreKey]), f.bank, pool{f.bank}, gov)
	f.k = keeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[types.StoreKey]), f.bank, f.intents, f.policy, f.risk.K.For(types.ModuleName, 1), f.prices, f.fees.TradeFees(), gov)
	f.risk.K.RegisterSubjects(risktypes.TypeMarket, f.k)
	f.intents.RegisterHandler(expected.HandlerPerpetualOrder, f.k.OrderHandler())
	f.msg, f.qry = keeper.NewMsgServerImpl(f.k), keeper.NewQueryServerImpl(f.k)
	return f
}

func config() types.Config {
	return types.Config{
		InitialMarginBps: 1_000, MaintenanceMarginBps: 500, FullMarginBps: 200, CloseFactorBps: 2_500, LiquidationBandBps: 100, LiquidationFeeBps: 100,
		LiquidatorShareBps: 5_000, FillBandBps: 1_000, MaxOpenLots: 1_000_000, MaxPositionLots: 500_000, MinInsurance: n(1_000), MaxPriceAgeSeconds: 60,
		MaxBasisBps: 125, FundingPeriodSeconds: 3_600, FundingGraceSeconds: 600, FundingShareBps: 10_000, MaxFundingBps: 100, PremiumMaxAgeSeconds: 1_800, MinPremiumLots: 1, MinVolumeBps: 1_000,
		MinPositionLots: 1, LiquidationCost: n(1),
	}
}

func terms(index string) types.Terms {
	return types.Terms{QuoteDenom: usd, IndexDenom: index, Lot: n(lot), Tick: n(tick), RiskAuthority: riskAuth, SettlementAuthority: settleAuth, NoticeBlocks: 5, FinalPriceSeconds: 1_000}
}

func scopeOf(id string) string { return risktypes.ScopeID(risktypes.TypeMarket, id) }

func scopeVersion() risktypes.ScopeVersion {
	normal, restricted, exit, halted := risktypes.State_STATE_NORMAL, risktypes.State_STATE_RESTRICTED, risktypes.State_STATE_EXIT_ONLY, risktypes.State_STATE_HALTED
	return risktypes.ScopeVersion{Actions: []risktypes.Action{
		markettest.Permit(types.ActionOpen, normal), markettest.Permit(types.ActionReduce, restricted), markettest.Permit(types.ActionLiquidate, restricted),
		markettest.Permit(types.ActionWithdrawMargin, normal), markettest.Permit(types.ActionExit, exit),
		markettest.Permit(risktypes.ActionReceive, halted), markettest.Permit(risktypes.ActionRecord, halted),
	}}
}

// create opens an inactive market with its scope.
func (f *fixture) create(id, index string, c types.Config) *types.MsgCreateMarketResponse {
	f.t.Helper()
	res, err := f.msg.CreateMarket(f.ctx, &types.MsgCreateMarket{Owner: owner, Id: id, Terms: terms(index), Config: c})
	f.NoError(err)
	f.scope(id, scopeVersion())
	return res
}

// scope registers a market's restrictions.
func (f *fixture) scope(id string, v risktypes.ScopeVersion) {
	f.t.Helper()
	h := riskkeeper.NativeHandler(types.ModuleName, 1)
	v.Scope, v.Handler, v.EventVersion = scopeOf(id), h, risktypes.EventVersion
	v.Recovery = risktypes.RecoveryRule{Guardian: markettest.Guardian, Requester: owner, Reconciler: h.Address, Authority: []string{riskAuth, settleAuth}, Threshold: 2, DelayBlocks: 2, ExpiryBlocks: 50}
	_, err := f.risk.Msg.RegisterScope(f.ctx, &risktypes.MsgRegisterScope{Owner: owner, NamespaceOwner: owner, Appointment: risktypes.Appointment_APPOINTMENT_GOVERNANCE, Version: v})
	f.NoError(err)
}

func (f *fixture) activate(id string, commitment []byte) error {
	_, err := f.msg.ActivateMarket(f.ctx, &types.MsgActivateMarket{Authority: gov, Market: id, Commitment: commitment})
	return err
}

// open creates and activates a market with an insurance and a price of 10,000.
func (f *fixture) open(id, index string, c types.Config, insurance int64) {
	f.t.Helper()
	res := f.create(id, index, c)
	f.quoteOf(index, 10_000)
	f.NoError(f.insure(id, insurance))
	f.NoError(f.activate(id, res.Commitment))
}

func empty(t testing.TB) *fixture {
	f := bare(t)
	f.NoError(f.intents.InitGenesis(f.ctx, *intents.DefaultGenesis()))
	schedule := fees.DefaultGenesis()
	schedule.Params.NoticeBlocks, schedule.Params.Guardian = 1, owner
	f.NoError(f.fees.InitGenesis(f.ctx, *schedule))
	f.NoError(f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	for _, a := range []string{alice.Addr, bob.Addr, carol.Addr, dave.Addr, owner} {
		f.bank.Add(f.ctx, markettest.Addr(a), usd, n(wealth))
	}
	_, err := f.intents.RegisterType(f.ctx, &intents.MsgRegisterType{Publisher: owner, Name: otype, Version: 1, Schema: otype, Handler: expected.HandlerPerpetualOrder, FillRule: intents.FillRule_FILL_RULE_PARTIAL})
	f.NoError(err)
	f.setFee(feeBps)
	return f
}

func setup(t testing.TB) *fixture {
	f := empty(t)
	f.open(mkt, idx, config(), 1_000_000)
	return f
}

// setFee schedules a rate and goes to the block where it is in force.
func (f *fixture) setFee(bps uint32) {
	f.t.Helper()
	active, err := feeskeeper.NewQueryServerImpl(f.fees).Schedule(f.ctx, &fees.QueryScheduleRequest{})
	f.NoError(err)
	_, err = feeskeeper.NewMsgServerImpl(f.fees).SetSchedule(f.ctx, &fees.MsgSetSchedule{Authority: gov, Schedule: fees.Schedule{
		Predecessor: active.Active.Revision, EffectiveHeight: f.ctx.BlockHeight() + 1, Reference: "proposal/1",
		Rules: []fees.Rule{{Module: "marketexecution", Action: "trade", Formula: fees.Formula_FORMULA_SHARE, RateBps: bps, Denoms: []string{usd}}},
	}})
	f.NoError(err)
	f.advance(0)
}

// quoteOf sets an index price in ticks, observed now.
func (f *fixture) quoteOf(index string, ticks int64) { f.prices.Set(f.ctx, index, usd, ticks, 2) }

func (f *fixture) quote(ticks int64) { f.quoteOf(idx, ticks) }

func (f *fixture) op() string { f.ops++; return "op-" + strconv.Itoa(f.ops) }

func sdkCoins(amount int64) sdk.Coins { return sdk.NewCoins(sdk.NewInt64Coin(usd, amount)) }

// advance begins a block some seconds later.
func (f *fixture) advance(seconds int64) {
	f.t.Helper()
	f.advanceWith(seconds, func() {})
}

// advanceWith lets new prices arrive before the module begins the block.
func (f *fixture) advanceWith(seconds int64, arrive func()) {
	f.t.Helper()
	f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + 1).WithBlockTime(f.ctx.BlockTime().Add(time.Duration(seconds) * time.Second)).WithEventManager(sdk.NewEventManager())
	arrive()
	f.NoError(f.risk.K.BeginBlocker(f.ctx))
	f.NoError(f.k.BeginBlocker(f.ctx))
}

func (f *fixture) insure(id string, amount int64) error {
	_, err := f.msg.FundInsurance(f.ctx, &types.MsgFundInsurance{Payer: owner, OperationId: f.op(), Market: id, Amount: n(amount)})
	return err
}

func (f *fixture) deposit(a account, id string, amount int64) error {
	_, err := f.msg.Deposit(f.ctx, &types.MsgDeposit{Payer: a.Addr, OperationId: f.op(), Market: id, Trader: a.Addr, Amount: n(amount)})
	return err
}

func (f *fixture) withdraw(a account, id string, amount int64) (int64, error) {
	res, err := f.msg.Withdraw(f.ctx, &types.MsgWithdraw{Trader: a.Addr, OperationId: f.op(), Market: id, Amount: n(amount)})
	if err != nil {
		return 0, err
	}
	return res.Amount.Int64(), nil
}

func (f *fixture) market(id string) *types.QueryMarketResponse {
	f.t.Helper()
	res, err := f.qry.Market(f.ctx, &types.QueryMarketRequest{Id: id})
	f.NoError(err)
	return res
}

func (f *fixture) position(a account, id string) *types.QueryPositionResponse {
	f.t.Helper()
	res, err := f.qry.Position(f.ctx, &types.QueryPositionRequest{Market: id, Trader: a.Addr})
	f.NoError(err)
	return res
}

// payload is an order under the rules and the fee of now.
func (f *fixture) payload(id string, side types.Side, price uint64) types.OrderPayload {
	f.t.Helper()
	m := f.market(id)
	return types.OrderPayload{Market: id, MarketVersion: m.Market.Config.Version, Side: side, Price: price, Fee: m.Fee}
}

func (f *fixture) doc(a account, p types.OrderPayload, lots uint64) intents.IntentDoc {
	f.t.Helper()
	b, err := p.Marshal()
	f.NoError(err)
	return intents.IntentDoc{
		ChainId: markettest.ChainID, Type: otype, TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte(otype)), Principal: a.Addr, Nonce: f.op(),
		Deadline: pledgeway.Deadline{Height: 1_000_000}, Denom: types.Contract(p.Market), Quantity: sdkmath.NewIntFromUint64(lots), Payload: b,
	}
}

func (f *fixture) submit(a account, doc intents.IntentDoc) (string, error) {
	f.t.Helper()
	b, _, err := doc.SigningBytes()
	f.NoError(err)
	signature, err := a.Key.Sign(b)
	f.NoError(err)
	id, _, err := f.intents.Submit(f.ctx, &intents.MsgSubmitIntent{Submitter: matcher, Doc: doc, PublicKey: a.Key.PubKey().Bytes(), Signature: signature})
	if err == nil && f.before != nil {
		f.remember()
	}
	return id, err
}

func (f *fixture) order(a account, id string, side types.Side, lots, price uint64) string {
	f.t.Helper()
	o, err := f.submit(a, f.doc(a, f.payload(id, side, price), lots))
	f.NoError(err)
	return o
}

func (f *fixture) reduceOnly(a account, id string, side types.Side, lots, price uint64) string {
	f.t.Helper()
	p := f.payload(id, side, price)
	p.ReduceOnly = true
	o, err := f.submit(a, f.doc(a, p, lots))
	f.NoError(err)
	return o
}

func (f *fixture) settle(id string, matches ...types.Match) (*types.MsgSettleFillsResponse, error) {
	return f.msg.SettleFills(f.ctx, &types.MsgSettleFills{Executor: matcher, Market: id, Matches: matches})
}

// trade settles two new orders.
func (f *fixture) trade(buyer, seller account, id string, lots, price uint64) error {
	f.t.Helper()
	_, err := f.settle(id, types.Match{
		FillId: f.op(), Lots: lots, Price: price, BuyOrder: f.order(buyer, id, types.Side_SIDE_BUY, lots, price), SellOrder: f.order(seller, id, types.Side_SIDE_SELL, lots, price),
	})
	return err
}

// liquidate closes lots of a position against a new order of a taker.
func (f *fixture) liquidate(who, taker account, id string, lots, price uint64) (types.Liquidation, error) {
	f.t.Helper()
	side := types.Side_SIDE_BUY
	if f.position(who, id).Position.Lots < 0 {
		side = types.Side_SIDE_SELL
	}
	res, err := f.msg.Liquidate(f.ctx, &types.MsgLiquidate{Liquidator: keep, OperationId: f.op(), Market: id, Trader: who.Addr, OrderId: f.order(taker, id, side, lots, price), Lots: lots, Price: price})
	if err != nil {
		return types.Liquidation{}, err
	}
	return res.Liquidation, nil
}

func (f *fixture) balance(address string) int64 { return f.bank.Of(f.ctx, address, usd).Int64() }

// sound requires that no coin was made or lost and that every record agrees
// with the others and with custody.
func (f *fixture) sound() {
	f.t.Helper()
	f.EqualValues(5*wealth, f.bank.Total(f.ctx, usd).Int64())
	f.NoError(f.k.CheckInvariant(f.ctx))
}

// restart exports every module, imports it into new stores and exports again.
func (f *fixture) restart() {
	f.t.Helper()
	next := bare(f.t)
	next.ctx = next.ctx.WithBlockHeight(f.ctx.BlockHeight()).WithBlockTime(f.ctx.BlockTime())
	f.bank.CopyTo(f.ctx, next.bank, next.ctx)
	next.bank.Fail, next.prices.Quotes, next.prices.Errors, next.policy.Refuse, next.ops = f.bank.Fail, f.prices.Quotes, f.prices.Errors, f.policy.Refuse, f.ops
	scopes, err := f.risk.K.ExportGenesis(f.ctx)
	f.NoError(err)
	f.NoError(next.risk.K.InitGenesis(next.ctx, *scopes))
	signed, err := f.intents.ExportGenesis(f.ctx)
	f.NoError(err)
	f.NoError(next.intents.InitGenesis(next.ctx, *signed))
	schedule, err := f.fees.ExportGenesis(f.ctx)
	f.NoError(err)
	f.NoError(next.fees.InitGenesis(next.ctx, *schedule))
	g := f.export()
	f.NoError(next.k.InitGenesis(next.ctx, *g))
	f.Equal(bytesOf(f, g), bytesOf(f, next.export()))
	*f = *next
}

func (f *fixture) export() *types.GenesisState {
	f.t.Helper()
	g, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	return g
}

func bytesOf(f *fixture, g *types.GenesisState) []byte {
	b, err := g.Marshal()
	f.NoError(err)
	return b
}

func (f *fixture) dump() (out []string) {
	for _, name := range stock {
		it := f.ctx.KVStore(f.keys[name]).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			out = append(out, name+" "+hex.EncodeToString(it.Key())+"="+hex.EncodeToString(it.Value()))
		}
		f.NoError(it.Close())
	}
	return out
}

// refused requires that do fails and leaves nothing behind. Without an error to
// compare with, any will do.
func (f *fixture) refused(want error, do func() error) error {
	f.t.Helper()
	f.remember()
	err := do()
	f.Error(err)
	if want != nil {
		f.ErrorIs(err, want)
	}
	f.True(slices.Equal(f.before, f.dump()), "a refused operation left writes behind: %v", err)
	f.Len(f.ctx.EventManager().Events(), f.events)
	f.before = nil
	return err
}

func (f *fixture) remember() { f.before, f.events = f.dump(), len(f.ctx.EventManager().Events()) }

type pairKey = collections.Pair[string, string]

var nilInt sdkmath.Int

func newMeter() storetypes.GasMeter { return storetypes.NewInfiniteGasMeter() }

// markets lists the markets, also of a module without parameters.
func (f *fixture) markets() []types.Market {
	all, err := market.Values(f.ctx, f.k.Markets)
	f.NoError(err)
	return all
}

// stored is the size of the module's state.
func (f *fixture) stored() (size int) {
	it := f.ctx.KVStore(f.keys[types.StoreKey]).Iterator(nil, nil)
	defer it.Close()
	for ; it.Valid(); it.Next() {
		size += len(it.Key()) + len(it.Value())
	}
	return size
}
