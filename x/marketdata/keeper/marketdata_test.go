package keeper_test

import (
	"fmt"
	"math/big"
	"math/rand"
	"strings"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	intentskeeper "github.com/terra-money/core/v2/x/intents/keeper"
	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/marketdata/keeper"
	"github.com/terra-money/core/v2/x/marketdata/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	oracle "github.com/terra-money/core/v2/x/priceoracle/types"
)

const (
	chainID = "pledge-test"
	// monday is 00:00 UTC on a Monday.
	monday = int64(1_800_230_400)
	hour   = int64(3600)
)

func addr(name string) string {
	b := make([]byte, 20)
	copy(b, name)
	return sdk.AccAddress(b).String()
}

var gov, exchange = addr("gov"), addr("exchange")

// feeds answers like x/priceoracle.
type feeds struct {
	prices map[string]oracle.Price
	states map[string]oracle.PriceState
}

func (f *feeds) Price(_ sdk.Context, feed string) (oracle.Price, oracle.PriceState, error) {
	state, ok := f.states[feed]
	if !ok {
		return oracle.Price{}, 0, pledgeway.ErrNotFound.Wrap(feed)
	}
	return f.prices[feed], state, nil
}

type fixture struct {
	*require.Assertions
	ctx    sdk.Context
	k      *keeper.Keeper
	msg    types.MsgServer
	qry    types.QueryServer
	oracle *feeds
	rate   *rateProvider

	luna, xluna, usdc, usd types.Ref
}

type rateProvider struct {
	rate types.Rate
	err  error
}

func (r *rateProvider) Rate(sdk.Context, string) (types.Rate, error) { return r.rate, r.err }

func empty(t *testing.T) *fixture {
	t.Helper()
	keys := storetypes.NewKVStoreKeys(types.StoreKey)
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	o := &feeds{map[string]oracle.Price{}, map[string]oracle.PriceState{}}
	r := &rateProvider{err: pledgeway.ErrNotFound}
	k := keeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[types.StoreKey]), o, map[string]types.RateProvider{"liquidstaking": r}, nil, gov)
	ctx := testutil.DefaultContextWithKeys(keys, nil, nil).WithChainID(chainID).WithBlockHeight(1000).WithBlockTime(time.Unix(monday+12*hour, 0))
	return &fixture{Assertions: require.New(t), ctx: ctx, k: k, msg: keeper.NewMsgServerImpl(k), qry: keeper.NewQueryServerImpl(k), oracle: o, rate: r}
}

func newFixture(t *testing.T) *fixture {
	f := empty(t)
	g := types.DefaultGenesis()
	f.NoError(f.k.InitGenesis(f.ctx, *g))
	f.luna = f.asset(bank("uluna", "LUNA"))
	f.xluna = f.asset(bank("factory/issuer/xluna", "xLUNA"))
	f.usdc = f.asset(voucher("transfer/channel-1", "uusdc"))
	f.usd = f.asset(types.Asset{Kind: types.AssetKind_ASSET_KIND_UNIT, Reference: "USD", Symbol: "USD", Decimals: 2})
	return f
}

func bank(denom, symbol string) types.Asset {
	return types.Asset{ChainId: chainID, Kind: types.AssetKind_ASSET_KIND_BANK, Reference: denom, Symbol: symbol, Decimals: 6}
}

func voucher(path, base string) types.Asset {
	a := bank(types.VoucherDenom(path, base), "USDC")
	a.Origin = types.Origin{IbcPath: path, BaseDenom: base, ChainId: "noble-1", MintAuthority: "noble1issuer"}
	return a
}

func (f *fixture) asset(a types.Asset) types.Ref {
	res, err := f.msg.SetAsset(f.ctx, &types.MsgSetAsset{Authority: gov, Asset: a})
	f.NoError(err)
	return types.Ref{Id: res.Binding.Id, Version: res.Binding.Version}
}

func (f *fixture) source(s types.Source) (types.Ref, error) {
	for _, v := range []*sdkmath.Int{&s.MinValue, &s.MaxValue} {
		if v.IsNil() {
			*v = sdkmath.ZeroInt()
		}
	}
	res, err := f.msg.SetSource(f.ctx, &types.MsgSetSource{Authority: gov, Source: s})
	if err != nil {
		return types.Ref{}, err
	}
	return types.Ref{Id: s.Id, Version: res.Version}, nil
}

