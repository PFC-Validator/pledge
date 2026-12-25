package pledgeway_test

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	minttypes "github.com/cosmos/cosmos-sdk/x/mint/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	fees "github.com/terra-money/core/v2/x/fees/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	queue "github.com/terra-money/core/v2/x/liquidationqueue/types"
	marketdata "github.com/terra-money/core/v2/x/marketdata/types"
	spot "github.com/terra-money/core/v2/x/marketexecution/types"
	lend "github.com/terra-money/core/v2/x/marketrisk/types"
	riskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	risk "github.com/terra-money/core/v2/x/operationalrisk/types"
	perps "github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
	policy "github.com/terra-money/core/v2/x/policy/types"
	poolguard "github.com/terra-money/core/v2/x/poolguard/types"
	priceoracle "github.com/terra-money/core/v2/x/priceoracle/types"
	vaults "github.com/terra-money/core/v2/x/vaults/types"
)

const (
	dGold, dSilver = "ugold", "usilver"
	dRich          = 1_000_000_000_000
)

var dStates = []string{"vaults", "marketexecution", "marketrisk", "liquidationqueue", "poolguard", "perpetuals", "marketprivacy", "marketapps",
	"lpbook", "liquidity", "incentives", "fees", "marketdata", "operationalrisk", "collateral", "intents", "policy", "bank"}

func dn(v int64) sdkmath.Int { return sdkmath.NewInt(v) }

func dusd(v int64) sdk.Coin { return sdk.NewInt64Coin(Denom, v) }

// dWorld is the application with every market module in it.
type dWorld struct {
	*Chain
	ops   int
	price map[string]int64
	// throughput is how much collateral a loan market sells in five blocks.
	throughput int64
	// breaker is how much of that restricts a loan market, if not zero.
	breaker int64
	// perpBudget is how much a perpetual market liquidates in five blocks. Zero
	// is no limit.
	perpBudget int64
	// told are the events of the last message that went through.
	told []abci.Event
}

func (w *dWorld) op() string { w.ops++; return "d-" + strconv.Itoa(w.ops) }

func (w *dWorld) who(name string) string { return newActor("d " + name).String() }

func (w *dWorld) fund(name string, coins ...sdk.Coin) {
	w.t.Helper()
	all := sdk.NewCoins(coins...)
	require.NoError(w.t, w.App.Keepers.BankKeeper.MintCoins(w.Ctx, minttypes.ModuleName, all))
	require.NoError(w.t, w.App.Keepers.BankKeeper.SendCoinsFromModuleToAccount(w.Ctx, minttypes.ModuleName, newActor("d "+name).Acc(), all))
}

func (w *dWorld) has(address, denom string) int64 {
	return w.App.Keepers.BankKeeper.GetBalance(w.Ctx, sdk.MustAccAddressFromBech32(address), denom).Amount.Int64()
}

// send runs a message as a transaction, whoever has to sign it.
func (w *dWorld) send(msg sdk.Msg, res proto.Message) (err error) {
	w.t.Helper()
	*w.txs++
	ctx, write := w.Ctx.CacheContext()
	ctx = ctx.WithTxBytes([]byte(fmt.Sprintf("test transaction %d", *w.txs)))
	h := w.App.MsgServiceRouter().Handler(msg)
	require.NotNil(w.t, h, "no handler for %s", sdk.MsgTypeURL(msg))
	out, err := h(ctx, msg)
	if err != nil {
		return err
	}
	write()
	w.told = out.Events
	if res != nil {
		require.NoError(w.t, proto.Unmarshal(out.MsgResponses[0].Value, res))
	}
	return nil
}

func (w *dWorld) do(msg sdk.Msg, res proto.Message) {
	w.t.Helper()
	require.NoError(w.t, w.send(msg, res), sdk.MsgTypeURL(msg))
}

// quote stores a price, in units of a tenth of a dollar cent, as the
// validators' votes would.
func (w *dWorld) quote(denom string, value int64) {
	w.t.Helper()
	w.price[denom] = value
	require.NoError(w.t, w.App.Keepers.PriceOracleKeeper.Prices.Set(w.Ctx, collections.Join(denom[1:]+"-usd", w.Height()), priceoracle.Price{
		Feed: denom[1:] + "-usd", Version: 1, Value: dn(value), Decimals: 3, Base: denom[1:], Quote: "USD",
		SignedHeight: w.Height() - 1, AppliedHeight: w.Height(), ObservedAt: w.Unix(), Power: 3, TotalPower: 3,
	}))
}

