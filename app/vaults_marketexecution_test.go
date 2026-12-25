package app_test

import (
	"encoding/json"
	"testing"

	"cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	minttypes "github.com/cosmos/cosmos-sdk/x/mint/types"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	fees "github.com/terra-money/core/v2/x/fees/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	trading "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policy "github.com/terra-money/core/v2/x/policy/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
	vaults "github.com/terra-money/core/v2/x/vaults/types"
)

const testLuna = "utestluna"

func (d *desk) holds(a sdk.AccAddress, denom string) int64 {
	return d.Keepers.BankKeeper.GetBalance(d.ctx(), a, denom).Amount.Int64()
}

// startAgain is the chain that starts from an export of this one. After one
// more block on both, they agree.
func (d *desk) startAgain() *desk {
	d.t.Helper()
	d.next()
	exported, err := d.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(d.t, err)
	next := &desk{TerraApp: openDeskApp(d.t, d.chainID), t: d.t, chainID: d.chainID, now: d.now, keys: d.keys}
	_, err = next.InitChain(&abci.RequestInitChain{ChainId: d.chainID, Time: d.now, InitialHeight: exported.Height,
		ConsensusParams: &exported.ConsensusParams, AppStateBytes: exported.AppState})
	require.NoError(d.t, err)
	next.block(exported.Height)
	d.next()
	exported, err = d.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(d.t, err)
	again, err := next.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(d.t, err)
	var before, after map[string]json.RawMessage
	require.NoError(d.t, json.Unmarshal(exported.AppState, &before))
	require.NoError(d.t, json.Unmarshal(again.AppState, &after))
	for _, module := range []string{vaults.ModuleName, trading.ModuleName, collateral.ModuleName, intents.ModuleName, fees.ModuleName, policy.ModuleName} {
		require.NotEmpty(d.t, before[module])
		require.JSONEq(d.t, string(before[module]), string(after[module]), module)
	}
	return next
}

// Deposits, a gift, a queued exit across a restart and an issuer, with the
// real bank and escrow.
func TestVaultsOnTheApp(t *testing.T) {
	d := newDesk(t, deskChain)
	module := d.Keepers.AccountKeeper.GetModuleAccount(d.ctx(), vaults.ModuleName)
	require.ElementsMatch(t, []string{authtypes.Minter, authtypes.Burner}, module.GetPermissions())
	require.True(t, d.Keepers.BankKeeper.BlockedAddr(module.GetAddress()))
	require.False(t, d.Keepers.BankKeeper.BlockedAddr(vaults.CustodyAddress()), "x/collateral pays withdrawals to it")
	funder, supplier := d.address("funder"), d.address("supplier")
	require.Error(t, d.try(&policy.MsgCreateNamespace{Owner: funder, Name: vaults.Namespace}, nil))
	d.do(&policy.MsgCreateNamespace{Owner: funder, Name: "desk"}, nil)
	d.do(&vaults.MsgCreatePool{Manager: funder, Id: "desk/fund", Terms: vaults.Terms{
		Denom: dollar, MaxAssets: math.NewInt(1_000_000), MinDeposit: math.OneInt(), MaxDailyTrade: math.ZeroInt(), ExitDelaySeconds: 3,
	}}, nil)
	var a, b vaults.MsgDepositResponse
	d.do(&vaults.MsgDeposit{Owner: funder, OperationId: "in", Pool: "desk/fund", Amount: sdk.NewInt64Coin(dollar, 500), MinShares: math.OneInt()}, &a)
	d.do(&banktypes.MsgSend{FromAddress: d.address("relay"), ToAddress: vaults.CustodyAddress().String(), Amount: sdk.NewCoins(sdk.NewInt64Coin(dollar, 400))}, nil)
	d.do(&vaults.MsgDeposit{Owner: supplier, OperationId: "in", Pool: "desk/fund", Amount: sdk.NewInt64Coin(dollar, 500), MinShares: math.OneInt()}, &b)
	require.Equal(t, a.Shares, b.Shares, "a gift changes no price")
	d.do(&vaults.MsgRedeem{Owner: supplier, OperationId: "out", Pool: "desk/fund", Shares: b.Shares, MinAmount: math.NewInt(499)}, nil)
	require.EqualValues(t, 500, d.balance("supplier"))
	d = d.startAgain()
	for range 5 {
		d.next()
	}
	require.InDelta(t, 1_000, d.balance("supplier"), 1)
	require.LessOrEqual(t, d.balance("supplier"), int64(1_000))

	d.do(&vaults.MsgCreateIssuer{Owner: funder, Id: "desk/credit", Ceiling: math.NewInt(100)}, nil)
	d.do(&vaults.MsgSetMinter{Owner: funder, Issuer: "desk/credit", Minter: supplier, Ceiling: math.NewInt(60)}, nil)
	mint := &vaults.MsgMint{Minter: supplier, OperationId: "m1", Issuer: "desk/credit", Amount: math.NewInt(60)}
	d.do(mint, nil)
	d.do(mint, nil)
	require.Error(t, d.try(&vaults.MsgMint{Minter: supplier, OperationId: "m2", Issuer: "desk/credit", Amount: math.OneInt()}, nil))
	issuer, err := d.Keepers.VaultsKeeper.Issuers.Get(d.ctx(), "desk/credit")
	require.NoError(t, err)
	require.EqualValues(t, 60, d.Keepers.BankKeeper.GetSupply(d.ctx(), issuer.Denom).Amount.Int64())
	d.do(&vaults.MsgBurn{Minter: supplier, OperationId: "b1", Issuer: "desk/credit", Amount: math.NewInt(20)}, nil)
	require.EqualValues(t, 40, d.Keepers.BankKeeper.GetSupply(d.ctx(), issuer.Denom).Amount.Int64())
	d.startAgain()
}