func (f *fixture) must(s types.Source) types.Ref {
	ref, err := f.source(s)
	f.NoError(err)
	return ref
}

// reference is a source on a feed of the same name.
func (f *fixture) reference(id string, base types.Ref) types.Source {
	return types.Source{Id: id, Base: base, Quote: f.usd, Decimals: 8, MaxAgeSeconds: 60,
		Input: &types.Source_Reference{Reference: &types.Reference{Feed: id, FeedVersion: 1, Base: id, Quote: "USD"}}}
}

func (f *fixture) receipt(id string, base, underlying types.Ref) types.Source {
	return types.Source{Id: id, Base: base, Quote: f.usd, Decimals: 8, MaxAgeSeconds: 60,
		Input: &types.Source_Redemption{Redemption: &types.Redemption{Provider: "liquidstaking", MaxAgeBlocks: 10, Underlying: underlying}}}
}

// price commits a price to a feed as fresh, observed ago seconds before.
func (f *fixture) price(feed string, value, ago int64) {
	at := f.ctx.BlockTime().Unix() - ago
	f.oracle.prices[feed] = oracle.Price{Feed: feed, Version: 1, Value: sdkmath.NewInt(value), Decimals: 8, Base: feed, Quote: "USD",
		SignedHeight: 998, AppliedHeight: 999, ObservedAt: at, Power: 80, TotalPower: 100}
	f.oracle.states[feed] = oracle.PriceState_PRICE_STATE_FRESH
}

func (f *fixture) observe(ref types.Ref) types.Observation {
	res, err := f.qry.Observation(f.ctx, &types.QueryObservationRequest{Id: ref.Id, Version: ref.Version})
	f.NoError(err)
	return res.Observation
}

// held checks that money may not move, and why.
func (f *fixture) held(ref types.Ref, reasons ...string) {
	_, err := f.k.RequireValue(f.ctx, ref, 0)
	f.ErrorIs(err, pledgeway.ErrHeld)
	f.False(pledgeway.IsTerminal(err))
	f.Equal(reasons, pledgeway.Reasons(err))
}

func (f *fixture) after(d int64) {
	f.ctx = f.ctx.WithBlockTime(f.ctx.BlockTime().Add(time.Duration(d) * time.Second))
}

func (f *fixture) roundTrip(t *testing.T) {
	g, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	next := empty(t)
	next.ctx = f.ctx.WithMultiStore(next.ctx.MultiStore())
	f.NoError(next.k.InitGenesis(next.ctx, *g))
	again, err := next.k.ExportGenesis(next.ctx)
	f.NoError(err)
	a, err := g.Marshal()
	f.NoError(err)
	b, err := again.Marshal()
	f.NoError(err)
	f.Equal(a, b)
}

// spend is an intent handler whose payload is an asset binding.
type spend struct {
	k     *keeper.Keeper
	kind  types.AssetKind
	asset string
}

func (s spend) check(ctx sdk.Context, i intents.Intent) error {
	var b types.AssetBinding
	if err := pledgeway.DecodeCanonical(i.Doc.Payload, &b); err != nil {
		return err
	}
	_, err := s.k.VerifyAsset(ctx, b, s.kind, s.asset)
	return err
}
func (s spend) Open(ctx sdk.Context, i intents.Intent) error { return s.check(ctx, i) }
func (s spend) Fill(ctx sdk.Context, i intents.Intent, _ expected.FillRequest) ([]pledgeway.EffectRef, error) {
	return []pledgeway.EffectRef{pledgeway.NewEffect(ctx, "test", "spend", i.Id)}, s.check(ctx, i)
}
func (spend) Closed(sdk.Context, intents.Intent) error { return nil }

type namespaces struct{ expected.Policy }

func (namespaces) NamespaceOwner(sdk.Context, string) (sdk.AccAddress, error) {
	return sdk.AccAddressFromBech32(gov)
}

