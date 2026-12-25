package keeper_test

import (
	"strconv"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	queuekeeper "github.com/terra-money/core/v2/x/liquidationqueue/keeper"
	queuetypes "github.com/terra-money/core/v2/x/liquidationqueue/types"
	"github.com/terra-money/core/v2/x/marketrisk/keeper"
	"github.com/terra-money/core/v2/x/marketrisk/types"
	risktypes "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
)

const (
	usd    = "uusd"
	gold   = "ugold"
	silver = "usilver"
	mkt    = "acme/gold"
	mkt2   = "acme/silver"
	delay  = 60
)

var (
	owner      = markettest.Account("owner")
	riskAuth   = markettest.Account("riskauth")
	settleAuth = markettest.Account("settleauth")
	lender     = markettest.Account("lender")
	alice      = markettest.Account("alice")
	bob        = markettest.Account("bob")
	bidder     = markettest.Account("bidder")
	keep       = markettest.Account("keeper")
	gov        = markettest.Account("gov")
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
	q      *queuekeeper.Keeper
	qmsg   queuetypes.MsgServer
	k      *keeper.Keeper
	msg    types.MsgServer
	qry    types.QueryServer
	ops    int
	// throughput is what the scope of the next market budgets for liquidations.
	throughput int64
	// breaker, when not zero, restricts that market once so much is sold.
	breaker int64
}

// bare wires the real market, queue and operational risk modules.
func bare(t *testing.T) *fixture {
	ctx, keys := markettest.Stores(types.StoreKey, queuetypes.StoreKey, risktypes.StoreKey, "bank")
	f := &fixture{
		Assertions: require.New(t), t: t, ctx: ctx, bank: markettest.NewBank(keys["bank"]), prices: markettest.NewPrices(),
		policy: markettest.NewPolicy(map[string]string{"acme": owner}), throughput: 1_000_000,
	}
	f.risk = markettest.NewRisk(ctx, keys[risktypes.StoreKey], f.policy)
	f.q = queuekeeper.NewKeeper(markettest.Codec(), runtime.NewKVStoreService(keys[queuetypes.StoreKey]), f.bank, f.policy, gov)
	f.k = keeper.NewKeeper(markettest.Codec(), runtime.NewKVStoreService(keys[types.StoreKey]), f.bank, f.policy,
		f.risk.K.For(types.ModuleName, 1), f.prices, f.q.For(types.ModuleName), gov)
	f.risk.K.RegisterSubjects(risktypes.TypeMarket, f.k)
	f.qmsg, f.msg, f.qry = queuekeeper.NewMsgServerImpl(f.q), keeper.NewMsgServerImpl(f.k), keeper.NewQueryServerImpl(f.k)
	return f
}

func config(queue string) types.Config {
	return types.Config{
		Queue: queue, BorrowLtvBps: 6_000, LiquidationLtvBps: 7_500, FullLtvBps: 8_800, CloseFactorBps: 5_000, MaxDiscountBps: 1_000,
		MinDebt: n(100), DebtCeiling: n(10_000_000), MinPartialRepay: n(50), MaxPriceAgeSeconds: 3_600, MaxReserveDraw: n(300),
	}
}

func terms(collateral string) types.Terms {
	return types.Terms{
		CollateralDenom: collateral, DebtDenom: usd, Lender: lender, RiskAuthority: riskAuth, SettlementAuthority: settleAuth, NoticeBlocks: 10,
		LossRule: types.LossRule_LOSS_RULE_LENDER_BEARS, FinalPriceSeconds: 1_000, ExitSeconds: 500,
	}
}

func scopeOf(id string) string { return risktypes.ScopeID(risktypes.TypeMarket, id) }

func scopeVersion(collateral string, throughput int64) risktypes.ScopeVersion {
	normal, restricted, exit := risktypes.State_STATE_NORMAL, risktypes.State_STATE_RESTRICTED, risktypes.State_STATE_EXIT_ONLY
	sold := markettest.Rolling("throughput", collateral, throughput, 5)
	sold.MaxPerOperation = sold.Capacity
	return risktypes.ScopeVersion{
		Actions: []risktypes.Action{
			markettest.Permit(types.ActionBorrow, normal, "loans"), markettest.Permit(types.ActionWithdrawMargin, normal),
			markettest.Permit(types.ActionLiquidate, normal, "throughput"), markettest.Permit(types.ActionExit, exit), markettest.Permit(types.ActionRedeem, restricted),
			markettest.Permit(types.ActionSettle, exit), markettest.Permit(risktypes.ActionReceive, risktypes.State_STATE_HALTED), markettest.Permit(risktypes.ActionRecord, risktypes.State_STATE_HALTED),
		},
		Budgets: []risktypes.Budget{markettest.Rolling("loans", usd, 50_000_000, 5), sold},
		Signals: []risktypes.Signal{markettest.Watch(types.SignalDeficit, types.SignalUnit, types.ModuleName), markettest.Watch(types.SignalCustodyGap, types.SignalUnit, types.ModuleName)},
		Triggers: []risktypes.Trigger{
			markettest.Above("deficit_open", types.SignalDeficit, 1_000, 1, restricted), markettest.Above("gap_open", types.SignalCustodyGap, 1, 0, exit),
		},
	}
}

