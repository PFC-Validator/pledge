package app_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	minttypes "github.com/cosmos/cosmos-sdk/x/mint/types"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	fees "github.com/terra-money/core/v2/x/fees/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	apps "github.com/terra-money/core/v2/x/marketapps/types"
	execution "github.com/terra-money/core/v2/x/marketexecution/types"
	privacykeeper "github.com/terra-money/core/v2/x/marketprivacy/keeper"
	privacy "github.com/terra-money/core/v2/x/marketprivacy/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

const sealedMarket = "desk/sealed"

func (d *desk) governance() string { return authtypes.NewModuleAddress(govtypes.ModuleName).String() }

func (d *desk) mint(name string, amount sdk.Coin) {
	d.t.Helper()
	require.NoError(d.t, d.Keepers.BankKeeper.MintCoins(d.ctx(), minttypes.ModuleName, sdk.NewCoins(amount)))
	require.NoError(d.t, d.Keepers.BankKeeper.SendCoinsFromModuleToAccount(d.ctx(), minttypes.ModuleName, d.addr(name), sdk.NewCoins(amount)))
}

// openMarkets makes a market, an order type, a fee of 10 basis points and a
// vault for the buyer and the supplier.
func (d *desk) openMarkets(market, orderType string) {
	d.t.Helper()
	params, err := d.Keepers.FeesKeeper.Params.Get(d.ctx())
	require.NoError(d.t, err)
	params.NoticeBlocks = 1
	require.NoError(d.t, d.Keepers.FeesKeeper.Params.Set(d.ctx(), params))
	d.do(&fees.MsgSetSchedule{Authority: d.governance(), Schedule: fees.Schedule{EffectiveHeight: d.LastBlockHeight() + 3, Reference: "proposal/1",
		Rules: []fees.Rule{{Module: execution.ModuleName, Action: "trade", Formula: fees.Formula_FORMULA_SHARE, RateBps: 10, Denoms: []string{testLuna, dollar}}},
	}}, nil)
	d.next()
	d.next()
	funder := d.address("funder")
	d.do(&policy.MsgCreateNamespace{Owner: funder, Name: "desk"}, nil)
	d.do(&execution.MsgCreateMarket{Owner: funder, Id: market, BaseDenom: testLuna, QuoteDenom: dollar, Lot: math.NewInt(1_000), Tick: math.NewInt(1_000), MinLots: 1, BatchBlocks: 1}, nil)
	d.do(&intents.MsgRegisterType{Publisher: funder, Name: orderType, Version: 1, Schema: orderType, Handler: expected.HandlerOrder, FillRule: intents.FillRule_FILL_RULE_PARTIAL}, nil)
	for name, denom := range map[string]string{"buyer": dollar, "supplier": testLuna} {
		coin := sdk.NewInt64Coin(denom, 1_000_000)
		d.mint(name, coin)
		d.do(&policy.MsgCreateNamespace{Owner: d.address(name), Name: name}, nil)
		d.do(&collateral.MsgCreateVault{Owner: d.address(name), Id: name + "/vault", Handlers: []string{expected.HandlerOrder}, Denoms: []string{testLuna, dollar}, Backend: collateral.Backend_BACKEND_ESCROW}, nil)
		d.do(&collateral.MsgDeposit{Depositor: d.address(name), OperationId: "in", Vault: name + "/vault", Amount: coin}, nil)
	}
}

// signOrder reserves the funds of an order and signs it.
func (d *desk) signOrder(name, market, orderType string, side execution.Side, lots, price uint64, deadline int64) *intents.MsgSubmitIntent {
	d.t.Helper()
	m, err := d.Keepers.MarketExecutionKeeper.Markets.Get(d.ctx(), market)
	require.NoError(d.t, err)
	revision, bps, err := d.Keepers.FeesKeeper.TradeFees().TradeFee(d.ctx(), market)
	require.NoError(d.t, err)
	p := execution.OrderPayload{Market: market, Side: side, Lots: lots, Price: price, Beneficiary: d.address(name),
		Vault: name + "/vault", Reservation: name + "/" + d.now.Format("150405"), Fee: execution.FeeTerms{Revision: revision, Bps: bps}}
	most, err := p.MaxDebit(m)
	require.NoError(d.t, err)
	d.do(&collateral.MsgReserve{Signer: d.address(name), Id: p.Reservation, Vault: p.Vault, Amount: most, Beneficiary: execution.ClearingAddress().String(),
		Purpose: "order", Handler: expected.HandlerOrder, Expires: pledgeway.Deadline{Height: 1_000}, AllowPartial: true}, nil)
	payload, err := p.Marshal()
	require.NoError(d.t, err)
	doc := intents.IntentDoc{ChainId: d.chainID, Type: orderType, TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte(orderType)), Principal: d.address(name),
		Nonce: d.now.Format("150405"), Deadline: pledgeway.Deadline{Height: deadline}, Denom: most.Denom, Quantity: most.Amount, Payload: payload}
	body, err := pledgeway.SigningBytes(pledgeway.IntentDomain, &doc)
	require.NoError(d.t, err)
	signature, err := d.keys[name].Sign(body)
	require.NoError(d.t, err)
	return &intents.MsgSubmitIntent{Submitter: d.address("relay"), Doc: doc, PublicKey: d.keys[name].PubKey().Bytes(), Signature: signature}
}

func (d *desk) ok(signer string, msg sdk.Msg) {
	d.t.Helper()
	res := d.send(signer, msg)
	require.Zero(d.t, res.Code, res.Log)
}