// MD1: two assets with one symbol, and signed intents that mean another trace
// or contract.
func TestMD1AssetIdentity(t *testing.T) {
	f := newFixture(t)
	other := voucher("transfer/channel-9", "uusdc")
	other.Decimals = 18
	second := f.asset(other)
	token := types.Asset{ChainId: chainID, Kind: types.AssetKind_ASSET_KIND_CONTRACT, Reference: addr("cw20-real"), Symbol: "USDC", Decimals: 6}
	f.asset(token)
	for ref, decimals := range map[types.Ref]uint32{f.usdc: 6, second: 18} {
		res, err := f.qry.Asset(f.ctx, &types.QueryAssetRequest{Id: ref.Id})
		f.NoError(err)
		f.Equal("USDC", res.Asset.Symbol)
		f.Equal(decimals, res.Asset.Decimals)
		same, err := f.qry.AssetByReference(f.ctx, &types.QueryAssetByReferenceRequest{ChainId: chainID, Kind: res.Asset.Kind, Reference: res.Asset.Reference})
		f.NoError(err)
		f.Equal(res, same)
	}

	both := storetypes.NewKVStoreKeys(intents.StoreKey, types.StoreKey)
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	k := keeper.NewKeeper(cdc, runtime.NewKVStoreService(both[types.StoreKey]), f.oracle, map[string]types.RateProvider{"liquidstaking": f.rate}, nil, gov)
	ik := intentskeeper.NewKeeper(cdc, runtime.NewKVStoreService(both[intents.StoreKey]), namespaces{}, gov)
	ik.RegisterHandler("test.voucher", spend{k, types.AssetKind_ASSET_KIND_BANK, types.VoucherDenom("transfer/channel-1", "uusdc")})
	ik.RegisterHandler("test.contract", spend{k, token.Kind, token.Reference})
	ctx := testutil.DefaultContextWithKeys(both, nil, nil).WithChainID(chainID).WithBlockHeight(1000).WithBlockTime(f.ctx.BlockTime()).WithTxBytes([]byte("tx"))
	g, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	f.NoError(k.InitGenesis(ctx, *g))
	f.NoError(ik.InitGenesis(ctx, *intents.DefaultGenesis()))
	msg := intentskeeper.NewMsgServerImpl(ik)
	for _, name := range []string{"voucher", "contract"} {
		_, err := msg.RegisterType(ctx, &intents.MsgRegisterType{Publisher: gov, Name: "test/" + name, Version: 1, Schema: name, Handler: "test." + name, FillRule: intents.FillRule_FILL_RULE_EXACT})
		f.NoError(err)
	}
	key := secp256k1.GenPrivKeyFromSecret([]byte("signer"))
	signer := sdk.AccAddress(key.PubKey().Address()).String()
	nonce := 0
	submit := func(name string, a types.Asset) (string, error) {
		a.Version = 1
		b, err := a.Bind()
		f.NoError(err)
		payload, err := b.Marshal()
		f.NoError(err)
		nonce++
		doc := intents.IntentDoc{ChainId: chainID, Type: "test/" + name, TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte(name)), Principal: signer,
			Nonce: fmt.Sprint(nonce), Deadline: pledgeway.Deadline{Height: 2000}, Denom: "uluna", Quantity: sdkmath.NewInt(5), Payload: payload}
		bytes, _, err := doc.SigningBytes()
		f.NoError(err)
		sig, err := key.Sign(bytes)
		f.NoError(err)
		res, err := msg.SubmitIntent(ctx, &intents.MsgSubmitIntent{Submitter: signer, Doc: doc, PublicKey: key.PubKey().Bytes(), Signature: sig})
		if err != nil {
			return "", err
		}
		return res.IntentId, nil
	}
	good := voucher("transfer/channel-1", "uusdc")
	id, err := submit("voucher", good)
	f.NoError(err)
	_, err = msg.Fill(ctx, &intents.MsgFill{Executor: signer, IntentId: id, FillId: "1", Quantity: sdkmath.NewInt(5)})
	f.NoError(err)
	_, err = submit("contract", token)
	f.NoError(err)

	trace, issuer, decimals, wrongToken := good, good, good, token
	// The denom is right, and the signer believed in another trace.
	trace.Origin.IbcPath = "transfer/channel-9"
	issuer.Origin.MintAuthority = "noble1other"
	decimals.Decimals = 18
	wrongToken.Reference = addr("cw20-fake")
	for name, a := range map[string]types.Asset{"trace": trace, "issuer": issuer, "decimals": decimals, "other voucher": other, "cw20": token} {
		_, err := submit("voucher", a)
		f.ErrorIs(err, pledgeway.ErrEvidence, name)
		f.True(pledgeway.IsTerminal(err), name)
	}
	_, err = submit("contract", wrongToken)
	f.ErrorIs(err, pledgeway.ErrEvidence)
}