// next goes on some blocks with fresh prices.
func (w *dWorld) next(blocks int) {
	w.t.Helper()
	for range blocks {
		w.NextBlock(1)
		for _, d := range []string{dGold, dSilver} {
			w.quote(d, w.price[d])
		}
	}
}

func dNew(t testing.TB) *dWorld {
	w := &dWorld{Chain: New(t), price: map[string]int64{dGold: 100_000, dSilver: 100_000}, throughput: 1_000_000_000}
	w.do(&policy.MsgCreateNamespace{Owner: w.who("owner"), Name: "acme"}, nil)
	asset := func(a marketdata.Asset) marketdata.Ref {
		var res marketdata.MsgSetAssetResponse
		w.do(&marketdata.MsgSetAsset{Authority: w.Gov(), Asset: a}, &res)
		return marketdata.Ref{Id: res.Binding.Id, Version: res.Binding.Version}
	}
	bank := func(denom string) marketdata.Ref {
		return asset(marketdata.Asset{ChainId: ChainID, Kind: marketdata.AssetKind_ASSET_KIND_BANK, Reference: denom, Symbol: denom, Decimals: 6})
	}
	quote := bank(Denom)
	for _, d := range []string{dGold, dSilver} {
		name := d[1:]
		w.do(&priceoracle.MsgSetFeed{Authority: w.Gov(), Feed: priceoracle.Feed{
			Id: name + "-usd", Version: 1, Base: name, Quote: "USD", Decimals: 3, MinValue: sdkmath.OneInt(), MaxValue: dn(1_000_000_000_000),
			MaxAgeSeconds: 3_600, MaxAheadSeconds: 5, StaleAfterBlocks: 20, StaleAfterSeconds: 86_400, ActivationHeight: w.Height() + 1, Source: "fixture",
		}}, nil)
		w.do(&marketdata.MsgSetSource{Authority: w.Gov(), Source: marketdata.Source{
			Id: name + "-usd", Base: bank(d), Quote: quote, Decimals: 3, MaxAgeSeconds: 80_000, MinValue: sdkmath.ZeroInt(), MaxValue: sdkmath.ZeroInt(),
			Input: &marketdata.Source_Reference{Reference: &marketdata.Reference{Feed: name + "-usd", FeedVersion: 1, Base: name, Quote: "USD"}},
		}}, nil)
		w.do(&marketdata.MsgSetPin{Authority: w.Gov(), Pin: marketdata.Pin{BaseDenom: d, QuoteDenom: Denom, Source: marketdata.Ref{Id: name + "-usd", Version: 1}}}, nil)
	}
	params, err := w.App.Keepers.FeesKeeper.Params.Get(w.Ctx)
	require.NoError(t, err)
	params.NoticeBlocks = 1
	require.NoError(t, w.App.Keepers.FeesKeeper.Params.Set(w.Ctx, params))
	w.setFee(10)
	w.next(2)
	for _, name := range []string{"owner", "lender", "alice", "bob", "carol", "dave", "erin", "bidder", "keeper", "eve"} {
		w.fund(name, dusd(dRich), sdk.NewInt64Coin(dGold, dRich), sdk.NewInt64Coin(dSilver, dRich))
	}
	for name, handler := range map[string]string{"acme/perp-order": expected.HandlerPerpetualOrder, "acme/spot-order": expected.HandlerOrder} {
		w.do(&intents.MsgRegisterType{Publisher: w.who("owner"), Name: name, Version: 1, Schema: name, Handler: handler, FillRule: intents.FillRule_FILL_RULE_PARTIAL}, nil)
	}
	return w
}

