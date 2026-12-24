package keeper_test

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/marketapps/appstest"
	"github.com/terra-money/core/v2/x/marketapps/keeper"
	"github.com/terra-money/core/v2/x/marketapps/types"
	marketexecution "github.com/terra-money/core/v2/x/marketexecution/types"
	marketprivacy "github.com/terra-money/core/v2/x/marketprivacy/types"
	riskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	risk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

const (
	app    = "desk/terminal"
	order  = "desk/app-order"
	quote  = "desk/app-quote"
	accept = "desk/app-accept"
	buy    = marketexecution.Side_SIDE_BUY
	sell   = marketexecution.Side_SIDE_SELL
	usd    = appstest.USD
	luna   = appstest.Luna
	far    = 10_000
)

var (
	desk, alice, bob, carol, solver, wallet, gov = appstest.Desk, appstest.Alice, appstest.Bob, appstest.Carol, appstest.Solver, appstest.Wallet, appstest.Gov

	contract = markettest.Account("contract")
	checksum = bytes.Repeat([]byte{7}, 32)
)

type fixture struct{ *appstest.Chain }

func (f *fixture) msg() types.MsgServer     { return keeper.NewMsgServerImpl(f.Apps) }
func (f *fixture) query() types.QueryServer { return keeper.NewQueryServerImpl(f.Apps) }
func (f *fixture) guard() *markettest.Risk {
	return &markettest.Risk{K: f.Risk, Msg: riskkeeper.NewMsgServerImpl(f.Risk)}
}

func release(version uint32) types.Release {
	return types.Release{
		Template: "trading-terminal", TemplateVersion: "1.0.0",
		Schemas:   []types.Schema{{Name: "ExecuteMsg", Sha256: checksum}},
		Contracts: []types.Contract{{Address: contract, CodeId: 5, Checksum: checksum}},
		Intents:   []types.IntentRef{{Type: order, Version: version}, {Type: quote, Version: version}, {Type: accept, Version: version}},
		Markets:   []string{appstest.Market, marketexecution.QuoteMarket},
		Limits:    []types.Limit{{Denom: usd, MaxAmount: sdkmath.NewInt(100_000)}, {Denom: luna, MaxAmount: sdkmath.NewInt(100_000)}},
		Fees:      []types.Fee{{Recipient: wallet.Addr, Bps: 25}},
	}
}

// bare has the app's types and contract, but not the app.
func bare(t testing.TB) *fixture {
	t.Helper()
	f := &fixture{appstest.New(t)}
	f.Contracts[contract] = appstest.Code{ID: 5, Checksum: checksum}
	for version := uint32(1); version <= 2; version++ {
		f.Type(order, version, expected.HandlerOrder)
		f.Type(quote, version, expected.HandlerQuote)
		f.Type(accept, version, expected.HandlerAccept)
	}
	return f
}

// newFixture has version 1 of the app, listed, with a budget over 10 blocks.
func newFixture(t testing.TB, budget int64) *fixture {
	t.Helper()
	f := bare(t)
	require.NoError(t, f.publish(1, release(1)))
	require.NoError(t, f.list(1, true))
	f.guard().Register(t0(t), f.Ctx, desk.Addr, keeper.Scope(app), types.ModuleName, risk.ScopeVersion{
		Actions: []risk.Action{
			markettest.Permit(types.ActionTrade, risk.State_STATE_NORMAL, "usd", "luna"),
			markettest.Permit(risk.ActionReceive, risk.State_STATE_HALTED), markettest.Permit(risk.ActionRecord, risk.State_STATE_HALTED),
		},
		Budgets: []risk.Budget{markettest.Rolling("usd", usd, budget, 10), markettest.Rolling("luna", luna, budget, 10)},
	})
	return f
}

// t0 gives markettest the test it wants.
func t0(t testing.TB) *testing.T { return t.(*testing.T) }

func (f *fixture) publish(n uint32, r types.Release) error {
	_, err := f.msg().PublishVersion(f.Ctx, &types.MsgPublishVersion{Owner: desk.Addr, App: app, Number: n, Release: r})
	return err
}