func TestAssetRules(t *testing.T) {
	f := newFixture(t)
	for name, change := range map[string]func(*types.Asset){
		"trace":     func(a *types.Asset) { a.Origin.IbcPath = "transfer/channel-2" },
		"no trace":  func(a *types.Asset) { a.Origin = types.Origin{} },
		"no chain":  func(a *types.Asset) { a.ChainId = "" },
		"kind":      func(a *types.Asset) { a.Kind = 0 },
		"decimals":  func(a *types.Asset) { a.Decimals = 37 },
		"other dec": func(a *types.Asset) { a.Decimals = 7 },
		"symbol":    func(a *types.Asset) { a.Symbol = "US\nDC" },
		"claim":     func(a *types.Asset) { a.Claims = []types.Claim{{Kind: "issuer", Statement: "x"}} },
		"long":      func(a *types.Asset) { a.Name = strings.Repeat("x", 257) },
	} {
		a := voucher("transfer/channel-1", "uusdc")
		change(&a)
		_, err := f.msg.SetAsset(f.ctx, &types.MsgSetAsset{Authority: gov, Asset: a})
		f.Error(err, name)
	}
	_, err := f.msg.SetAsset(f.ctx, &types.MsgSetAsset{Authority: exchange, Asset: bank("x/y", "X")})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)

	// A caller cannot choose the ID, version or height, and an old binding
	// goes on meaning the old description.
	a := voucher("transfer/channel-1", "uusdc")
	old, err := func() (types.AssetBinding, error) { b := a; b.Version = 1; return b.Bind() }()
	f.NoError(err)
	a.Id, a.Version, a.Height, a.Origin.MintAuthority = "mine", 7, 5, "noble1new"
	f.EqualValues(2, f.asset(a).Version)
	got, err := f.k.VerifyAsset(f.ctx, old, types.AssetKind_ASSET_KIND_BANK, a.Reference)
	f.NoError(err)
	f.Equal("noble1issuer", got.Origin.MintAuthority)
	f.EqualValues(1000, got.Height)
	f.roundTrip(t)
}