// open creates a market with its queue, its scope and funds of its lender.
func (f *fixture) open(id, queue, collateral string, slots ...uint32) {
	f.t.Helper()
	_, err := f.qmsg.CreateQueue(f.ctx, &queuetypes.MsgCreateQueue{Owner: owner, Id: queue, Terms: queuetypes.Terms{
		Market: id, Handler: types.ModuleName, CollateralDenom: collateral, SettlementDenom: usd, DiscountsBps: slots, ActivationDelaySeconds: delay,
		MinBid: n(1), MaxSlotsPerFill: uint32(len(slots)), LiquidatorFeeBps: 100, ReserveFeeBps: 50,
	}})
	f.NoError(err)
	_, err = f.msg.CreateMarket(f.ctx, &types.MsgCreateMarket{Owner: owner, RiskAuthority: riskAuth, Id: id, Terms: terms(collateral), Config: config(queue)})
	f.NoError(err)
	version := scopeVersion(collateral, f.throughput)
	if f.breaker > 0 {
		version.Triggers = append(version.Triggers, risktypes.Trigger{
			Id: "sold", Kind: risktypes.TriggerKind_TRIGGER_KIND_BUDGET, Budget: "throughput",
			Bound: n(f.breaker), ClearBound: n(0), TargetState: risktypes.State_STATE_RESTRICTED,
		})
	}
	f.risk.Register(f.t, f.ctx, owner, scopeOf(id), types.ModuleName, version)
	f.bank.Add(f.ctx, markettest.Addr(lender), usd, n(10_000_000))
	_, err = f.msg.Supply(f.ctx, &types.MsgSupply{Lender: lender, OperationId: f.op(), Market: id, Amount: n(1_000_000)})
	f.NoError(err)
	// The scope refuses loans until it has heard its signals.
	_, err = f.msg.Observe(f.ctx, &types.MsgObserve{Signer: keep, Market: id})
	f.NoError(err)
}

func setup(t *testing.T) *fixture {
	f := bare(t)
	queue := queuetypes.DefaultGenesis()
	queue.Params.MaxOpenBids = queuetypes.Ceilings().MaxOpenBids
	f.NoError(f.q.InitGenesis(f.ctx, *queue))
	f.NoError(f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	for _, a := range []string{alice, bob} {
		f.bank.Add(f.ctx, markettest.Addr(a), gold, n(1_000_000))
		f.bank.Add(f.ctx, markettest.Addr(a), silver, n(1_000_000))
		f.bank.Add(f.ctx, markettest.Addr(a), usd, n(100_000))
	}
	f.bank.Add(f.ctx, markettest.Addr(bidder), usd, n(1_000_000_000))
	f.bank.Add(f.ctx, markettest.Addr(owner), usd, n(1_000_000_000))
	f.open(mkt, "acme/q1", gold, 0, 500, 1_000)
	f.quote(100)
	return f
}

func (f *fixture) quote(price int64) { f.prices.Set(f.ctx, gold, usd, price, 0) }

func (f *fixture) op() string { f.ops++; return "op" + strconv.Itoa(f.ops) }

// advance begins a block some seconds later.
func (f *fixture) advance(seconds int64) {
	f.t.Helper()
	f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + 1).WithBlockTime(f.ctx.BlockTime().Add(time.Duration(seconds) * time.Second)).WithEventManager(sdk.NewEventManager())
	f.NoError(f.risk.K.BeginBlocker(f.ctx))
	f.NoError(f.q.BeginBlocker(f.ctx))
	f.NoError(f.k.BeginBlocker(f.ctx))
}

// blocks begins several blocks and keeps the time.
func (f *fixture) blocks(count int) {
	for range count {
		f.advance(0)
	}
}