func (f *fixture) list(n uint32, listed bool) error {
	msg := &types.MsgSetListing{Authority: gov, App: app, Number: n, Listed: listed}
	if listed {
		msg.Reference = "proposal/7"
	}
	_, err := f.msg().SetListing(f.Ctx, msg)
	return err
}

func (f *fixture) stopped(n uint32) []string {
	f.Helper()
	res, err := f.query().Version(f.Ctx, &types.QueryVersionRequest{App: app, Number: n})
	require.NoError(f, err)
	return res.StoppedBy
}

func (f *fixture) appOrder(a appstest.Account, side marketexecution.Side, lots, price uint64) intents.IntentDoc {
	f.Helper()
	return appstest.As(f.Order(a, appstest.Market, side, lots, price, far), order, 1)
}

func (f *fixture) must(a appstest.Account, doc intents.IntentDoc) string {
	f.Helper()
	id, err := f.Submit(a, doc)
	require.NoError(f, err)
	return id
}

func (f *fixture) refuse(want error, a appstest.Account, doc intents.IntentDoc) error {
	f.Helper()
	return f.Refused(want, func() error { _, err := f.Submit(a, doc); return err })
}

func (f *fixture) settle() (*marketexecution.MsgSettleBatchResponse, error) {
	m, err := f.Exec.Markets.Get(f.Ctx, appstest.Market)
	require.NoError(f, err)
	return f.Exec.SettleBatch(f.Ctx, &marketexecution.MsgSettleBatch{Executor: solver.Addr, Market: m.Id, Number: m.LastBatch + 1})
}

func (f *fixture) filled(id string) uint64 {
	f.Helper()
	o, err := f.Exec.Orders.Get(f.Ctx, id)
	require.NoError(f, err)
	return o.Filled
}

func coin(denom string, amount int64) sdk.Coin { return sdk.NewInt64Coin(denom, amount) }

func TestPublish(t *testing.T) {
	f := bare(t)
	f.Refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.msg().PublishVersion(f.Ctx, &types.MsgPublishVersion{Owner: alice.Addr, App: app, Number: 1, Release: release(1)})
		return err
	})
	f.Refused(pledgeway.ErrState, func() error { return f.publish(2, release(1)) })
	require.NoError(t, f.publish(1, release(1)))
	res, err := f.msg().PublishVersion(f.Ctx, &types.MsgPublishVersion{Owner: desk.Addr, App: app, Number: 1, Release: release(1)})
	require.NoError(t, err)
	require.True(t, res.Existing)
	f.Refused(pledgeway.ErrConflict, func() error { return f.publish(1, release(2)) })
	f.Refused(pledgeway.ErrConflict, func() error { return f.publish(2, release(1)) })
	f.Refused(pledgeway.ErrConflict, func() error {
		_, err := f.msg().PublishVersion(f.Ctx, &types.MsgPublishVersion{Owner: desk.Addr, App: "desk/second", Number: 1, Release: release(2)})
		return err
	})
	require.NoError(t, f.publish(2, release(2)))
	f.Restart()

	page, err := f.query().Versions(f.Ctx, &types.QueryVersionsRequest{App: app, Pagination: &query.PageRequest{Limit: 1}})
	require.NoError(t, err)
	require.Len(t, page.Versions, 1)
	require.NotEmpty(t, page.Pagination.NextKey)
	b, err := f.query().Binding(f.Ctx, &types.QueryBindingRequest{Type: quote, Version: 2})
	require.NoError(t, err)
	require.EqualValues(t, 2, b.Binding.Version)
	_, err = f.query().App(f.Ctx, &types.QueryAppRequest{Id: "desk/none"})
	require.Equal(t, codes.NotFound, status.Code(err))
	apps, err := f.query().Apps(f.Ctx, &types.QueryAppsRequest{})
	require.NoError(t, err)
	require.Equal(t, []types.App{{Id: app, Latest: 2, RegisteredHeight: f.Ctx.BlockHeight()}}, apps.Apps)
}