func (d *desk) placeOrder(name string, side trading.Side, lots, price uint64) string {
	d.t.Helper()
	market, err := d.Keepers.MarketExecutionKeeper.Markets.Get(d.ctx(), "desk/spot")
	require.NoError(d.t, err)
	revision, bps, err := d.Keepers.FeesKeeper.TradeFees().TradeFee(d.ctx(), "desk/spot")
	require.NoError(d.t, err)
	p := trading.OrderPayload{Market: "desk/spot", Side: side, Lots: lots, Price: price, Beneficiary: d.address(name),
		Vault: name + "/vault", Reservation: name + "/order", Fee: trading.FeeTerms{Revision: revision, Bps: bps}}
	most, err := p.MaxDebit(market)
	require.NoError(d.t, err)
	d.do(&collateral.MsgReserve{Signer: d.address(name), Id: p.Reservation, Vault: p.Vault, Amount: most, Beneficiary: trading.ClearingAddress().String(),
		Purpose: "order", Handler: expected.HandlerOrder, Expires: pledgeway.Deadline{Height: 1_000}, AllowPartial: true}, nil)
	payload, err := p.Marshal()
	require.NoError(d.t, err)
	doc := intents.IntentDoc{ChainId: d.chainID, Type: "desk/order", TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte("OrderPayload")), Principal: d.address(name),
		Nonce: "1", Deadline: pledgeway.Deadline{Height: 500}, Denom: most.Denom, Quantity: most.Amount, Payload: payload}
	body, err := pledgeway.SigningBytes(pledgeway.IntentDomain, &doc)
	require.NoError(d.t, err)
	signature, err := d.keys[name].Sign(body)
	require.NoError(d.t, err)
	var submitted intents.MsgSubmitIntentResponse
	d.do(&intents.MsgSubmitIntent{Submitter: d.address("relay"), Doc: doc, PublicKey: d.keys[name].PubKey().Bytes(), Signature: signature}, &submitted)
	return submitted.IntentId
}

