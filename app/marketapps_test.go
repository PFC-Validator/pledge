package app_test

import (
	"os"
	"testing"

	"cosmossdk.io/math"
	wasmkeeper "github.com/CosmWasm/wasmd/x/wasm/keeper"
	"github.com/stretchr/testify/require"

	intents "github.com/terra-money/core/v2/x/intents/types"
	appskeeper "github.com/terra-money/core/v2/x/marketapps/keeper"
	apps "github.com/terra-money/core/v2/x/marketapps/types"
	execution "github.com/terra-money/core/v2/x/marketexecution/types"
	riskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	risk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// An app with a deployed contract trades within its window, and stops when
// its contract runs other code than the version names.
func TestMarketAppOnTheApp(t *testing.T) {
	const market, orderType, app = "desk/spot", "desk/app-order", "desk/terminal"
	d := newDesk(t, deskChain)
	d.openMarkets(market, orderType)
	funder := d.address("funder")
	code, err := os.ReadFile("../integration-tests/src/contracts/cw20_base.wasm")
	require.NoError(t, err)
	wasm := wasmkeeper.NewDefaultPermissionKeeper(d.Keepers.WasmKeeper)
	first, checksum, err := wasm.Create(d.ctx(), d.addr("funder"), code, nil)
	require.NoError(t, err)
	second, _, err := wasm.Create(d.ctx(), d.addr("funder"), code, nil)
	require.NoError(t, err)
	contract, _, err := wasm.Instantiate(d.ctx(), first, d.addr("funder"), d.addr("funder"), []byte(`{"name":"Desk","symbol":"DESK","decimals":6,"initial_balances":[]}`), "desk", nil)
	require.NoError(t, err)

	publish := &apps.MsgPublishVersion{Owner: funder, App: app, Number: 1, Release: apps.Release{
		Template: "trading-terminal", TemplateVersion: "1.0.0",
		Contracts: []apps.Contract{{Address: contract.String(), CodeId: first, Checksum: checksum}},
		Intents:   []apps.IntentRef{{Type: orderType, Version: 1}},
		Markets:   []string{market},
		Limits:    []apps.Limit{{Denom: dollar, MaxAmount: math.NewInt(200_200)}, {Denom: testLuna, MaxAmount: math.NewInt(200_200)}},
	}}
	stranger := *publish
	stranger.Owner = d.address("buyer")
	require.NotZero(t, d.send("buyer", &stranger).Code)
	d.ok("funder", publish)

	submit := func(name string, side execution.Side, lots uint64) (string, error) {
		var res intents.MsgSubmitIntentResponse
		msg := d.signOrder(name, market, orderType, side, lots, 1, 900)
		err := d.try(msg, &res)
		d.next()
		return res.IntentId, err
	}
	_, err = submit("buyer", execution.Side_SIDE_BUY, 10)
	require.ErrorIs(t, err, pledgeway.ErrState, "governance has not listed it")
	require.NotZero(t, d.send("funder", &apps.MsgSetListing{Authority: funder, App: app, Number: 1, Listed: true, Reference: "me"}).Code)
	d.do(&apps.MsgSetListing{Authority: d.governance(), App: app, Number: 1, Listed: true, Reference: "proposal/2"}, nil)
	_, err = submit("buyer", execution.Side_SIDE_BUY, 10)
	require.ErrorIs(t, err, pledgeway.ErrHeld, "it has no limits over time")

	scope := deskScopeVersion(d)
	all := scope.Actions[2].Permitted
	scope.Scope, scope.Handler = appskeeper.Scope(app), riskkeeper.NativeHandler(apps.ModuleName, 1)
	scope.Actions = []risk.Action{{Name: apps.ActionTrade, Permitted: all[:1], Budgets: []string{"outflow", "base"}},
		{Name: risk.ActionReceive, Permitted: all}, {Name: risk.ActionRecord, Permitted: all}}
	scope.Budgets[0].Capacity, scope.Budgets[0].MaxBoundaryBurst = math.NewInt(50_100), math.NewInt(50_100)
	base := scope.Budgets[0]
	base.Id, base.Measure = "base", testLuna
	scope.Budgets = append(scope.Budgets, base)
	d.do(&risk.MsgRegisterScope{Owner: funder, NamespaceOwner: funder, Appointment: risk.Appointment_APPOINTMENT_GOVERNANCE, Version: scope}, nil)

	buy, err := submit("buyer", execution.Side_SIDE_BUY, 50)
	require.NoError(t, err)
	_, err = submit("supplier", execution.Side_SIDE_SELL, 50)
	require.NoError(t, err)
	d.do(&execution.MsgSettleBatch{Executor: d.address("relay"), Market: market, Number: 1}, nil)
	o, err := d.Keepers.MarketExecutionKeeper.Orders.Get(d.ctx(), buy)
	require.NoError(t, err)
	require.EqualValues(t, 50, o.Filled)
	d.next()

	// The window is used up, so the same trade again waits for it.
	again, err := submit("buyer", execution.Side_SIDE_BUY, 50)
	if err == nil {
		_, err = submit("supplier", execution.Side_SIDE_SELL, 50)
		require.NoError(t, err)
		_ = d.try(&execution.MsgSettleBatch{Executor: d.address("relay"), Market: market, Number: 2}, nil)
		o, err = d.Keepers.MarketExecutionKeeper.Orders.Get(d.ctx(), again)
		require.NoError(t, err)
		require.Zero(t, o.Filled)
		d.do(&execution.MsgCancelOrder{Principal: d.address("buyer"), OrderId: again}, nil)
	}

	d = d.restartMarkets()
	_, err = wasmkeeper.NewDefaultPermissionKeeper(d.Keepers.WasmKeeper).Migrate(d.ctx(), contract, d.addr("funder"), second, []byte(`{}`))
	require.NoError(t, err)
	res, err := appskeeper.NewQueryServerImpl(d.Keepers.MarketAppsKeeper).Version(d.ctx(), &apps.QueryVersionRequest{App: app, Number: 1})
	require.NoError(t, err)
	require.NotEmpty(t, res.StoppedBy)
	_, err = submit("buyer", execution.Side_SIDE_BUY, 1)
	require.ErrorIs(t, err, pledgeway.ErrState)
}