// MD3: four causes, four outcomes.
func TestMD3ValuationUnderStress(t *testing.T) {
	f := newFixture(t)
	luna := f.must(f.reference("luna", f.luna))
	xluna := f.must(f.receipt("xluna", f.xluna, luna))
	peg := f.reference("usdc", f.usdc)
	peg.MinValue, peg.MaxValue = sdkmath.NewInt(99_000_000), sdkmath.NewInt(101_000_000)
	usdc := f.must(peg)
	_, err := f.msg.SetSimulatedPool(f.ctx, &types.MsgSetSimulatedPool{Authority: gov, Pool: types.SimulatedPool{
		Id: "luna-usdc", BaseReserve: sdkmath.NewInt(1_000_000), QuoteReserve: sdkmath.NewInt(500_000), FeeBps: 30}})
	f.NoError(err)
	venue := f.must(types.Source{Id: "luna-quote", Base: f.luna, Quote: f.usdc,
		Input: &types.Source_Executable{Executable: &types.Executable{Provider: "simulated", Pool: "luna-usdc", MaxImpactBps: 100}}})

	f.held(luna, types.ReasonInputMissing)
	f.oracle.states["luna"] = oracle.PriceState_PRICE_STATE_UNINITIALIZED
	f.Equal(types.Status_STATUS_UNINITIALIZED, f.observe(luna).Status)
	f.price("luna", 50_000_000, 5)
	f.price("usdc", 100_000_000, 5)
	f.held(xluna, types.ReasonUninitialized)

	f.rate.err, f.rate.rate = nil, types.Rate{Value: sdkmath.NewInt(1_100_000), Decimals: 6, Height: 1000}
	o, err := f.k.RequireValue(f.ctx, xluna, 10)
	f.NoError(err)
	f.EqualValues(55_000_000, o.Value.Int64())
	f.Equal([]string{"feed:luna", "rate:liquidstaking/"}, o.Lineage)
	f.EqualValues(f.ctx.BlockTime().Unix()-5, o.ObservedAt)
	_, err = f.k.RequireValue(f.ctx, xluna, 4)
	f.Equal([]string{types.ReasonTooOldForCaller}, pledgeway.Reasons(err))

	// 1. The redemption rate changes: another value, still valid.
	f.rate.rate.Value = sdkmath.NewInt(900_000)
	f.EqualValues(45_000_000, f.observe(xluna).Value.Int64())
	f.Equal(types.Status_STATUS_VALID, f.observe(xluna).Status)
	// 2. The stablecoin loses its peg.
	f.price("usdc", 90_000_000, 5)
	f.held(usdc, types.ReasonOutOfBand)
	f.Equal(types.Status_STATUS_OUT_OF_BAND, f.observe(usdc).Status)
	// 3. The quote is too shallow for the size, and fine for a small one.
	small, err := f.k.Quote(f.ctx, venue, true, sdkmath.NewInt(1000))
	f.NoError(err)
	f.Equal(types.Status_STATUS_VALID, small.Status)
	f.True(small.Simulated)
	f.EqualValues(498, small.AmountOut.Int64())
	big, err := f.k.Quote(f.ctx, venue, true, sdkmath.NewInt(500_000))
	f.NoError(err)
	f.Equal(types.Status_STATUS_INSUFFICIENT_DEPTH, big.Status)
	_, err = f.k.RequireQuote(f.ctx, venue, true, sdkmath.NewInt(1000))
	f.Equal([]string{types.ReasonSimulated}, pledgeway.Reasons(err))
	_, err = f.k.Observe(f.ctx, venue)
	f.Error(err, "a quote is not a value")
	// 4. The reference goes stale, and what rests on it too. The last value
	// and its time stay visible.
	before := f.observe(luna)
	f.after(56)
	now := f.observe(luna)
	f.Equal(types.Status_STATUS_STALE, now.Status)
	f.Equal(before.Value, now.Value)
	f.Equal(before.ObservedAt, now.ObservedAt)
	f.held(xluna, types.ReasonInputUnderlying, types.ReasonStale)
	f.price("luna", 50_000_000, 0)
	f.ctx = f.ctx.WithBlockHeight(1011)
	f.held(xluna, types.ReasonStale)

	params := types.DefaultParams()
	params.AllowSimulated = true
	_, err = f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: params})
	f.NoError(err)
	_, err = f.k.RequireQuote(f.ctx, venue, true, sdkmath.NewInt(1000))
	f.NoError(err)
	f.roundTrip(t)
}

// MD3: a circle of receipts is refused, with work that the depth bounds.
func TestCircularReceipts(t *testing.T) {
	f := newFixture(t)
	f.rate.err, f.rate.rate = nil, types.Rate{Value: sdkmath.NewInt(2), Height: 1000}
	luna := f.must(f.reference("luna", f.luna))
	f.price("luna", 1000, 0)
	assets := []types.Ref{f.luna}
	for i := range 6 {
		assets = append(assets, f.asset(bank(fmt.Sprint("r/", i), "R")))
	}
	refs := []types.Ref{luna}
	for i := 1; i <= 4; i++ {
		refs = append(refs, f.must(f.receipt(fmt.Sprint("r", i), assets[i], refs[i-1])))
	}
	_, err := f.source(f.receipt("r5", assets[5], refs[4]))
	f.ErrorIs(err, pledgeway.ErrLimit)
	f.EqualValues(16_000, f.observe(refs[4]).Value.Int64())
	_, err = f.source(f.receipt("r1", assets[1], refs[2]))
	f.ErrorContains(err, "depend on itself")

	// Lowering the depth takes the value away and keeps the export loadable.
	params := types.DefaultParams()
	params.MaxDepth = 2
	_, err = f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: params})
	f.NoError(err)
	f.held(refs[4], types.ReasonInputUnderlying, types.ReasonTooDeep)
	f.roundTrip(t)

	// A genesis with a circle of exact versions does not load.
	g, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	for i, s := range g.Sources {
		if s.Id == "r1" {
			g.Sources[i].GetRedemption().Underlying = refs[4]
		}
	}
	next := empty(t)
	f.ErrorContains(next.k.InitGenesis(next.ctx, *g), "depend on itself")
}

