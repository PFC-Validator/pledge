package pledgeway_test

import (
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	apps "github.com/terra-money/core/v2/x/marketapps/types"
	spot "github.com/terra-money/core/v2/x/marketexecution/types"
	risk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
)

const (
	dApp   = "acme/terminal"
	dOrder = "acme/app-order"
	dQuote = "acme/app-quote"
	dTake  = "acme/app-take"
)

// dStore is an app for one market and for quotes, with a fee of 20 basis
// points for its owner. In 5 blocks it may move so much of each denom.
type dStore struct{ *dWorld }

func newStore(t testing.TB, window int64) *dStore {
	w := &dStore{dNew(t)}
	for _, name := range []string{"alice", "bob"} {
		w.trader(name)
		w.do(&collateral.MsgCreateVault{Owner: w.who(name), Id: name + "/desk", Handlers: []string{expected.HandlerQuote, expected.HandlerAccept}, Denoms: []string{dGold, dSilver, Denom}, Backend: collateral.Backend_BACKEND_ESCROW}, nil)
		for _, d := range []string{dGold, dSilver, Denom} {
			w.do(&collateral.MsgDeposit{Depositor: w.who(name), OperationId: w.op(), Vault: name + "/desk", Amount: sdk.NewInt64Coin(d, dRich/10)}, nil)
		}
	}
	for _, id := range []string{"acme/spot", "acme/other"} {
		w.do(&spot.MsgCreateMarket{Owner: w.who("owner"), Id: id, BaseDenom: dGold, QuoteDenom: Denom, Lot: dn(1_000), Tick: dn(1_000), MinLots: 1, BatchBlocks: 1}, nil)
	}
	for name, handler := range map[string]string{dOrder: expected.HandlerOrder, dQuote: expected.HandlerQuote, dTake: expected.HandlerAccept} {
		w.register(name, 1, handler)
	}
	w.do(w.release(1, 20), nil)
	w.do(&apps.MsgSetListing{Authority: w.Gov(), App: dApp, Number: 1, Listed: true, Reference: "proposal/9"}, nil)
	w.scope(w.who("owner"), risk.TypeService, dApp, apps.ModuleName, risk.ScopeVersion{
		Actions: []risk.Action{markettest.Permit(apps.ActionTrade, dNormal, "dollars", "gold"), markettest.Permit(risk.ActionReceive, dHalted), markettest.Permit(risk.ActionRecord, dHalted)},
		Budgets: []risk.Budget{markettest.Rolling("dollars", Denom, window, 5), markettest.Rolling("gold", dGold, window, 5)},
	})
	w.next(1)
	return w
}

func (w *dStore) register(name string, version uint32, handler string) {
	w.t.Helper()
	rule := intents.FillRule_FILL_RULE_EXACT
	if handler == expected.HandlerOrder {
		rule = intents.FillRule_FILL_RULE_PARTIAL
	}
	w.do(&intents.MsgRegisterType{Publisher: w.who("owner"), Name: name, Version: version, Schema: name, Handler: handler, FillRule: rule}, nil)
}

func (w *dStore) release(number, bps uint32, types ...apps.IntentRef) *apps.MsgPublishVersion {
	if len(types) == 0 {
		types = []apps.IntentRef{{Type: dOrder, Version: 1}, {Type: dQuote, Version: 1}, {Type: dTake, Version: 1}}
	}
	return &apps.MsgPublishVersion{Owner: w.who("owner"), App: dApp, Number: number, Release: apps.Release{
		Template: "trading-terminal", TemplateVersion: "1.0.0", Intents: types, Markets: []string{"acme/spot", spot.QuoteMarket},
		Limits: []apps.Limit{{Denom: Denom, MaxAmount: dn(2_000_000)}, {Denom: dGold, MaxAmount: dn(2_000_000)}},
		Fees:   []apps.Fee{{Recipient: w.who("owner"), Bps: bps}},
	}}
}

func (w *dStore) submit(name, kind, market string, side spot.Side, lots, price uint64) (string, error) {
	w.t.Helper()
	var res intents.MsgSubmitIntentResponse
	err := w.send(w.orderIntent(name, kind, market, side, lots, price, 900_000), &res)
	return res.IntentId, err
}

func (w *dStore) set(name, handler string, amount sdk.Coin) string {
	w.t.Helper()
	id := name + "/" + w.op()
	w.do(&collateral.MsgReserve{Signer: w.who(name), Id: id, Vault: name + "/desk", Amount: amount, Beneficiary: spot.ClearingAddress().String(),
		Purpose: "quote", Handler: handler, Expires: pledgeway.Deadline{Height: 1_000_000}}, nil)
	return id
}

func (w *dStore) quoted(maker, kind string, input, output sdk.Coin) (string, error) {
	w.t.Helper()
	b, err := (&spot.QuotePayload{Input: input, Beneficiary: w.who(maker), Vault: maker + "/desk", Reservation: w.set(maker, expected.HandlerQuote, output)}).Marshal()
	require.NoError(w.t, err)
	var res intents.MsgSubmitIntentResponse
	err = w.send(w.sign(maker, kind, output.Denom, output.Amount, b, 900_000), &res)
	return res.IntentId, err
}