// setFee schedules a rate for every trade. It is in force after two blocks.
func (w *dWorld) setFee(bps uint32, shares ...fees.Share) {
	w.t.Helper()
	revision, _, err := w.App.Keepers.FeesKeeper.TradeFees().TradeFee(w.Ctx, "acme/any")
	require.NoError(w.t, err)
	w.do(&fees.MsgSetSchedule{Authority: w.Gov(), Schedule: fees.Schedule{Predecessor: revision, EffectiveHeight: w.Height() + 2, Reference: "proposal/1",
		Rules: []fees.Rule{{Module: "marketexecution", Action: "trade", Formula: fees.Formula_FORMULA_SHARE, RateBps: bps, Denoms: []string{dGold, dSilver, Denom}, Shares: shares}}}}, nil)
}

func (w *dWorld) community(denom string) int64 {
	p, err := w.App.Keepers.DistrKeeper.FeePool.Get(w.Ctx)
	require.NoError(w.t, err)
	return p.CommunityPool.AmountOf(denom).TruncateInt64()
}

// scope registers an object's restrictions. The module itself reconciles them.
func (w *dWorld) scope(owner, kind, object, module string, v risk.ScopeVersion) string {
	w.t.Helper()
	h := riskkeeper.NativeHandler(module, 1)
	v.Scope, v.Handler, v.EventVersion = risk.ScopeID(kind, object), h, risk.EventVersion
	v.Recovery = risk.RecoveryRule{Guardian: w.who("guardian"), Requester: owner, Reconciler: h.Address, Authority: []string{w.who("rec1"), w.who("rec2")}, Threshold: 2, DelayBlocks: 2, ExpiryBlocks: 50}
	w.do(&risk.MsgRegisterScope{Owner: owner, NamespaceOwner: owner, Appointment: risk.Appointment_APPOINTMENT_GOVERNANCE, Version: v}, nil)
	return v.Scope
}

const (
	dNormal, dRestricted = risk.State_STATE_NORMAL, risk.State_STATE_RESTRICTED
	dExitOnly, dHalted   = risk.State_STATE_EXIT_ONLY, risk.State_STATE_HALTED
)

// perp opens a market whose lot is worth 1,000 units of the index and whose
// tick is 10 dollars for a lot. At a price of 100 dollars it is at 10,000.
func (w *dWorld) perp(id, index string, insurance int64, change ...func(*perps.Config)) {
	w.t.Helper()
	require.NoError(w.t, w.openPerp(id, index, insurance, change...))
}

// openPerp returns why a market cannot go live.
func (w *dWorld) openPerp(id, index string, insurance int64, change ...func(*perps.Config)) error {
	w.t.Helper()
	c := perps.Config{
		InitialMarginBps: 1_000, MaintenanceMarginBps: 500, FullMarginBps: 200, CloseFactorBps: 2_500, LiquidationBandBps: 100, LiquidationFeeBps: 100,
		LiquidatorShareBps: 5_000, FillBandBps: 1_000, MaxOpenLots: 1_000_000, MaxPositionLots: 500_000, MinInsurance: dn(1_000), MaxPriceAgeSeconds: 60,
		MaxBasisBps: 125, MinVolumeBps: 1, FundingPeriodSeconds: 3_600, FundingGraceSeconds: 600, FundingShareBps: 10_000, MaxFundingBps: 100, PremiumMaxAgeSeconds: 1_800, MinPremiumLots: 1,
		MinPositionLots: 1, LiquidationCost: dn(1),
	}
	for _, f := range change {
		f(&c)
	}
	var res perps.MsgCreateMarketResponse
	w.do(&perps.MsgCreateMarket{Owner: w.who("owner"), Id: id, Config: c, Terms: perps.Terms{QuoteDenom: Denom, IndexDenom: index, Lot: dn(1_000), Tick: dn(10),
		RiskAuthority: w.who("riskauth"), SettlementAuthority: w.who("settleauth"), NoticeBlocks: 5, FinalPriceSeconds: 1_000}}, &res)
	var budgets []risk.Budget
	var limits []string
	if w.perpBudget > 0 {
		budgets, limits = []risk.Budget{markettest.Rolling("throughput", Denom, w.perpBudget, 5)}, []string{"throughput"}
	}
	w.scope(w.who("owner"), risk.TypeMarket, id, perps.ModuleName, risk.ScopeVersion{Budgets: budgets, Actions: []risk.Action{
		markettest.Permit(perps.ActionOpen, dNormal), markettest.Permit(perps.ActionReduce, dRestricted), markettest.Permit(perps.ActionLiquidate, dRestricted, limits...),
		markettest.Permit(perps.ActionWithdrawMargin, dNormal), markettest.Permit(perps.ActionExit, dExitOnly),
		markettest.Permit(risk.ActionReceive, dHalted), markettest.Permit(risk.ActionRecord, dHalted),
	}})
	w.do(&perps.MsgFundInsurance{Payer: w.who("owner"), OperationId: w.op(), Market: id, Amount: dn(insurance)}, nil)
	return w.send(&perps.MsgActivateMarket{Authority: w.Gov(), Market: id, Commitment: res.Commitment}, nil)
}