// MD3: a closed session, a halt and an outage look different.
func TestSessionsAndHalts(t *testing.T) {
	f := newFixture(t)
	_, err := f.msg.SetCalendar(f.ctx, &types.MsgSetCalendar{Authority: gov, Calendar: types.Calendar{Id: "nyse", Authority: exchange,
		Sessions: []types.Session{{Opens: 9 * 3600, Closes: 16 * 3600}, {Opens: 33 * 3600, Closes: 40 * 3600}},
		Closures: []types.Closure{{From: monday + 24*hour, Until: monday + 48*hour}}}})
	f.NoError(err)
	s := f.reference("stock", f.luna)
	s.Calendar = &types.Ref{Id: "nyse", Version: 1}
	stock := f.must(s)
	f.price("stock", 100, 0)
	f.Equal(types.Status_STATUS_VALID, f.observe(stock).Status)

	_, err = f.msg.SetHalt(f.ctx, &types.MsgSetHalt{Signer: addr("trader"), Calendar: "nyse", Halted: true, Reason: "x"})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	_, err = f.msg.SetHalt(f.ctx, &types.MsgSetHalt{Signer: exchange, Calendar: "nyse", Halted: true, Reason: "news pending"})
	f.NoError(err)
	f.held(stock, types.ReasonHalted)
	f.roundTrip(t)
	res, err := f.msg.SetHalt(f.ctx, &types.MsgSetHalt{Signer: exchange, Calendar: "nyse", Halted: false, Reason: "resumed"})
	f.NoError(err)
	f.EqualValues(2, res.Revision)

	f.after(61)
	f.Equal(types.Status_STATUS_STALE, f.observe(stock).Status, "an outage while the market is open")
	observed := f.observe(stock).ObservedAt
	f.after(4*hour - 61)
	closed := f.observe(stock)
	f.Equal(types.Status_STATUS_SESSION_CLOSED, closed.Status, "16:00 is closed")
	f.Equal([]string{types.ReasonSessionClosed, types.ReasonStale}, closed.Reasons)
	f.Equal(observed, closed.ObservedAt, "closing does not refresh the last trade")
	f.after(18 * hour)
	f.price("stock", 100, 0)
	f.Equal(types.Status_STATUS_SESSION_CLOSED, f.observe(stock).Status, "a holiday")
	f.after(5 * 24 * hour)
	f.price("stock", 100, 0)
	f.Equal(types.Status_STATUS_SESSION_CLOSED, f.observe(stock).Status)
	f.after(24 * hour)
	f.price("stock", 100, 0)
	f.Equal(types.Status_STATUS_VALID, f.observe(stock).Status, "the next Monday")
}

func TestDivergenceAndLineage(t *testing.T) {
	f := newFixture(t)
	second := f.reference("luna-b", f.luna)
	second.Lineage = []string{"binance"}
	b := f.must(second)
	s := f.reference("luna-a", f.luna)
	s.Compare, s.MaxDivergenceBps, s.Lineage = &b, 100, []string{"binance", "coinbase"}
	a := f.must(s)
	f.price("luna-a", 10_100, 0)
	f.held(a, types.ReasonComparisonUnusable)
	f.price("luna-b", 10_000, 0)
	o := f.observe(a)
	f.Equal(types.Status_STATUS_VALID, o.Status)
	f.Equal([]string{"binance"}, o.SharedLineage)
	_, err := f.k.RequireValue(f.ctx, a, 0)
	f.NoError(err)

	// A second opinion that is on trial cannot confirm anything, whether its
	// feed or its source is.
	p := f.oracle.prices["luna-b"]
	p.Shadow = true
	f.oracle.prices["luna-b"] = p
	f.held(a, types.ReasonShadow)
	f.price("luna-b", 10_000, 0)
	trial := second
	trial.Id, trial.Shadow = "luna-trial", true
	trialRef := f.must(trial)
	on := s
	on.Id, on.Compare = "luna-on-trial", &trialRef
	f.held(f.must(on), types.ReasonShadow)

	f.price("luna-a", 10_101, 0)
	f.held(a, types.ReasonDivergent)
	f.price("luna-a", 9_899, 0)
	f.held(a, types.ReasonDivergent)

	s.Compare = &a
	s.Id = "luna-c"
	_, err = f.source(s)
	f.Error(err, "a comparison has no comparison")
}