// restartMarkets starts a chain from an export and compares the two modules.
func (d *desk) restartMarkets() *desk {
	d.t.Helper()
	d.next()
	exported, err := d.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(d.t, err)
	next := &desk{TerraApp: openDeskApp(d.t, d.chainID), t: d.t, chainID: d.chainID, now: d.now, keys: d.keys}
	_, err = next.InitChain(&abci.RequestInitChain{ChainId: d.chainID, Time: d.now, InitialHeight: exported.Height,
		ConsensusParams: &exported.ConsensusParams, AppStateBytes: exported.AppState})
	require.NoError(d.t, err)
	next.block(exported.Height)
	again, err := next.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(d.t, err)
	var before, after map[string]json.RawMessage
	require.NoError(d.t, json.Unmarshal(exported.AppState, &before))
	require.NoError(d.t, json.Unmarshal(again.AppState, &after))
	for _, module := range []string{privacy.ModuleName, apps.ModuleName, execution.ModuleName} {
		require.JSONEq(d.t, string(before[module]), string(after[module]), module)
	}
	return next
}

// Three orders are sealed in signed transactions and one of them is never
// revealed. The other two trade, across a restart, and pay the ordinary fee.
func TestSealedMarketOnTheApp(t *testing.T) {
	d := newDesk(t, deskChain)
	d.openMarkets(sealedMarket, "desk/sealed-order")
	d.do(&privacy.MsgRegisterVenue{Owner: d.address("funder"), Market: sealedMarket, Terms: privacy.VenueTerms{
		CommitBlocks: 8, RevealBlocks: 8, SettleBlocks: 39, IntentType: "desk/sealed-order", IntentVersion: 1}}, nil)
	require.Error(t, d.try(&privacy.MsgSetVenueActive{Authority: d.address("funder"), Market: sealedMarket, Active: true}, nil))
	d.do(&privacy.MsgSetVenueActive{Authority: d.governance(), Market: sealedMarket, Active: true}, nil)
	d.next()
	now := func() privacy.Schedule {
		res, err := privacykeeper.NewQueryServerImpl(d.Keepers.MarketPrivacyKeeper).Venue(d.ctx(), &privacy.QueryVenueRequest{Market: sealedMarket})
		require.NoError(t, err)
		return res.Schedule
	}
	require.Equal(t, privacy.Phase_PHASE_COMMIT, now().Phase)
	round, end := now().Round, now().EndHeight

	orders := map[string]*intents.MsgSubmitIntent{
		"buyer":    d.signOrder("buyer", sealedMarket, "desk/sealed-order", execution.Side_SIDE_BUY, 100, 2, end),
		"supplier": d.signOrder("supplier", sealedMarket, "desk/sealed-order", execution.Side_SIDE_SELL, 100, 1, end),
	}
	for i, name := range []string{"buyer", "supplier"} {
		salt := bytes.Repeat([]byte{byte(i + 1)}, privacy.SaltSize)
		msg, err := privacy.Seal(orders[name].Doc, d.address(name), sealedMarket, round, salt)
		require.NoError(t, err)
		d.ok(name, msg)
	}
	d.ok("servicer", &privacy.MsgCommit{Committer: d.address("servicer"), Market: sealedMarket, Round: round, Hash: bytes.Repeat([]byte{9}, 32)})
	require.Error(t, d.try(orders["buyer"], nil), "a sealed market takes no order that anyone could read")

	d = d.restartMarkets()
	for now().Phase == privacy.Phase_PHASE_COMMIT {
		d.next()
	}
	r, err := privacykeeper.NewQueryServerImpl(d.Keepers.MarketPrivacyKeeper).Round(d.ctx(), &privacy.QueryRoundRequest{Market: sealedMarket, Number: round})
	require.NoError(t, err)
	for i, name := range []string{"buyer", "supplier"} {
		o := orders[name]
		reveal := &privacy.MsgReveal{Sender: d.address("relay"), Market: sealedMarket, Round: round, Committer: d.address(name),
			Salt: bytes.Repeat([]byte{byte(i + 1)}, privacy.SaltSize), Doc: o.Doc, PublicKey: o.PublicKey, Signature: o.Signature, SetDigest: r.Round.SetDigest}
		changed := *reveal
		changed.Doc.Quantity = changed.Doc.Quantity.AddRaw(1)
		require.Error(t, d.try(&changed, nil))
		d.ok("relay", reveal)
	}
	require.Error(t, d.try(&execution.MsgSettleBatch{Executor: d.address("relay"), Market: sealedMarket, Number: 1}, nil), "the round is still open")
	for now().Phase == privacy.Phase_PHASE_REVEAL {
		d.next()
	}
	pool := func(denom string) int64 {
		p, err := d.Keepers.DistrKeeper.FeePool.Get(d.ctx())
		require.NoError(t, err)
		return p.CommunityPool.AmountOf(denom).TruncateInt64()
	}
	usdBefore, lunaBefore := pool(dollar), pool(testLuna)
	advance := &privacy.MsgAdvance{Executor: d.address("relay"), Market: sealedMarket, Round: round}
	d.ok("relay", advance)
	d.ok("relay", advance)
	require.EqualValues(t, 100_000, d.holds(d.addr("buyer"), testLuna), "all 100 lots traded without the third order")
	require.EqualValues(t, 100, pool(testLuna)-lunaBefore, "10 basis points of what the seller gives")
	require.Positive(t, pool(dollar)-usdBefore)
	require.Zero(t, d.holds(execution.ClearingAddress(), dollar)+d.holds(execution.ClearingAddress(), testLuna))

	// The rest of the round is removed, and the next one is open.
	for now().Round == round {
		d.next()
	}
	d.ok("relay", advance)
	has, err := d.Keepers.MarketPrivacyKeeper.Commitments.Has(d.ctx(), collections.Join(collections.Join(sealedMarket, round), uint64(1)))
	require.NoError(t, err)
	require.False(t, has)
	d.restartMarkets()
}