// Two signed orders settle from a queued command, and the fees reach the
// community pool of x/distribution.
func TestMarketExecutionOnTheApp(t *testing.T) {
	d := newDesk(t, deskChain)
	clearing := trading.ClearingAddress()
	require.False(t, d.Keepers.BankKeeper.BlockedAddr(clearing))
	luna := sdk.NewCoins(sdk.NewInt64Coin(testLuna, 1_000))
	require.NoError(t, d.Keepers.BankKeeper.MintCoins(d.ctx(), minttypes.ModuleName, luna))
	require.NoError(t, d.Keepers.BankKeeper.SendCoinsFromModuleToAccount(d.ctx(), minttypes.ModuleName, d.addr("supplier"), luna))

	params, err := d.Keepers.FeesKeeper.Params.Get(d.ctx())
	require.NoError(t, err)
	params.NoticeBlocks = 1
	require.NoError(t, d.Keepers.FeesKeeper.Params.Set(d.ctx(), params))
	d.do(&fees.MsgSetSchedule{Authority: authtypes.NewModuleAddress(govtypes.ModuleName).String(), Schedule: fees.Schedule{
		EffectiveHeight: d.LastBlockHeight() + 3, Reference: "proposal/1",
		Rules: []fees.Rule{{Module: trading.ModuleName, Action: "trade", Formula: fees.Formula_FORMULA_SHARE, RateBps: 100, Denoms: []string{testLuna, dollar}}},
	}}, nil)
	d.next()
	d.next()

	funder := d.address("funder")
	d.do(&policy.MsgCreateNamespace{Owner: funder, Name: "desk"}, nil)
	d.do(&trading.MsgCreateMarket{Owner: funder, Id: "desk/spot", BaseDenom: testLuna, QuoteDenom: dollar, Lot: math.NewInt(10), Tick: math.OneInt(), MinLots: 1, BatchBlocks: 1}, nil)
	d.do(&intents.MsgRegisterType{Publisher: funder, Name: "desk/order", Version: 1, Schema: "OrderPayload", Handler: expected.HandlerOrder, FillRule: intents.FillRule_FILL_RULE_PARTIAL}, nil)
	d.do(&topics.MsgCreateTopic{Owner: funder, Topic: topics.Topic{Id: "desk/batches", Visibility: topics.Visibility_VISIBILITY_PUBLIC,
		Publishers: []string{d.address("relay")}, Executors: []string{d.address("relay")}, Handlers: []string{expected.HandlerSettleBatch}}}, nil)
	for name, coin := range map[string]sdk.Coin{"buyer": sdk.NewInt64Coin(dollar, 500), "supplier": sdk.NewInt64Coin(testLuna, 500)} {
		d.do(&policy.MsgCreateNamespace{Owner: d.address(name), Name: name}, nil)
		d.do(&collateral.MsgCreateVault{Owner: d.address(name), Id: name + "/vault", Handlers: []string{expected.HandlerOrder}, Denoms: []string{testLuna, dollar}, Backend: collateral.Backend_BACKEND_ESCROW}, nil)
		d.do(&collateral.MsgDeposit{Depositor: d.address(name), OperationId: "in", Vault: name + "/vault", Amount: coin}, nil)
	}
	pool := func(denom string) int64 {
		p, err := d.Keepers.DistrKeeper.FeePool.Get(d.ctx())
		require.NoError(t, err)
		return p.CommunityPool.AmountOf(denom).TruncateInt64()
	}
	paid := pool(dollar)
	buy := d.placeOrder("buyer", trading.Side_SIDE_BUY, 20, 5)
	sell := d.placeOrder("supplier", trading.Side_SIDE_SELL, 30, 5)
	body, err := (&trading.SettleCommand{Market: "desk/spot", Number: 1}).Marshal()
	require.NoError(t, err)
	d.do(&topics.MsgEnqueue{Publisher: d.address("relay"), Topic: "desk/batches", CommandId: "1", Handler: expected.HandlerSettleBatch, HandlerVersion: 1, Body: body}, nil)
	d.next()
	d.do(&topics.MsgExecute{Executor: d.address("relay"), Topic: "desk/batches", CommandId: "1"}, nil)

	require.EqualValues(t, 200, d.holds(d.addr("buyer"), testLuna))
	require.EqualValues(t, 1_100, d.holds(d.addr("supplier"), dollar))
	require.EqualValues(t, 1, pool(dollar)-paid)
	require.EqualValues(t, 2, pool(testLuna))
	require.Zero(t, d.holds(clearing, dollar)+d.holds(clearing, testLuna))
	d = d.startAgain()
	for id, want := range map[string]trading.OrderState{buy: trading.OrderState_ORDER_STATE_FILLED, sell: trading.OrderState_ORDER_STATE_OPEN} {
		o, err := d.Keepers.MarketExecutionKeeper.Orders.Get(d.ctx(), id)
		require.NoError(t, err)
		require.Equal(t, want, o.State)
		require.EqualValues(t, 20, o.Filled)
	}
	var again trading.MsgSettleBatchResponse
	d.do(&trading.MsgSettleBatch{Executor: funder, Market: "desk/spot", Number: 1}, &again)
	require.True(t, again.Existing)
	d.do(&trading.MsgCancelOrder{Principal: d.address("supplier"), OrderId: sell}, nil)
	r, err := d.Keepers.CollateralKeeper.GetReservation(d.ctx(), "supplier/order")
	require.NoError(t, err)
	require.Equal(t, collateral.ReservationState_RESERVATION_STATE_RELEASED, r.State)
}