func TestReleaseRules(t *testing.T) {
	f := bare(t)
	f.Intents.RegisterHandler("test.pays", f.Exec.OrderHandler())
	f.Type("desk/pays", 1, "test.pays")
	for name, change := range map[string]func(r *types.Release){
		"no template":            func(r *types.Release) { r.Template = "" },
		"no intents":             func(r *types.Release) { r.Intents = nil },
		"no markets":             func(r *types.Release) { r.Markets = nil },
		"no limits":              func(r *types.Release) { r.Limits = nil },
		"type of someone else":   func(r *types.Release) { r.Intents[0].Type = "alice/order" },
		"unknown type":           func(r *types.Release) { r.Intents[0].Type = "desk/none" },
		"type version zero":      func(r *types.Release) { r.Intents[0].Version = 0 },
		"type that is no trade":  func(r *types.Release) { r.Intents[0] = types.IntentRef{Type: "desk/pays", Version: 1} },
		"intent twice":           func(r *types.Release) { r.Intents[1] = r.Intents[0] },
		"unknown market":         func(r *types.Release) { r.Markets[0] = "desk/none" },
		"market without a limit": func(r *types.Release) { r.Limits = r.Limits[:1] },
		"limit of zero":          func(r *types.Release) { r.Limits[0].MaxAmount = sdkmath.ZeroInt() },
		"limit above 2^128":      func(r *types.Release) { r.Limits[0].MaxAmount = types.MaxAmount.AddRaw(1) },
		"fee of zero":            func(r *types.Release) { r.Fees[0].Bps = 0 },
		"fee above the limit":    func(r *types.Release) { r.Fees[0].Bps = 1_001 },
		"fee nobody could pay":   func(r *types.Release) { r.Markets = r.Markets[:1] },
		"fee to nobody":          func(r *types.Release) { r.Fees[0].Recipient = "x" },
		"other code":             func(r *types.Release) { r.Contracts[0].CodeId = 6 },
		"other checksum":         func(r *types.Release) { r.Contracts[0].Checksum = bytes.Repeat([]byte{8}, 32) },
		"no contract":            func(r *types.Release) { r.Contracts[0].Address = alice.Addr },
		"short schema hash":      func(r *types.Release) { r.Schemas[0].Sha256 = nil },
		"too many schemas": func(r *types.Release) {
			for i := range 40 {
				r.Schemas = append(r.Schemas, types.Schema{Name: fmt.Sprint(i), Sha256: checksum})
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := release(1)
			change(&r)
			f.Refused(nil, func() error { return f.publish(1, r) })
		})
	}
}

// TestListing keeps tokens with a value away from apps that governance has not
// seen, and from their next versions.
func TestListing(t *testing.T) {
	f := newFixture(t, 1_000_000)
	doc := f.appOrder(alice, buy, 1, 100)
	f.Refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.msg().SetListing(f.Ctx, &types.MsgSetListing{Authority: desk.Addr, App: app, Number: 1, Listed: true, Reference: "me"})
		return err
	})
	require.NoError(t, f.list(1, false))
	require.Equal(t, []string{types.ReasonUnlisted}, f.stopped(1))
	refusal := f.refuse(pledgeway.ErrState, alice, doc)
	require.Equal(t, []string{types.ReasonUnlisted}, pledgeway.Reasons(refusal))
	params := types.DefaultParams()
	params.FixtureDenoms = []string{usd}
	update := func() {
		_, err := f.msg().UpdateParams(f.Ctx, &types.MsgUpdateParams{Authority: gov, Params: params})
		require.NoError(t, err)
	}
	update()
	f.refuse(pledgeway.ErrState, alice, doc)
	params.FixtureDenoms = []string{usd, luna}
	update()
	f.must(alice, doc)
	params.FixtureDenoms = nil
	update()
	require.NoError(t, f.list(1, true))
	require.Empty(t, f.stopped(1))
	require.NoError(t, f.publish(2, release(2)))
	require.Equal(t, []string{types.ReasonUnlisted}, f.stopped(2), "a listing is for one version")
	f.Refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.msg().UpdateParams(f.Ctx, &types.MsgUpdateParams{Authority: desk.Addr, Params: params})
		return err
	})
}