func (w *dWorld) margin(name, id string, amount int64) {
	w.t.Helper()
	w.do(&perps.MsgDeposit{Payer: w.who(name), OperationId: w.op(), Market: id, Trader: w.who(name), Amount: dn(amount)}, nil)
}

func (w *dWorld) perpMarket(id string) perps.Market {
	w.t.Helper()
	m, err := w.App.Keepers.PerpetualsKeeper.Markets.Get(w.Ctx, id)
	require.NoError(w.t, err)
	return m
}

func (w *dWorld) perpPosition(name, id string) perps.Position {
	p, err := w.App.Keepers.PerpetualsKeeper.Positions.Get(w.Ctx, collections.Join(id, w.who(name)))
	if err != nil {
		return perps.NewPosition(w.perpMarket(id), w.who(name))
	}
	return p
}

func (w *dWorld) sign(name, kind, denom string, amount sdkmath.Int, payload []byte, deadline int64) *intents.MsgSubmitIntent {
	w.t.Helper()
	a := newActor("d " + name)
	doc := intents.IntentDoc{ChainId: ChainID, Type: kind, TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte(kind)), Principal: a.String(), Nonce: w.op(),
		Deadline: pledgeway.Deadline{Height: deadline}, Denom: denom, Quantity: amount, Payload: payload}
	body, err := pledgeway.SigningBytes(pledgeway.IntentDomain, &doc)
	require.NoError(w.t, err)
	signature, err := a.Priv.Sign(body)
	require.NoError(w.t, err)
	return &intents.MsgSubmitIntent{Submitter: w.who("keeper"), Doc: doc, PublicKey: a.Priv.PubKey().Bytes(), Signature: signature}
}

// perpOrder signs and submits an order and returns its ID.
func (w *dWorld) perpOrder(name, id string, side perps.Side, lots, price uint64, reduceOnly bool) string {
	w.t.Helper()
	revision, bps, err := w.App.Keepers.FeesKeeper.TradeFees().TradeFee(w.Ctx, id)
	require.NoError(w.t, err)
	p := perps.OrderPayload{Market: id, MarketVersion: w.perpMarket(id).Config.Version, Side: side, Price: price, ReduceOnly: reduceOnly}
	p.Fee.Revision, p.Fee.Bps = revision, bps
	b, err := p.Marshal()
	require.NoError(w.t, err)
	var res intents.MsgSubmitIntentResponse
	w.do(w.sign(name, "acme/perp-order", perps.Contract(id), sdkmath.NewIntFromUint64(lots), b, 1_000_000), &res)
	return res.IntentId
}

// trade settles a purchase between two traders.
func (w *dWorld) trade(buyer, seller, id string, lots, price uint64) error {
	w.t.Helper()
	return w.send(&perps.MsgSettleFills{Executor: w.who("keeper"), Market: id, Matches: []perps.Match{{FillId: w.op(), Lots: lots, Price: price,
		BuyOrder: w.perpOrder(buyer, id, perps.Side_SIDE_BUY, lots, price, false), SellOrder: w.perpOrder(seller, id, perps.Side_SIDE_SELL, lots, price, false)}}}, nil)
}