// A new feed or source version is never used by whoever pinned the old one.
func TestVersionsAndShadows(t *testing.T) {
	f := newFixture(t)
	v1 := f.must(f.reference("luna", f.luna))
	f.price("luna", 100, 0)
	next := f.reference("luna", f.luna)
	next.GetReference().FeedVersion, next.Shadow = 2, true
	v2 := f.must(next)
	f.EqualValues(2, v2.Version)
	_, err := f.k.RequireValue(f.ctx, v1, 0)
	f.NoError(err)
	f.held(v2, types.ReasonInputVersion, types.ReasonShadow)

	p := f.oracle.prices["luna"]
	p.Version, p.Value = 2, sdkmath.NewInt(7)
	f.oracle.prices["luna"] = p
	f.held(v1, types.ReasonInputVersion)
	f.True(f.observe(v1).Value.IsZero())
	f.EqualValues(7, f.observe(v2).Value.Int64())
	f.held(v2, types.ReasonShadow)
	p.Simulated = true
	f.oracle.prices["luna"] = p
	f.held(v2, types.ReasonShadow, types.ReasonSimulated)
	_, err = f.k.RequireValue(f.ctx, types.Ref{Id: "luna"}, 0)
	f.ErrorContains(err, "pins its version")
	_, err = f.msg.RetireSource(f.ctx, &types.MsgRetireSource{Authority: gov, Source: v1})
	f.NoError(err)
	f.Contains(f.observe(v1).Reasons, types.ReasonRetired)
	_, err = f.source(f.receipt("xluna", f.xluna, v1))
	f.ErrorIs(err, pledgeway.ErrState)
	f.roundTrip(t)
}

// ReferencePrice is what modules that know only denoms get.
func TestPinnedReferencePrice(t *testing.T) {
	f := newFixture(t)
	s := f.reference("luna", f.luna)
	s.Quote = f.usdc
	luna := f.must(s)
	usdc := types.VoucherDenom("transfer/channel-1", "uusdc")
	_, err := f.k.ReferencePrice(f.ctx, "uluna", usdc)
	f.ErrorIs(err, pledgeway.ErrNotFound)
	pin := func(base, quote string, ref types.Ref) error {
		_, err := f.msg.SetPin(f.ctx, &types.MsgSetPin{Authority: gov, Pin: types.Pin{BaseDenom: base, QuoteDenom: quote, Source: ref}})
		return err
	}
	f.Error(pin(usdc, "uluna", luna), "the direction counts")
	f.Error(pin("uother", usdc, luna))
	f.NoError(pin("uluna", usdc, luna))
	_, err = f.k.ReferencePrice(f.ctx, "uluna", usdc)
	f.ErrorIs(err, pledgeway.ErrHeld)
	f.price("luna", 50_000_000, 3)
	p, err := f.k.ReferencePrice(f.ctx, "uluna", usdc)
	f.NoError(err)
	f.EqualValues(50_000_000, p.Mantissa.Int64())
	f.EqualValues(8, p.Scale)
	f.EqualValues(f.ctx.BlockTime().Unix()-3, p.ObservedUnixTime)
	_, err = f.msg.RetireSource(f.ctx, &types.MsgRetireSource{Authority: gov, Source: luna})
	f.ErrorIs(err, pledgeway.ErrState)
	f.roundTrip(t)
	f.NoError(pin("uluna", usdc, types.Ref{}))
	_, err = f.k.ReferencePrice(f.ctx, "uluna", usdc)
	f.ErrorIs(err, pledgeway.ErrNotFound)
}

// Prices between smallest units, checked against exact fractions.
func TestPerBaseUnit(t *testing.T) {
	r := rand.New(rand.NewSource(4))
	for range 3000 {
		value, decimals, base, quote := 1+r.Int63n(1<<40), uint32(r.Intn(19)), uint32(r.Intn(19)), uint32(r.Intn(19))
		mantissa, scale, ok := types.PerBaseUnit(sdkmath.NewInt(value), decimals, base, quote)
		require.True(t, ok)
		pow := func(n uint32) *big.Int { return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil) }
		want := new(big.Rat).SetFrac(new(big.Int).Mul(big.NewInt(value), pow(quote)), new(big.Int).Mul(pow(decimals), pow(base)))
		require.Zero(t, want.Cmp(new(big.Rat).SetFrac(mantissa.BigInt(), pow(scale))))
	}
	_, _, ok := types.PerBaseUnit(types.MaxAmount, 0, 0, 1)
	require.False(t, ok)
}