func TestOrderRules(t *testing.T) {
	f := newFixture(t, 1_000_000)
	f.Market("desk/other")
	f.refuse(pledgeway.ErrNotAllowed, alice, appstest.As(f.Order(alice, "desk/other", buy, 1, 100, far), order, 1))
	f.refuse(pledgeway.ErrLimit, alice, f.appOrder(alice, buy, 100, 100))
	// Version 2 of the type exists, but no version of the app has it.
	f.refuse(pledgeway.ErrNotAllowed, alice, appstest.As(f.Order(alice, appstest.Market, buy, 1, 100, far), order, 2))

	mine, direct := f.must(alice, f.appOrder(alice, buy, 5, 100)), f.must(bob, f.Order(bob, appstest.Market, sell, 5, 100, far))
	o, err := f.query().OpenIntent(f.Ctx, &types.QueryOpenIntentRequest{IntentId: mine})
	require.NoError(t, err)
	require.Equal(t, types.OpenIntent{IntentId: mine, App: app, Version: 1}, o.OpenIntent)
	_, err = f.query().OpenIntent(f.Ctx, &types.QueryOpenIntentRequest{IntentId: direct})
	require.Equal(t, codes.NotFound, status.Code(err), "a direct order belongs to no app")
	f.Restart()
	f.Block()
	_, err = f.settle()
	require.NoError(t, err)
	require.EqualValues(t, 5, f.filled(mine))
	require.EqualValues(t, 5, f.filled(direct))
	_, err = f.query().OpenIntent(f.Ctx, &types.QueryOpenIntentRequest{IntentId: mine})
	require.Equal(t, codes.NotFound, status.Code(err))
	f.Sound()
}

// TestFees settles a quoted trade through the app. The user pays the app's fee
// out of what comes back, and the community fee as anywhere else.
func TestFees(t *testing.T) {
	f := newFixture(t, 1_000_000)
	input, output := coin(usd, 50_000), coin(luna, 40_000)
	maker := f.must(bob, appstest.As(f.Quote(bob, alice.Addr, input, output, far), quote, 1))
	take := func(fees ...marketexecution.OutputFee) intents.IntentDoc {
		return appstest.As(f.Accept(alice, maker, input, coin(luna, 1), far, fees...), accept, 1)
	}
	own := marketexecution.OutputFee{Recipient: wallet.Addr, Bps: 25}
	for name, doc := range map[string]intents.IntentDoc{
		"no fee":        take(),
		"lower fee":     take(marketexecution.OutputFee{Recipient: wallet.Addr, Bps: 24}),
		"higher fee":    take(marketexecution.OutputFee{Recipient: wallet.Addr, Bps: 26}),
		"other account": take(marketexecution.OutputFee{Recipient: carol.Addr, Bps: 25}),
		"one more":      take(own, marketexecution.OutputFee{Recipient: carol.Addr, Bps: 1}),
	} {
		t.Run(name, func(t *testing.T) {
			f.refuse(pledgeway.ErrNotAllowed, alice, doc)
		})
	}
	// The app cannot put another community fee in what the user signs.
	free := take(own)
	payload, err := marketexecution.CheckAccept(free, marketexecution.Ceilings())
	require.NoError(t, err)
	payload.Fee.Bps, free.Quantity = 0, input.Amount
	free.Payload, err = payload.Marshal()
	require.NoError(t, err)
	f.refuse(pledgeway.ErrNotAllowed, alice, free)

	id := f.must(alice, take(own))
	trade, _, err := f.Exec.SettleQuote(f.Ctx, &marketexecution.MsgSettleQuote{Executor: solver.Addr, QuoteId: maker, AcceptId: id})
	require.NoError(t, err)
	require.EqualValues(t, 100, f.Bank.Amount(f.Ctx, wallet.Addr, luna).Int64(), "25 basis points of 40,000")
	require.EqualValues(t, 39_900, trade.Net.Int64())
	require.EqualValues(t, 50, f.Community(usd), "10 basis points of 50,000")
	f.Sound()
}

