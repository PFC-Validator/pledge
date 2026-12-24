package pledgeway_test

import (
	"fmt"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	marketdatakeeper "github.com/terra-money/core/v2/x/marketdata/keeper"
	marketdata "github.com/terra-money/core/v2/x/marketdata/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	oracle "github.com/terra-money/core/v2/x/priceoracle/types"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
)

type eFeeds map[string]*struct {
	oracle.Price
	state oracle.PriceState
}

func (f eFeeds) Price(_ sdk.Context, feed string) (oracle.Price, oracle.PriceState, error) {
	p, ok := f[feed]
	if !ok {
		return oracle.Price{}, 0, pledgeway.ErrNotFound.Wrap(feed)
	}
	return p.Price, p.state, nil
}

type eRate struct{ now marketdata.Rate }

func (r *eRate) Rate(sdk.Context, string) (marketdata.Rate, error) { return r.now, nil }

// A receipt is priced by its redemption rate on a reference that has a
// second opinion. Whatever is wrong with any of the four inputs, or with two
// of them, nobody may move money by the receipt.
func TestEAnyBadInputHoldsTheValue(t *testing.T) {
	const now = int64(1_800_230_400 + 12*3600)
	gov := eAuthority()
	type world struct {
		feeds eFeeds
		rate  *eRate
		halt  bool
		ctx   sdk.Context
	}
	faults := map[string]func(*world){"no fault": func(*world) {}}
	for _, feed := range []string{"main", "second"} {
		for name, spoil := range map[string]func(w *world, feed string){
			"stale":         func(w *world, f string) { w.feeds[f].state = oracle.PriceState_PRICE_STATE_STALE },
			"uninitialized": func(w *world, f string) { w.feeds[f].state = oracle.PriceState_PRICE_STATE_UNINITIALIZED },
			"too old":       func(w *world, f string) { w.feeds[f].ObservedAt = now - 61 },
			"missing":       func(w *world, f string) { delete(w.feeds, f) },
			"other version": func(w *world, f string) { w.feeds[f].Version = 2 },
			"other pair":    func(w *world, f string) { w.feeds[f].Base = "other" },
			"zero":          func(w *world, f string) { w.feeds[f].Value = sdkmath.ZeroInt() },
			"apart":         func(w *world, f string) { w.feeds[f].Value = sdkmath.NewInt(102_000_000) },
			"shadow":        func(w *world, f string) { w.feeds[f].Shadow = true },
			"simulated":     func(w *world, f string) { w.feeds[f].Simulated = true },
		} {
			faults[feed+" "+name] = func(w *world) {
				if w.feeds[feed] != nil {
					spoil(w, feed)
				}
			}
		}
	}
	faults["rate old"] = func(w *world) { w.rate.now.Height = 989 }
	faults["rate from a later height"] = func(w *world) { w.rate.now.Height = 1001 }
	faults["rate zero"] = func(w *world) { w.rate.now.Value = sdkmath.ZeroInt() }
	faults["rate simulated"] = func(w *world) { w.rate.now.Simulated = true }
	faults["halted"] = func(w *world) { w.halt = true }
	faults["session closed"] = func(w *world) { w.ctx = w.ctx.WithBlockTime(time.Unix(now-6*3600, 0)) }

	usable := func(names ...string) error {
		keys := storetypes.NewKVStoreKeys(marketdata.StoreKey)
		w := &world{feeds: eFeeds{}, rate: &eRate{marketdata.Rate{Value: sdkmath.NewInt(11), Decimals: 1, Height: 995}}}
		w.ctx = testutil.DefaultContextWithKeys(keys, nil, nil).WithChainID("Pledgeway-1").WithBlockHeight(1000).WithBlockTime(time.Unix(now, 0))
		for _, f := range []string{"main", "second"} {
			w.feeds[f] = &struct {
				oracle.Price
				state oracle.PriceState
			}{oracle.Price{Feed: f, Version: 1, Value: sdkmath.NewInt(100_000_000), Decimals: 8, Base: f, Quote: "USD", SignedHeight: 998,
				AppliedHeight: 999, ObservedAt: now - 5, Power: 80, TotalPower: 100}, oracle.PriceState_PRICE_STATE_FRESH}
		}
		k := marketdatakeeper.NewKeeper(codec.NewProtoCodec(codectypes.NewInterfaceRegistry()), runtime.NewKVStoreService(keys[marketdata.StoreKey]),
			w.feeds, map[string]marketdata.RateProvider{"liquidstaking": w.rate}, nil, gov)
		require.NoError(t, k.InitGenesis(w.ctx, *marketdata.DefaultGenesis()))
		msg := marketdatakeeper.NewMsgServerImpl(k)
		asset := func(kind marketdata.AssetKind, reference string, decimals uint32) marketdata.Ref {
			a := marketdata.Asset{Kind: kind, Reference: reference, Symbol: reference, Decimals: decimals}
			if kind == marketdata.AssetKind_ASSET_KIND_BANK {
				a.ChainId = "Pledgeway-1"
			}
			res, err := msg.SetAsset(w.ctx, &marketdata.MsgSetAsset{Authority: gov, Asset: a})
			require.NoError(t, err)
			return marketdata.Ref{Id: res.Binding.Id, Version: res.Binding.Version}
		}
		luna, receipt := asset(marketdata.AssetKind_ASSET_KIND_BANK, "uluna", 6), asset(marketdata.AssetKind_ASSET_KIND_BANK, "ureceipt", 6)
		usd := asset(marketdata.AssetKind_ASSET_KIND_UNIT, "USD", 2)
		_, err := msg.SetCalendar(w.ctx, &marketdata.MsgSetCalendar{Authority: gov, Calendar: marketdata.Calendar{
			Id: "exchange", Authority: gov, Sessions: []marketdata.Session{{Opens: 9 * 3600, Closes: 17 * 3600}},
		}})
		require.NoError(t, err)
		source := func(s marketdata.Source) *marketdata.Ref {
			s.Quote, s.Decimals, s.MaxAgeSeconds, s.MinValue, s.MaxValue = usd, 8, 60, sdkmath.ZeroInt(), sdkmath.ZeroInt()
			res, err := msg.SetSource(w.ctx, &marketdata.MsgSetSource{Authority: gov, Source: s})
			require.NoError(t, err)
			return &marketdata.Ref{Id: s.Id, Version: res.Version}
		}
		reference := func(feed string) *marketdata.Source_Reference {
			return &marketdata.Source_Reference{Reference: &marketdata.Reference{Feed: feed, FeedVersion: 1, Base: feed, Quote: "USD"}}
		}
		second := source(marketdata.Source{Id: "second", Base: luna, Input: reference("second")})
		main := source(marketdata.Source{Id: "main", Base: luna, Input: reference("main"), Compare: second, MaxDivergenceBps: 100,
			Calendar: &marketdata.Ref{Id: "exchange", Version: 1}})
		top := source(marketdata.Source{Id: "receipt", Base: receipt, Input: &marketdata.Source_Redemption{Redemption: &marketdata.Redemption{
			Provider: "liquidstaking", MaxAgeBlocks: 10, Underlying: *main,
		}}})
		for _, name := range names {
			faults[name](w)
		}
		if w.halt {
			_, err := msg.SetHalt(w.ctx, &marketdata.MsgSetHalt{Signer: gov, Calendar: "exchange", Halted: true, Reason: "test"})
			require.NoError(t, err)
		}
		o, err := k.RequireValue(w.ctx, *top, 0)
		if err == nil {
			require.Equal(t, "110000000", o.Value.String(), fmt.Sprint(names))
		}
		return err
	}
	require.NoError(t, usable("no fault"))
	for a := range faults {
		if a == "no fault" {
			continue
		}
		if err := usable(a); err == nil {
			t.Errorf("usable though: %s", a)
			continue
		}
		for b := range faults {
			// Both feeds can move together, and that is not a fault.
			if a != b && !(a == "main apart" && b == "second apart" || a == "second apart" && b == "main apart") {
				if usable(a, b) == nil {
					t.Errorf("usable though: %s and %s", a, b)
				}
			}
		}
	}
}