// closeOut liquidates lots of a position against a new order.
func (w *dWorld) closeOut(trader, taker, id string, lots, price uint64) (perps.Liquidation, error) {
	w.t.Helper()
	side := perps.Side_SIDE_BUY
	if w.perpPosition(trader, id).Lots < 0 {
		side = perps.Side_SIDE_SELL
	}
	var res perps.MsgLiquidateResponse
	err := w.send(&perps.MsgLiquidate{Liquidator: w.who("keeper"), OperationId: w.op(), Market: id, Trader: w.who(trader),
		OrderId: w.perpOrder(taker, id, side, lots, price, false), Lots: lots, Price: price}, &res)
	return res.Liquidation, err
}

// lending opens a market of loans with its queue and its restrictions. Its
// lender supplies funds.
func (w *dWorld) lending(owner, id, denom string, supply int64, change ...func(*lend.Config, *queue.Terms)) {
	w.t.Helper()
	c := lend.Config{Queue: id + "-queue", BorrowLtvBps: 6_000, LiquidationLtvBps: 7_500, FullLtvBps: 8_800, CloseFactorBps: 5_000, MaxDiscountBps: 1_000,
		MinDebt: dn(100), DebtCeiling: dn(100_000_000), MinPartialRepay: dn(50), MaxPriceAgeSeconds: 3_600, MaxReserveDraw: dn(300)}
	q := queue.Terms{Market: id, Handler: lend.ModuleName, CollateralDenom: denom, SettlementDenom: Denom, DiscountsBps: []uint32{0, 500, 1_000}, ActivationDelaySeconds: 20,
		MinBid: dn(1), MaxSlotsPerFill: 3, LiquidatorFeeBps: 100, ReserveFeeBps: 50}
	for _, f := range change {
		f(&c, &q)
	}
	w.do(&queue.MsgCreateQueue{Owner: w.who(owner), Id: c.Queue, Terms: q}, nil)
	w.do(&lend.MsgCreateMarket{Owner: w.who(owner), RiskAuthority: w.who("riskauth"), Id: id, Config: c, Terms: lend.Terms{CollateralDenom: denom, DebtDenom: Denom, Lender: w.who("lender"),
		RiskAuthority: w.who("riskauth"), SettlementAuthority: w.who("settleauth"), NoticeBlocks: 10, LossRule: lend.LossRule_LOSS_RULE_LENDER_BEARS, FinalPriceSeconds: 1_000, ExitSeconds: 500}}, nil)
	v := risk.ScopeVersion{
		Actions: []risk.Action{
			markettest.Permit(lend.ActionBorrow, dNormal, "loans"), markettest.Permit(lend.ActionWithdrawMargin, dNormal),
			markettest.Permit(lend.ActionLiquidate, dNormal, "throughput"), markettest.Permit(lend.ActionExit, dExitOnly), markettest.Permit(lend.ActionRedeem, dRestricted),
			markettest.Permit(lend.ActionSettle, dExitOnly), markettest.Permit(risk.ActionReceive, dHalted), markettest.Permit(risk.ActionRecord, dHalted),
		},
		Budgets: []risk.Budget{markettest.Rolling("loans", Denom, 5_000_000_000, 5), markettest.Rolling("throughput", denom, w.throughput, 5)},
		Signals: []risk.Signal{markettest.Watch(lend.SignalDeficit, lend.SignalUnit, lend.ModuleName), markettest.Watch(lend.SignalCustodyGap, lend.SignalUnit, lend.ModuleName)},
		Triggers: []risk.Trigger{
			markettest.Above("deficit_open", lend.SignalDeficit, 1_000_000_000, 1, dRestricted), markettest.Above("gap_open", lend.SignalCustodyGap, 1, 0, dExitOnly),
		},
	}
	if w.breaker > 0 {
		for i := range v.Actions {
			if v.Actions[i].Name == lend.ActionLiquidate {
				v.Actions[i] = markettest.Permit(lend.ActionLiquidate, dRestricted, "throughput")
			}
		}
		v.Triggers = append(v.Triggers, risk.Trigger{Id: "many_sales", Kind: risk.TriggerKind_TRIGGER_KIND_BUDGET, Budget: "throughput", Bound: dn(w.breaker), ClearBound: dn(1), TargetState: dRestricted})
	}
	w.scope(w.who(owner), risk.TypeMarket, id, lend.ModuleName, v)
	w.do(&lend.MsgSupply{Lender: w.who("lender"), OperationId: w.op(), Market: id, Amount: dn(supply)}, nil)
	w.do(&lend.MsgObserve{Signer: w.who("keeper"), Market: id}, nil)
}