func (w *dStore) taken(taker, kind, quote string, input, least sdk.Coin, charges ...spot.OutputFee) (string, error) {
	w.t.Helper()
	revision, bps, err := w.App.Keepers.FeesKeeper.TradeFees().TradeFee(w.Ctx, spot.QuoteMarket)
	require.NoError(w.t, err)
	most := input.AddAmount(spot.Share(input.Amount, bps))
	b, err := (&spot.AcceptPayload{Quote: quote, Input: input, OutputDenom: least.Denom, MinOutput: least.Amount, Beneficiary: w.who(taker), OutputFees: charges,
		Fee: spot.FeeTerms{Revision: revision, Bps: bps}, Vault: taker + "/desk", Reservation: w.set(taker, expected.HandlerAccept, most)}).Marshal()
	require.NoError(w.t, err)
	var res intents.MsgSubmitIntentResponse
	err = w.send(w.sign(taker, kind, most.Denom, most.Amount, b, 900_000), &res)
	return res.IntentId, err
}

func (w *dStore) filled(id string) uint64 {
	w.t.Helper()
	o, err := w.App.Keepers.MarketExecutionKeeper.Orders.Get(w.Ctx, id)
	require.NoError(w.t, err)
	return o.Filled
}

// An app's orders stay in its markets, denoms and amounts, and all of them
// together within its window, in whatever parts they trade.
func TestDAnAppStaysWithinItsLimits(t *testing.T) {
	const window = 1_000_000
	w := newStore(t, window)
	for name, refused := range map[string]func() error{
		"another market": func() error { _, err := w.submit("alice", dOrder, "acme/other", dBuy, 1, 1); return err },
		"too much":       func() error { _, err := w.submit("alice", dOrder, "acme/spot", dBuy, 1_999, 1); return err },
		"another denom": func() error {
			_, err := w.quoted("bob", dQuote, dusd(1_000), sdk.NewInt64Coin(dSilver, 10))
			return err
		},
		"for another denom": func() error {
			_, err := w.quoted("bob", dQuote, sdk.NewInt64Coin(dSilver, 10), dusd(1_000))
			return err
		},
		"a type of a version that does not exist": func() error {
			w.register(dOrder, 2, expected.HandlerOrder)
			m := w.orderIntent("alice", dOrder, "acme/spot", dBuy, 1, 1, 900_000)
			m.Doc.TypeVersion = 2
			return w.send(w.signed("alice", m.Doc), nil)
		},
	} {
		require.ErrorIs(t, refused(), map[bool]error{true: pledgeway.ErrLimit, false: pledgeway.ErrNotAllowed}[name == "too much"], name)
	}
	// Bob's side does not belong to the app, so alice's alone uses the window.
	sell := func(lots uint64) {
		_, err := w.spotOrder("bob", "acme/spot", dSell, lots, 1)
		require.NoError(t, err)
	}
	var orders []string
	for range 8 {
		id, err := w.submit("alice", dOrder, "acme/spot", dBuy, 400, 1)
		require.NoError(t, err)
		orders = append(orders, id)
	}
	spent, seen := map[int64]int64{}, int64(0)
	for i := range 12 {
		sell(uint64(400 + 100*(i%3)))
		w.next(1)
		_, _ = w.settleSpot("acme/spot")
		total := int64(0)
		for _, id := range orders {
			total += int64(w.filled(id))
			if err := w.send(&spot.MsgResumeOrder{Principal: w.who("alice"), OrderId: id}, nil); err == nil {
				t.Logf("block %d: an order goes on after a refusal", w.Height())
			}
		}
		spent[w.Height()], seen = (total-seen)*1_000, total
		in := int64(0)
		for h := w.Height() - 4; h <= w.Height(); h++ {
			in += spent[h]
		}
		require.LessOrEqual(t, in, int64(window), "block %d", w.Height())
		if i == 5 {
			w.reborn()
		}
	}
	t.Logf("%d lots traded in 12 blocks, with 1,000 allowed in 5", seen)
	require.Greater(t, seen, int64(1_000))
	require.LessOrEqual(t, seen, int64(3_000))

	// Whatever happens to the app, its users get their funds.
	late, err := w.submit("alice", dOrder, "acme/spot", dBuy, 10, 1)
	require.NoError(t, err)
	later, err := w.submit("alice", dOrder, "acme/spot", dBuy, 10, 1)
	require.NoError(t, err)
	w.do(&apps.MsgSetListing{Authority: w.Gov(), App: dApp, Number: 1, Listed: false}, nil)
	w.do(&spot.MsgCancelOrder{Principal: w.who("alice"), OrderId: late}, nil)
	_, err = w.submit("alice", dOrder, "acme/spot", dBuy, 10, 1)
	require.ErrorIs(t, err, pledgeway.ErrState)
	w.do(&apps.MsgSetListing{Authority: w.Gov(), App: dApp, Number: 1, Listed: true, Reference: "proposal/11"}, nil)
	w.do(&apps.MsgRetireVersion{Owner: w.who("owner"), App: dApp, Number: 1}, nil)
	w.do(&spot.MsgCancelOrder{Principal: w.who("alice"), OrderId: later}, nil)
	_, err = w.submit("alice", dOrder, "acme/spot", dBuy, 10, 1)
	require.ErrorIs(t, err, pledgeway.ErrState)
	require.Error(t, w.send(w.release(2, 20), nil), "the types belong to version 1 for good")
	w.sound()
}