// The registry inside the application: only governance writes to it, and the
// price that the vaults read is held whenever anything under it is not right.
func TestEPinnedPriceInTheApplication(t *testing.T) {
	c := New(t)
	gov, k := c.Gov(), func(c *Chain) *marketdatakeeper.Keeper { return c.App.Keepers.MarketDataKeeper }
	feed := oracle.Feed{
		Id: "luna-usd", Version: 1, Base: "LUNA", Quote: "USD", Decimals: 6, MinValue: sdkmath.OneInt(), MaxValue: sdkmath.NewInt(10_000_000),
		MaxAgeSeconds: 60, MaxAheadSeconds: 5, StaleAfterBlocks: 20, StaleAfterSeconds: 600, ActivationHeight: c.Height() + 3, Source: "test",
	}
	c.OK(&oracle.MsgSetFeed{Authority: gov, Feed: feed})
	bind := func(chain, denom string) marketdata.Ref {
		res := Must[marketdata.MsgSetAssetResponse](c, &marketdata.MsgSetAsset{Authority: gov, Asset: marketdata.Asset{
			ChainId: chain, Kind: marketdata.AssetKind_ASSET_KIND_BANK, Reference: denom, Symbol: denom, Decimals: 6,
		}})
		return marketdata.Ref{Id: res.Binding.Id, Version: res.Binding.Version}
	}
	luna, dollar, elsewhere := bind(ChainID, "uluna"), bind(ChainID, Denom), bind("Other-1", "uluna")
	c.OK(&marketdata.MsgSetCalendar{Authority: gov, Calendar: marketdata.Calendar{
		Id: "always", Authority: c.Actor("operator").String(), Sessions: []marketdata.Session{{Opens: 0, Closes: 7 * 86400}},
	}})
	source := marketdata.Source{
		Id: "luna", Base: luna, Quote: dollar, Decimals: 6, MaxAgeSeconds: 60, MinValue: sdkmath.ZeroInt(), MaxValue: sdkmath.ZeroInt(),
		Calendar: &marketdata.Ref{Id: "always", Version: 1},
		Input:    &marketdata.Source_Reference{Reference: &marketdata.Reference{Feed: "luna-usd", FeedVersion: 1, Base: "LUNA", Quote: "USD"}},
	}
	first := marketdata.Ref{Id: "luna", Version: 1}
	pin := marketdata.Pin{BaseDenom: "uluna", QuoteDenom: Denom, Source: first}
	foreign, shadow := source, source
	foreign.Id, foreign.Base = "foreign", elsewhere
	shadow.Id, shadow.Shadow = "shadow", true
	c.OK(&marketdata.MsgSetSource{Authority: gov, Source: source}, &marketdata.MsgSetSource{Authority: gov, Source: foreign},
		&marketdata.MsgSetSource{Authority: gov, Source: shadow}, &marketdata.MsgSetPin{Authority: gov, Pin: pin})

	who := c.Actor("mallory").String()
	for _, m := range []sdk.Msg{
		&marketdata.MsgSetAsset{Authority: who, Asset: marketdata.Asset{ChainId: ChainID, Kind: marketdata.AssetKind_ASSET_KIND_BANK, Reference: "ux", Symbol: "X"}},
		&marketdata.MsgSetSource{Authority: who, Source: source}, &marketdata.MsgRetireSource{Authority: who, Source: first},
		&marketdata.MsgSetCalendar{Authority: who, Calendar: marketdata.Calendar{Id: "always", Authority: who, Sessions: []marketdata.Session{{Closes: 60}}}},
		&marketdata.MsgSetPin{Authority: who, Pin: marketdata.Pin{BaseDenom: "uluna", QuoteDenom: Denom}},
		&marketdata.MsgSetHalt{Signer: who, Calendar: "always", Halted: true, Reason: "x"},
		&marketdata.MsgUpdateParams{Authority: who, Params: marketdata.DefaultGenesis().Params},
	} {
		c.Fails(m, pledgeway.ErrUnauthorized)
	}
	for _, id := range []string{"foreign", "shadow"} {
		c.Fails(&marketdata.MsgSetPin{Authority: gov, Pin: marketdata.Pin{BaseDenom: "uluna", QuoteDenom: Denom, Source: marketdata.Ref{Id: id, Version: 1}}}, nil)
	}
	c.Fails(&marketdata.MsgRetireSource{Authority: gov, Source: first}, pledgeway.ErrState, "it prices a pair")

	say := func(c *Chain, power int, version uint64, value int64) {
		data, err := (&oracle.PriceSlot{Reports: []oracle.Report{{Feed: "luna-usd", Version: version, Value: sdkmath.NewInt(value), ObservedAt: c.Unix()}}}).Marshal()
		require.NoError(c.t, err)
		votes := voteext.Votes{Height: c.Height() - 1, SignedTime: c.Unix(), TotalPower: 70}
		for i := range power / 10 {
			votes.Votes = append(votes.Votes, voteext.Vote{Validator: []byte{byte(i)}, Power: 10, Data: data})
		}
		require.NoError(c.t, c.App.Keepers.PriceOracleKeeper.Slot().Apply(c.Ctx, votes))
	}
	price := func(c *Chain) (string, error) {
		p, err := k(c).ReferencePrice(c.Ctx, "uluna", Denom)
		if err != nil {
			require.ErrorIs(c.t, err, pledgeway.ErrHeld)
			return "", err
		}
		return fmt.Sprint(p.Mantissa, "/", p.Scale), nil
	}
	held := func(c *Chain, why string) {
		c.t.Helper()
		got, err := price(c)
		require.Error(c.t, err, "%s: %s", why, got)
	}
	c.NextBlock(4)
	held(c, "nobody signed a price")
	say(c, 40, 1, 500_000)
	held(c, "four of seven signed it")
	say(c, 50, 1, 500_000)
	good, err := price(c)
	require.NoError(t, err)

	c.Fork(t, "an export has the same answer", func(t *testing.T, c *Chain) {
		d := c.Clone(ChainID)
		got, err := price(d)
		require.NoError(t, err)
		require.Equal(t, good, got)
	})
	c.Fork(t, "a halt", func(t *testing.T, c *Chain) {
		c.OK(&marketdata.MsgSetHalt{Signer: c.Actor("operator").String(), Calendar: "always", Halted: true, Reason: "x"})
		say(c, 70, 1, 500_000)
		held(c, "the market is halted")
		held(c.Clone(ChainID), "the halt is in the export")
		c.OK(&marketdata.MsgSetHalt{Signer: gov, Calendar: "always", Reason: "over"})
		_, err := price(c)
		require.NoError(t, err)
	})
	c.Fork(t, "time passes", func(t *testing.T, c *Chain) {
		c.SkipTime(2 * time.Minute)
		held(c, "the observation is two minutes old")
	})
	c.Fork(t, "the feed means something else now", func(t *testing.T, c *Chain) {
		next := feed
		next.Version, next.Decimals, next.ActivationHeight = 2, 4, c.Height()+3
		c.OK(&oracle.MsgSetFeed{Authority: gov, Feed: next})
		c.NextBlock(4)
		say(c, 70, 2, 5_000)
		held(c, "the pinned source reads version 1")
	})
	c.Fork(t, "a new source does not move the pin", func(t *testing.T, c *Chain) {
		next := source
		next.MinValue = sdkmath.NewInt(600_000)
		c.OK(&marketdata.MsgSetSource{Authority: gov, Source: next})
		got, err := price(c)
		require.NoError(t, err)
		require.Equal(t, good, got)
		c.OK(&marketdata.MsgSetPin{Authority: gov, Pin: marketdata.Pin{BaseDenom: "uluna", QuoteDenom: Denom, Source: marketdata.Ref{Id: "luna", Version: 2}}})
		held(c, "the new version has a lower limit")
	})
	c.Fork(t, "a transaction that fails leaves nothing", func(t *testing.T, c *Chain) {
		_, err := c.Tx(&marketdata.MsgSetPin{Authority: gov, Pin: marketdata.Pin{BaseDenom: "uluna", QuoteDenom: Denom}}, &marketdata.MsgRetireSource{Authority: gov, Source: marketdata.Ref{Id: "none", Version: 1}})
		require.Error(t, err)
		_, err = price(c)
		require.NoError(t, err)
	})
}