func (f *fixture) bid(queue string, slot uint32, amount int64) uint64 {
	f.t.Helper()
	r, err := f.qmsg.PlaceBid(f.ctx, &queuetypes.MsgPlaceBid{Bidder: bidder, OperationId: f.op(), Queue: queue, Slot: slot, Amount: sdk.NewInt64Coin(usd, amount)})
	f.NoError(err)
	return r.Bid
}

func (f *fixture) deposit(who, id string, amount int64) error {
	_, err := f.msg.DepositCollateral(f.ctx, &types.MsgDepositCollateral{Payer: who, OperationId: f.op(), Market: id, Borrower: who, Amount: n(amount)})
	return err
}

func (f *fixture) withdraw(who, id string, amount int64) error {
	_, err := f.msg.WithdrawCollateral(f.ctx, &types.MsgWithdrawCollateral{Borrower: who, OperationId: f.op(), Market: id, Amount: n(amount)})
	return err
}

func (f *fixture) borrow(who, id string, amount int64) error {
	_, err := f.msg.Borrow(f.ctx, &types.MsgBorrow{Borrower: who, OperationId: f.op(), Market: id, Amount: n(amount)})
	return err
}

func (f *fixture) repay(who, id string, amount int64) error {
	_, err := f.msg.Repay(f.ctx, &types.MsgRepay{Payer: who, OperationId: f.op(), Market: id, Borrower: who, Amount: n(amount)})
	return err
}

func (f *fixture) liquidate(who, id string) (*types.MsgLiquidateResponse, error) {
	return f.msg.Liquidate(f.ctx, &types.MsgLiquidate{Liquidator: keep, OperationId: f.op(), Market: id, Borrower: who, MinRepay: n(0), MaxCollateral: n(0)})
}

func (f *fixture) mark(who, id string) int64 {
	f.t.Helper()
	r, err := f.msg.MarkPosition(f.ctx, &types.MsgMarkPosition{Signer: keep, Market: id, Borrower: who})
	f.NoError(err)
	return r.Impaired.Int64()
}

// loan opens a position.
func (f *fixture) loan(who, id string, collateral, debt int64) {
	f.t.Helper()
	f.NoError(f.deposit(who, id, collateral))
	f.NoError(f.borrow(who, id, debt))
}

func (f *fixture) market(id string) types.Market {
	f.t.Helper()
	r, err := f.qry.Market(f.ctx, &types.QueryMarketRequest{Id: id})
	f.NoError(err)
	return r.Market
}

// position returns the collateral, debt and credit of an account.
func (f *fixture) position(who, id string) []int64 {
	r, err := f.qry.Position(f.ctx, &types.QueryPositionRequest{Market: id, Borrower: who})
	if err != nil {
		return []int64{0, 0, 0}
	}
	return []int64{r.Position.Collateral.Int64(), r.Position.Debt.Int64(), r.Position.Credit.Int64()}
}

func (f *fixture) last(id string) types.Liquidation {
	f.t.Helper()
	r, err := f.qry.Liquidations(f.ctx, &types.QueryLiquidationsRequest{Market: id})
	f.NoError(err)
	f.NotEmpty(r.Liquidations)
	return r.Liquidations[len(r.Liquidations)-1]
}

func (f *fixture) of(who, denom string) int64 { return f.bank.Of(f.ctx, who, denom).Int64() }

func (f *fixture) sound() {
	f.t.Helper()
	f.NoError(f.k.CheckInvariant(f.ctx))
	f.NoError(f.q.CheckInvariant(f.ctx))
}

func (f *fixture) state() (*types.GenesisState, *queuetypes.GenesisState) {
	f.t.Helper()
	g, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	q, err := f.q.ExportGenesis(f.ctx)
	f.NoError(err)
	return g, q
}

// restart exports every module into new ones with the same balances.
func (f *fixture) restart() {
	f.t.Helper()
	g, q := f.state()
	r, err := f.risk.K.ExportGenesis(f.ctx)
	f.NoError(err)
	next := bare(f.t)
	next.ctx = next.ctx.WithBlockHeight(f.ctx.BlockHeight()).WithBlockTime(f.ctx.BlockTime())
	f.bank.CopyTo(f.ctx, next.bank, next.ctx)
	f.NoError(next.risk.K.InitGenesis(next.ctx, *r))
	f.NoError(next.q.InitGenesis(next.ctx, *q))
	f.NoError(next.k.InitGenesis(next.ctx, *g))
	again, queue := next.state()
	f.Equal(g, again)
	f.Equal(q, queue)
	next.ops = f.ops
	next.prices.Quotes, next.prices.Errors = f.prices.Quotes, f.prices.Errors
	*f = *next
}