func (w *dWorld) loan(name, id string, amount, debt int64) {
	w.t.Helper()
	w.do(&lend.MsgDepositCollateral{Payer: w.who(name), OperationId: w.op(), Market: id, Borrower: w.who(name), Amount: dn(amount)}, nil)
	w.do(&lend.MsgBorrow{Borrower: w.who(name), OperationId: w.op(), Market: id, Amount: dn(debt)}, nil)
}

func (w *dWorld) bid(name, queueID string, slot uint32, amount int64) (uint64, error) {
	w.t.Helper()
	var res queue.MsgPlaceBidResponse
	err := w.send(&queue.MsgPlaceBid{Bidder: w.who(name), OperationId: w.op(), Queue: queueID, Slot: slot, Amount: dusd(amount)}, &res)
	return res.Bid, err
}

func (w *dWorld) seize(name, id string) (lend.MsgLiquidateResponse, error) {
	w.t.Helper()
	var res lend.MsgLiquidateResponse
	return res, w.send(&lend.MsgLiquidate{Liquidator: w.who("keeper"), OperationId: w.op(), Market: id, Borrower: w.who(name), MinRepay: dn(0), MaxCollateral: dn(0)}, &res)
}

func (w *dWorld) lendPosition(name, id string) lend.Position {
	p, err := w.App.Keepers.MarketRiskKeeper.Positions.Get(w.Ctx, collections.Join(id, w.who(name)))
	if err != nil {
		return lend.Position{Collateral: dn(0), Debt: dn(0), Credit: dn(0), Impaired: dn(0)}
	}
	return p
}

// pool opens a vault that may hold gold and lend.
func (w *dWorld) pool(id string, change ...func(*vaults.Terms)) {
	w.t.Helper()
	t := vaults.Terms{Denom: Denom, Holdings: []vaults.HoldingTerms{{Denom: dGold, MaxWeightBps: 9_000, MaxPriceAgeSeconds: 60}}, ExitDelaySeconds: 10, MaxAssets: dn(1_000_000_000_000),
		MinDeposit: dn(1), MaxUtilizationBps: 9_000, RateBps: 1_000, GraceSeconds: 100, SubsidyBps: 0, RecoverySeconds: 100, MaxSlippageBps: 100, MaxDailyTrade: dn(1_000_000_000_000)}
	for _, f := range change {
		f(&t)
	}
	w.do(&vaults.MsgCreatePool{Manager: w.who("owner"), Id: id, Terms: t}, nil)
}

func (w *dWorld) invest(name, id string, amount int64) vaults.MsgDepositResponse {
	w.t.Helper()
	var res vaults.MsgDepositResponse
	w.do(&vaults.MsgDeposit{Owner: w.who(name), OperationId: w.op(), Pool: id, Amount: dusd(amount), MinShares: sdkmath.OneInt()}, &res)
	return res
}

func (w *dWorld) shares(name, id string) sdkmath.Int {
	s, err := w.App.Keepers.VaultsKeeper.Shares.Get(w.Ctx, collections.Join(id, w.who(name)))
	if err != nil {
		return dn(0)
	}
	return s.Amount
}

func (w *dWorld) fundState(id string) vaults.Pool {
	w.t.Helper()
	p, err := w.App.Keepers.VaultsKeeper.Pools.Get(w.Ctx, id)
	require.NoError(w.t, err)
	return p
}