// TestWindow spends the app's budget. Its orders wait or leave the batch, and
// the ones of others trade.
func TestWindow(t *testing.T) {
	f := newFixture(t, 6_000)
	f.refuse(pledgeway.ErrHeld, alice, f.appOrder(alice, buy, 7, 100))
	first, second := f.must(alice, f.appOrder(alice, buy, 4, 100)), f.must(carol, f.appOrder(carol, buy, 4, 100))
	direct := f.must(carol, f.Order(carol, appstest.Market, buy, 4, 99, far))
	f.must(bob, f.Order(bob, appstest.Market, sell, 12, 90, far))
	f.Block()
	res, err := f.settle()
	require.NoError(t, err)
	require.Equal(t, []string{second}, res.Suspended)
	require.Equal(t, []uint64{4, 0, 4}, []uint64{f.filled(first), f.filled(second), f.filled(direct)})
	f.Sound()

	f.At(f.Ctx.BlockHeight() + 11)
	require.NoError(t, f.Exec.ResumeOrder(f.Ctx, &marketexecution.MsgResumeOrder{Principal: carol.Addr, OrderId: second}))
	f.Block()
	_, err = f.settle()
	require.NoError(t, err)
	require.EqualValues(t, 4, f.filled(second), "the window has passed")
	f.Sound()
}

// TestTrip stops the app in x/operationalrisk. Nobody's funds are stuck, and
// the market goes on.
func TestTrip(t *testing.T) {
	f := newFixture(t, 1_000_000)
	mine, direct := f.must(alice, f.appOrder(alice, buy, 4, 100)), f.must(carol, f.Order(carol, appstest.Market, buy, 4, 90, far))
	f.must(bob, f.Order(bob, appstest.Market, sell, 4, 90, far))
	f.guard().Trip(t, f.Ctx, keeper.Scope(app), risk.State_STATE_EXIT_ONLY)
	f.refuse(pledgeway.ErrHeld, alice, f.appOrder(alice, buy, 1, 100))
	f.Block()
	res, err := f.settle()
	require.NoError(t, err)
	require.Equal(t, []string{mine}, res.Suspended)
	require.EqualValues(t, 4, f.filled(direct))
	before := f.Reserved(alice, usd)
	_, _, err = f.Exec.CancelOrder(f.Ctx, &marketexecution.MsgCancelOrder{Principal: alice.Addr, OrderId: mine})
	require.NoError(t, err)
	require.EqualValues(t, 4_004, before-f.Reserved(alice, usd))
	f.Sound()
}

func TestNeedsScope(t *testing.T) {
	f := bare(t)
	require.NoError(t, f.publish(1, release(1)))
	require.NoError(t, f.list(1, true))
	refusal := f.refuse(pledgeway.ErrHeld, alice, f.appOrder(alice, buy, 1, 100))
	require.Equal(t, []string{market.ReasonScopeMissing}, pledgeway.Reasons(refusal))
}

// TestPolicy uses the app's scope in x/policy: a list of users and a pause.
func TestPolicy(t *testing.T) {
	f := newFixture(t, 1_000_000)
	grant := func(action string) policy.Grant {
		return policy.Grant{Principal: alice.Addr, Actions: []string{action}, Denom: usd, MaxAmount: sdkmath.NewInt(100_000)}
	}
	f.Rules(app, grant(types.ActionOpen), grant(types.ActionTrade))
	f.refuse(pledgeway.ErrDenied, carol, f.appOrder(carol, buy, 1, 100))
	mine := f.must(alice, f.appOrder(alice, buy, 1, 100))
	f.must(bob, f.Order(bob, appstest.Market, sell, 1, 90, far))
	f.Pause(app, types.ActionTrade)
	f.Block()
	f.Refused(pledgeway.ErrHeld, func() error { _, err := f.settle(); return err })
	require.Zero(t, f.filled(mine))
	_, _, err := f.Exec.CancelOrder(f.Ctx, &marketexecution.MsgCancelOrder{Principal: alice.Addr, OrderId: mine})
	require.NoError(t, err)
	f.Sound()
}