// Whatever the inputs are, money moves only by a valid value.
func TestRandomInputsFailClosed(t *testing.T) {
	f := newFixture(t)
	r := rand.New(rand.NewSource(8))
	b := f.must(f.reference("b", f.luna))
	s := f.reference("a", f.luna)
	s.Compare, s.MaxDivergenceBps, s.MinValue, s.MaxValue = &b, 500, sdkmath.NewInt(900), sdkmath.NewInt(1100)
	a := f.must(s)
	x := f.must(f.receipt("x", f.xluna, a))
	f.rate.err = nil
	valid := 0
	for range 4000 {
		for _, feed := range []string{"a", "b"} {
			f.price(feed, 850+r.Int63n(300), r.Int63n(80))
			p := f.oracle.prices[feed]
			p.Version, p.Simulated = uint64(1+r.Intn(8)/7), r.Intn(8) == 0
			f.oracle.prices[feed] = p
			f.oracle.states[feed] = oracle.PriceState(1 + r.Intn(3))
			if r.Intn(2) == 0 {
				f.oracle.states[feed] = oracle.PriceState_PRICE_STATE_FRESH
			}
		}
		f.rate.rate = types.Rate{Value: sdkmath.NewInt(r.Int63n(50)), Decimals: 1, Height: 985 + r.Int63n(18)}
		usable := func(feed string) bool {
			p := f.oracle.prices[feed]
			return f.oracle.states[feed] == oracle.PriceState_PRICE_STATE_FRESH && p.Version == 1 && !p.Simulated && f.ctx.BlockTime().Unix()-p.ObservedAt <= 60
		}
		pa, pb := f.oracle.prices["a"].Value.Int64(), f.oracle.prices["b"].Value.Int64()
		diff := max(pa-pb, pb-pa)
		want := usable("a") && usable("b") && pa >= 900 && pa <= 1100 && diff*10_000 <= pb*500
		o, err := f.k.RequireValue(f.ctx, a, 0)
		f.Equal(want, err == nil)
		if want {
			f.EqualValues(pa, o.Value.Int64())
		}
		rate := f.rate.rate
		want = want && rate.Value.IsPositive() && rate.Height >= 990 && rate.Height <= 1000
		o, err = f.k.RequireValue(f.ctx, x, 0)
		f.Equal(want, err == nil)
		if want {
			valid++
			f.EqualValues(pa*rate.Value.Int64()/10, o.Value.Int64())
		}
	}
	f.Positive(valid)
}

func TestGenesisRefusesInconsistentState(t *testing.T) {
	f := newFixture(t)
	luna := f.must(f.reference("luna", f.luna))
	f.must(f.receipt("xluna", f.xluna, luna))
	for name, change := range map[string]func(*types.GenesisState){
		"asset ID":       func(g *types.GenesisState) { g.Assets[0].Reference = "uother" },
		"missing asset":  func(g *types.GenesisState) { g.Assets = g.Assets[1:]; g.Assets = g.Assets[1:] },
		"asset version":  func(g *types.GenesisState) { g.Assets[0].Version = 2 },
		"source version": func(g *types.GenesisState) { g.Sources[0].Version = 2 },
		"order":          func(g *types.GenesisState) { g.Sources[0], g.Sources[1] = g.Sources[1], g.Sources[0] },
		"provider":       func(g *types.GenesisState) { g.Sources[1].GetRedemption().Provider = "none" },
		"no input":       func(g *types.GenesisState) { g.Sources[0].Input = nil },
		"halt": func(g *types.GenesisState) {
			g.Halts = []types.Halt{{Calendar: "x", Revision: 1, Reason: "r", Signer: gov}}
		},
		"pin": func(g *types.GenesisState) {
			g.Pins = []types.Pin{{BaseDenom: "uluna", QuoteDenom: "uusd", Source: luna}}
		},
		"params": func(g *types.GenesisState) { g.Params.MaxDepth = 9 },
	} {
		g, err := f.k.ExportGenesis(f.ctx)
		f.NoError(err)
		change(g)
		next := empty(t)
		f.Error(next.k.InitGenesis(next.ctx, *g), name)
	}
}