// guarded opens a two-asset pool of gold and dollars at the price of now.
func (w *dWorld) guarded(id string, curve poolguard.Curve, gold int64) {
	w.t.Helper()
	w.do(&poolguard.MsgCreatePool{Owner: w.who("owner"), GuardAuthority: w.who("riskauth"), Id: id, Denoms: []string{dGold, Denom}, NoticeBlocks: 5, Curve: curve, Bounds: poolguard.Bounds{
		MinReserves: []sdkmath.Int{dn(1_000), dn(1_000)}, MaxOutflowBps: 1_000, MaxPriceMoveBps: 1_000, MaxDivergenceBps: 1_000, MaxPriceAgeSeconds: 600}}, nil)
	v := risk.ScopeVersion{
		Actions: []risk.Action{markettest.Permit(poolguard.ActionAdd, dNormal), markettest.Permit(poolguard.ActionExit, dExitOnly), markettest.Permit(poolguard.ActionClaimFees, dExitOnly),
			markettest.Permit(risk.ActionReceive, dHalted), markettest.Permit(risk.ActionRecord, dHalted)},
		Budgets: []risk.Budget{markettest.Rolling("gold_out", dGold, dRich, 20), markettest.Rolling("usd_out", Denom, dRich, 20)},
	}
	for _, a := range []string{poolguard.ActionSwap, poolguard.ActionAddOneSided, poolguard.ActionExitOneSided} {
		v.Actions = append(v.Actions, markettest.Permit(a, dNormal, "gold_out", "usd_out"))
	}
	w.scope(w.who("owner"), risk.TypePool, id, poolguard.ModuleName, v)
	w.do(&poolguard.MsgAddLiquidity{Owner: w.who("owner"), OperationId: w.op(), Pool: id, GuardVersion: 1, MaxAmounts: []sdkmath.Int{dn(gold), dn(gold * w.price[dGold] / 1_000)}, MinShares: dn(1)}, nil)
}

// trader gives an account a vault for spot orders.
func (w *dWorld) trader(name string) {
	w.t.Helper()
	w.do(&policy.MsgCreateNamespace{Owner: w.who(name), Name: name}, nil)
	w.do(&collateral.MsgCreateVault{Owner: w.who(name), Id: name + "/vault", Handlers: []string{expected.HandlerOrder}, Denoms: []string{dGold, Denom}, Backend: collateral.Backend_BACKEND_ESCROW}, nil)
	for _, d := range []string{dGold, Denom} {
		w.do(&collateral.MsgDeposit{Depositor: w.who(name), OperationId: w.op(), Vault: name + "/vault", Amount: sdk.NewInt64Coin(d, dRich/10)}, nil)
	}
}

// orderIntent reserves an order's funds, unless the change names a
// reservation, and signs it.
func (w *dWorld) orderIntent(name, kind, id string, side spot.Side, lots, price uint64, deadline int64, change ...func(*spot.OrderPayload)) *intents.MsgSubmitIntent {
	w.t.Helper()
	m, err := w.App.Keepers.MarketExecutionKeeper.Markets.Get(w.Ctx, id)
	require.NoError(w.t, err)
	revision, bps, err := w.App.Keepers.FeesKeeper.TradeFees().TradeFee(w.Ctx, id)
	require.NoError(w.t, err)
	p := spot.OrderPayload{Market: id, Side: side, Lots: lots, Price: price, Beneficiary: w.who(name), Vault: name + "/vault", Fee: spot.FeeTerms{Revision: revision, Bps: bps}}
	for _, f := range change {
		f(&p)
	}
	most, err := p.MaxDebit(m)
	require.NoError(w.t, err)
	if p.Reservation == "" {
		p.Reservation = w.reserve(name, most)
	}
	payload, err := p.Marshal()
	require.NoError(w.t, err)
	return w.sign(name, kind, most.Denom, most.Amount, payload, deadline)
}

func (w *dWorld) reserve(name string, amount sdk.Coin) string {
	w.t.Helper()
	id := name + "/" + w.op()
	w.do(&collateral.MsgReserve{Signer: w.who(name), Id: id, Vault: name + "/vault", Amount: amount, Beneficiary: spot.ClearingAddress().String(),
		Purpose: "order", Handler: expected.HandlerOrder, Expires: pledgeway.Deadline{Height: 1_000_000}, AllowPartial: true}, nil)
	return id
}

// spotOrder puts an order in a book.
func (w *dWorld) spotOrder(name, id string, side spot.Side, lots, price uint64, change ...func(*spot.OrderPayload)) (string, error) {
	w.t.Helper()
	var res intents.MsgSubmitIntentResponse
	err := w.send(w.orderIntent(name, "acme/spot-order", id, side, lots, price, 900_000, change...), &res)
	return res.IntentId, err
}