// TestUpgrade retires a version and changes the app's code while orders are
// open. They keep the rules that their owners signed.
func TestUpgrade(t *testing.T) {
	f := newFixture(t, 1_000_000)
	mine := f.must(alice, f.appOrder(alice, buy, 4, 100))
	next := release(2)
	next.Limits[0].MaxAmount, next.Limits[1].MaxAmount = sdkmath.OneInt(), sdkmath.OneInt()
	next.Contracts[0].CodeId = 6
	f.Refused(pledgeway.ErrState, func() error { return f.publish(2, next) })
	f.Contracts[contract] = appstest.Code{ID: 6, Checksum: checksum}
	require.Equal(t, []string{types.ReasonCode}, f.stopped(1))
	refusal := f.refuse(pledgeway.ErrState, alice, f.appOrder(alice, buy, 1, 100))
	require.Equal(t, []string{types.ReasonCode}, pledgeway.Reasons(refusal))
	require.NoError(t, f.publish(2, next))
	f.Refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.msg().RetireVersion(f.Ctx, &types.MsgRetireVersion{Owner: alice.Addr, App: app, Number: 1})
		return err
	})
	_, err := f.msg().RetireVersion(f.Ctx, &types.MsgRetireVersion{Owner: desk.Addr, App: app, Number: 1})
	require.NoError(t, err)
	require.Equal(t, []string{types.ReasonRetired, types.ReasonCode}, f.stopped(1))
	f.Restart()
	f.must(bob, f.Order(bob, appstest.Market, sell, 4, 90, far))
	f.Block()
	_, err = f.settle()
	require.NoError(t, err)
	require.EqualValues(t, 4, f.filled(mine))
	f.Sound()
}

// TestSealedMarket sends an app's order through a sealed round. Both sets of
// rules hold.
func TestSealedMarket(t *testing.T) {
	f := newFixture(t, 1_000_000)
	const sealed = "desk/sealed"
	f.Market(sealed)
	require.NoError(t, f.Privacy.RegisterVenue(f.Ctx, &marketprivacy.MsgRegisterVenue{Owner: desk.Addr, Market: sealed, Terms: marketprivacy.VenueTerms{
		CommitBlocks: 2, RevealBlocks: 2, SettleBlocks: 11, IntentType: order, IntentVersion: 2,
	}}))
	next := release(2)
	next.Markets = []string{sealed}
	next.Fees = nil
	require.NoError(t, f.publish(2, next))
	require.NoError(t, f.list(2, true))
	require.NoError(t, f.Privacy.SetVenueActive(f.Ctx, &marketprivacy.MsgSetVenueActive{Authority: gov, Market: sealed, Active: true}))
	f.Block()
	start := f.Ctx.BlockHeight()
	salt := bytes.Repeat([]byte{1}, 32)
	good := appstest.As(f.Order(alice, sealed, buy, 1, 100, start+15), order, 2)
	large := appstest.As(f.Order(alice, sealed, buy, 200, 100, start+15), order, 2)
	f.refuse(pledgeway.ErrNotAllowed, alice, good)
	for _, doc := range []intents.IntentDoc{good, large} {
		msg, err := marketprivacy.Seal(doc, alice.Addr, sealed, 1, salt)
		require.NoError(t, err)
		_, _, err = f.Privacy.Commit(f.Ctx, msg)
		require.NoError(t, err)
	}
	f.At(start + 2)
	open := func(doc intents.IntentDoc) error {
		_, _, err := f.Privacy.Reveal(f.Ctx, &marketprivacy.MsgReveal{
			Sender: solver.Addr, Market: sealed, Round: 1, Committer: alice.Addr, Salt: salt, Doc: doc,
			PublicKey: alice.Key.PubKey().Bytes(), Signature: f.Sign(alice, doc), SetDigest: f.digest(sealed),
		})
		return err
	}
	f.Refused(pledgeway.ErrLimit, func() error { return open(large) })
	require.NoError(t, open(good))
}

func (f *fixture) digest(sealed string) []byte {
	f.Helper()
	g, err := f.Privacy.ExportGenesis(f.Ctx)
	require.NoError(f, err)
	require.Equal(f, sealed, g.Rounds[0].Market)
	return g.Rounds[0].SetDigest
}