func (w *dStore) signed(name string, doc intents.IntentDoc) *intents.MsgSubmitIntent {
	w.t.Helper()
	a := newActor("d " + name)
	body, _, err := doc.SigningBytes()
	require.NoError(w.t, err)
	signature, err := a.Priv.Sign(body)
	require.NoError(w.t, err)
	return &intents.MsgSubmitIntent{Submitter: w.who("keeper"), Doc: doc, PublicKey: a.Priv.PubKey().Bytes(), Signature: signature}
}

// The app gets the fee it declared, once, and no other. A newer version with a
// larger fee cannot take the signatures that were given to the older one.
func TestDAnAppTakesOnlyItsDeclaredFee(t *testing.T) {
	w := newStore(t, 1_000_000_000)
	owner, eve := w.who("owner"), w.who("eve")
	quote, err := w.quoted("bob", dQuote, dusd(1_000_000), sdk.NewInt64Coin(dGold, 500_000))
	require.NoError(t, err)
	least := sdk.NewInt64Coin(dGold, 400_000)
	for name, charges := range map[string][]spot.OutputFee{
		"none":      nil,
		"more":      {{Recipient: owner, Bps: 21}},
		"less":      {{Recipient: owner, Bps: 19}},
		"another":   {{Recipient: eve, Bps: 20}},
		"one extra": {{Recipient: owner, Bps: 20}, {Recipient: eve, Bps: 1}},
		"in halves": {{Recipient: owner, Bps: 10}, {Recipient: owner, Bps: 10}},
		"twice":     {{Recipient: owner, Bps: 20}, {Recipient: owner, Bps: 20}},
	} {
		_, err := w.taken("alice", dTake, quote, dusd(1_000_000), least, charges...)
		require.Error(t, err, name)
	}
	accept, err := w.taken("alice", dTake, quote, dusd(1_000_000), least, spot.OutputFee{Recipient: owner, Bps: 20})
	require.NoError(t, err)
	w.register(dTake, 2, expected.HandlerAccept)
	w.do(w.release(2, 900, apps.IntentRef{Type: dTake, Version: 2}), nil)
	w.do(&apps.MsgSetListing{Authority: w.Gov(), App: dApp, Number: 2, Listed: true, Reference: "proposal/12"}, nil)
	conflict := w.release(1, 900)
	require.ErrorIs(t, w.send(conflict, nil), pledgeway.ErrConflict)

	before := map[string]int64{}
	for _, who := range []string{"owner", "eve", "alice", "bob"} {
		before[who] = w.has(w.who(who), dGold)
	}
	paid, dollars := w.community(Denom), w.has(w.who("bob"), Denom)
	settle := &spot.MsgSettleQuote{Executor: eve, QuoteId: quote, AcceptId: accept}
	w.do(settle, nil)
	w.do(settle, nil)
	require.EqualValues(t, 1_000, w.has(owner, dGold)-before["owner"])
	require.EqualValues(t, 499_000, w.has(w.who("alice"), dGold)-before["alice"])
	require.Equal(t, before["eve"], w.has(eve, dGold))
	require.EqualValues(t, 1_000, w.community(Denom)-paid)
	require.EqualValues(t, 1_000_000, w.has(w.who("bob"), Denom)-dollars)
	for _, d := range []string{dGold, Denom} {
		require.Zero(t, w.has(spot.ClearingAddress().String(), d))
	}
	l, err := w.App.Keepers.CollateralKeeper.Ledgers.Get(w.Ctx, collections.Join("alice/desk", Denom))
	require.NoError(t, err)
	require.Equal(t, dn(dRich/10-1_001_000), l.Credited)
	w.sound()
}

// The quotes of an app use its window too, and the refusal of one side takes
// nothing from the other.
func TestDAnAppsWindowCoversQuotes(t *testing.T) {
	w := newStore(t, 1_000_000)
	trades := 0
	for range 4 {
		quote, err := w.quoted("bob", dQuote, dusd(400_000), sdk.NewInt64Coin(dGold, 400_000))
		if err != nil {
			require.ErrorIs(t, err, pledgeway.ErrHeld)
			continue
		}
		accept, err := w.taken("alice", dTake, quote, dusd(400_000), sdk.NewInt64Coin(dGold, 1), spot.OutputFee{Recipient: w.who("owner"), Bps: 20})
		require.NoError(t, err)
		before := w.State("marketexecution", "operationalrisk", "collateral", "bank")
		if w.send(&spot.MsgSettleQuote{Executor: w.who("keeper"), QuoteId: quote, AcceptId: accept}, nil) == nil {
			trades++
		} else {
			require.Equal(t, before, w.State("marketexecution", "operationalrisk", "collateral", "bank"))
		}
	}
	require.Equal(t, 2, trades)
	w.sound()
}