func (w *dWorld) settleSpot(id string) (spot.MsgSettleBatchResponse, error) {
	w.t.Helper()
	m, err := w.App.Keepers.MarketExecutionKeeper.Markets.Get(w.Ctx, id)
	require.NoError(w.t, err)
	var res spot.MsgSettleBatchResponse
	return res, w.send(&spot.MsgSettleBatch{Executor: w.who("keeper"), Market: id, Number: m.LastBatch + 1}, &res)
}

// sound asks every module whether its records agree with its custody.
func (w *dWorld) sound() {
	w.t.Helper()
	k := w.App.Keepers
	require.NoError(w.t, k.PerpetualsKeeper.CheckInvariant(w.Ctx), "perpetuals")
	require.NoError(w.t, k.MarketRiskKeeper.CheckInvariant(w.Ctx), "marketrisk")
	require.NoError(w.t, k.LiquidationQueueKeeper.CheckInvariant(w.Ctx), "liquidationqueue")
	require.NoError(w.t, k.PoolGuardKeeper.CheckInvariant(w.Ctx), "poolguard")
	for name, check := range map[string]func(sdk.Context) (string, bool){"marketexecution": k.MarketExecutionKeeper.Invariant, "vaults": k.VaultsKeeper.Invariant, "alliancelp": k.AllianceLPKeeper.Invariant, "incentives": k.IncentivesKeeper.Invariant} {
		msg, broken := check(w.Ctx)
		require.False(w.t, broken, "%s: %s", name, msg)
	}
}

// reborn exports the chain at the end of a block and starts it again. The old
// and the new chain then make the same next block, and must agree on every
// module and every balance.
func (w *dWorld) reborn() {
	w.t.Helper()
	old := w.Chain
	_, err := old.App.EndBlocker(old.Ctx)
	require.NoError(w.t, err)
	next := old.On(w.t)
	next.importInto(old.Export())
	old.setCtx(old.Ctx.WithBlockHeight(next.Height()).WithBlockTime(next.Ctx.BlockTime()))
	_, err = old.App.BeginBlocker(old.Ctx)
	require.NoError(w.t, err)
	_, err = old.App.EndBlocker(old.Ctx)
	require.NoError(w.t, err)
	// What is due in a perpetual market waits a block longer after a start,
	// unless someone uses the market. The result has to be the same.
	closing := false
	var settled [2][]string
	for i, c := range []*Chain{old, next} {
		w.Chain = c
		k := c.App.Keepers.PerpetualsKeeper
		markets, err := market.Values(c.Ctx, k.Markets)
		require.NoError(w.t, err)
		for _, m := range markets {
			_ = w.send(&perps.MsgAccrueFunding{Signer: w.who("keeper"), Market: m.Id}, nil)
			now, err := k.Markets.Get(c.Ctx, m.Id)
			require.NoError(w.t, err)
			closing = closing || m.Lifecycle == perps.Lifecycle_LIFECYCLE_FINALIZING || now.Lifecycle == perps.Lifecycle_LIFECYCLE_FINALIZING
		}
		later, _ := c.Ctx.CacheContext()
		for range 5 {
			later = later.WithBlockHeight(later.BlockHeight() + 1).WithBlockTime(later.BlockTime().Add(time.Second))
			require.NoError(w.t, k.BeginBlocker(later))
		}
		markets, err = market.Values(later, k.Markets)
		require.NoError(w.t, err)
		for _, m := range markets {
			settled[i] = append(settled[i], fmt.Sprintf("%s %s %s of claims, %s in the pool", m.Id, m.Lifecycle, m.SettledClaims, m.SettledPool))
		}
	}
	require.Equal(w.t, settled[0], settled[1])
	before, after := old.Export(), next.Export()
	for _, m := range dStates {
		require.NotEmpty(w.t, before[m], m)
		if string(before[m]) != string(after[m]) && !(m == "perpetuals" && closing) {
			require.JSONEq(w.t, string(before[m]), string(after[m]), "%s changed across export and import", m)
		}
	}
	for _, d := range []string{dGold, dSilver} {
		w.quote(d, w.price[d])
	}
	w.sound()
}