func TestGenesisRefusesWhatCannotBe(t *testing.T) {
	f := newFixture(t, 1_000_000)
	f.must(alice, f.appOrder(alice, buy, 4, 100))
	require.NoError(t, f.publish(2, release(2)))
	good := func() types.GenesisState {
		g, err := f.Apps.ExportGenesis(f.Ctx)
		require.NoError(t, err)
		return *g
	}
	require.NoError(t, good().Validate())
	for name, spoil := range map[string]func(g *types.GenesisState){
		"params":              func(g *types.GenesisState) { g.Params.MaxFeeBps = 0 },
		"fixture twice":       func(g *types.GenesisState) { g.Params.FixtureDenoms = []string{usd, usd} },
		"app twice":           func(g *types.GenesisState) { g.Apps = append(g.Apps, g.Apps[0]) },
		"no app":              func(g *types.GenesisState) { g.Apps = nil },
		"missing version":     func(g *types.GenesisState) { g.Versions = g.Versions[1:] },
		"version twice":       func(g *types.GenesisState) { g.Versions[1] = g.Versions[0] },
		"type in two":         func(g *types.GenesisState) { g.Versions[1].Release.Intents = g.Versions[0].Release.Intents },
		"listed by nobody":    func(g *types.GenesisState) { g.Versions[0].ListingReference = "" },
		"bad release":         func(g *types.GenesisState) { g.Versions[0].Release.Limits = nil },
		"intent twice":        func(g *types.GenesisState) { g.OpenIntents = append(g.OpenIntents, g.OpenIntents[0]) },
		"intent of no app":    func(g *types.GenesisState) { g.OpenIntents[0].Version = 9 },
		"intent without a ID": func(g *types.GenesisState) { g.OpenIntents[0].IntentId = "x" },
	} {
		t.Run(name, func(t *testing.T) {
			g := good()
			spoil(&g)
			require.Error(t, g.Validate())
		})
	}
	other := appstest.New(t)
	other.Refused(pledgeway.ErrNotFound, func() error { return other.Apps.InitGenesis(other.Ctx, good()) })
}

// TestRandomTrading mixes orders of the app with direct ones. Whatever comes,
// the app stays within its window and no coin is lost.
func TestRandomTrading(t *testing.T) {
	const budget, window = 20_000, 10
	traded := 0
	for seed := range int64(10) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			f := newFixture(t, budget)
			open := map[string]string{}
			spent := map[int64]map[string]int64{}
			traders := []appstest.Account{alice, bob, carol}
			for range 60 {
				a := traders[rng.Intn(3)]
				side := []marketexecution.Side{buy, sell}[rng.Intn(2)]
				doc := f.Order(a, appstest.Market, side, uint64(1+rng.Intn(9)), uint64(90+rng.Intn(20)), far)
				if rng.Intn(3) > 0 {
					doc = appstest.As(doc, order, 1)
				}
				if id, err := f.Submit(a, doc); err == nil && doc.Type == order {
					open[id] = doc.Denom
				} else {
					require.True(t, err == nil || doc.Type == order, "a direct order is never refused")
				}
				f.Block()
				if rng.Intn(3) == 0 {
					if res, err := f.settle(); err == nil {
						now := map[string]int64{}
						for _, fill := range res.Fills {
							if denom, ok := open[fill.OrderId]; ok {
								now[denom] += fill.Spent.Amount.Add(fill.Fee).Int64()
								traded++
							}
						}
						spent[f.Ctx.BlockHeight()] = now
					}
				}
				for _, denom := range []string{usd, luna} {
					sum := int64(0)
					for h := f.Ctx.BlockHeight() - window + 1; h <= f.Ctx.BlockHeight(); h++ {
						sum += spent[h][denom]
					}
					require.LessOrEqual(t, sum, int64(budget))
				}
				if rng.Intn(15) == 0 {
					f.Restart()
				}
			}
			f.Sound()
		})
	}
	require.Greater(t, traded, 50)
}
