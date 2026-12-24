package keeper_test

import (
	"math/rand"
	"sort"
	"testing"

	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/priceoracle/keeper"
	"github.com/terra-money/core/v2/x/priceoracle/types"
	"github.com/terra-money/core/v2/x/voteext/observe"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
	"github.com/terra-money/core/v2/x/voteext/voteexttest"
)

func feed(id string) types.Feed {
	return types.Feed{
		Id: id, Version: 1, Base: id, Quote: "USD", Decimals: 0, MinValue: sdkmath.NewInt(1), MaxValue: sdkmath.NewInt(1_000_000),
		MaxAgeSeconds: 60, MaxAheadSeconds: 5, StaleAfterBlocks: 4, StaleAfterSeconds: 30, ActivationHeight: 1, Source: "test", Simulated: true,
	}
}

func network(t *testing.T, powers []int64, feeds ...types.Feed) *voteexttest.Network {
	return voteexttest.NewNetwork(t, voteexttest.Config{
		Powers: powers, EnableHeight: 1, Prices: &types.GenesisState{Params: types.DefaultParams(), Feeds: feeds},
	})
}

// see gives a validator one price, observed at the time of a height.
func see(v *voteexttest.Validator, id, price string, height int64) {
	v.Observed.Observations.Quotes = []observe.Quote{{
		Source: "test", Base: id, Quote: "USD", Price: price, ObservedAt: voteexttest.Time(height).Unix(), Simulated: true,
	}}
}

func price(t *testing.T, n *voteexttest.Network, id string) (types.Price, types.PriceState) {
	a := n.Validators[0].App
	p, state, err := a.Prices.Price(a.Committed(t).WithBlockTime(voteexttest.Time(n.Height)), id)
	require.NoError(t, err)
	return p, state
}

func TestMedianOfFourValidators(t *testing.T) {
	n := network(t, []int64{10, 10, 10, 10}, feed("LUNA"))
	// The fourth is silent, and the three others differ.
	for i, p := range []string{"99", "100", "101"} {
		see(n.Validators[i], "LUNA", p, 1)
	}
	n.Next()
	n.Next()
	p, state := price(t, n, "LUNA")
	require.Equal(t, types.PriceState_PRICE_STATE_FRESH, state)
	require.Equal(t, "100", p.Value.String())
	require.Equal(t, []int64{1, 2, 30, 40, voteexttest.Time(1).Unix()}, []int64{p.SignedHeight, p.AppliedHeight, p.Power, p.TotalPower, p.ObservedAt})
	require.True(t, p.Simulated)

	// Two of four are not enough. The price keeps its value, height and age.
	n.Validators[2].Observed.Observations = observe.Observations{}
	see(n.Validators[0], "LUNA", "500", 2)
	see(n.Validators[1], "LUNA", "500", 2)
	n.Next()
	n.Next()
	n.Next()
	after, state := price(t, n, "LUNA")
	require.EqualValues(t, 3, after.AppliedHeight, "the reports of height 2 still had three")
	require.Equal(t, types.PriceState_PRICE_STATE_FRESH, state)
	n.Next()
	n.Next()
	last, state := price(t, n, "LUNA")
	require.Equal(t, after, last)
	require.Equal(t, types.PriceState_PRICE_STATE_STALE, state)
	n.Replay()
}

// One validator lies, one is silent and one replays, and the honest four still
// set the price, wherever the liar aims.
func TestLiarSilentReplay(t *testing.T) {
	for _, lie := range []string{"1", "999999", "1000001", "0", "bad"} {
		n := network(t, []int64{10, 10, 10, 10, 10, 10, 10}, feed("LUNA"))
		liar, silent, replayer := n.Validators[0], n.Validators[1], n.Validators[2]
		silent.Absent = true
		var captured []byte
		replayer.Forge = func(_ int64, honest []byte) []byte {
			if captured == nil {
				captured = honest
			}
			return captured
		}
		for h := int64(1); h <= 6; h++ {
			for _, v := range n.Validators[2:] {
				see(v, "LUNA", "100", h)
			}
			see(liar, "LUNA", lie, h)
			n.Next()
		}
		p, state := price(t, n, "LUNA")
		require.Equal(t, "100", p.Value.String(), "lie %s", lie)
		if lie == "1" || lie == "999999" {
			require.Equal(t, types.PriceState_PRICE_STATE_FRESH, state)
			require.EqualValues(t, 50, p.Power)
			require.EqualValues(t, 6, p.AppliedHeight)
		} else {
			// Without a usable report of the liar only four of seven are left,
			// so the price stays at the height before the replays began.
			require.Equal(t, types.PriceState_PRICE_STATE_STALE, state)
			require.EqualValues(t, 2, p.AppliedHeight)
		}
		require.EqualValues(t, 1, n.Tally().Last.Malformed)
		n.Replay()
	}
}

func TestQuorumBoundary(t *testing.T) {
	for reporters, accepted := range map[int]bool{4: false, 5: true} {
		n := network(t, []int64{10, 10, 10, 10, 10, 10, 10}, feed("LUNA"))
		for _, v := range n.Validators[:reporters] {
			see(v, "LUNA", "100", 1)
		}
		n.Next()
		n.Next()
		_, state := price(t, n, "LUNA")
		require.Equal(t, accepted, state == types.PriceState_PRICE_STATE_FRESH, "%d of 7", reporters)
	}
	// Exactly two thirds is not enough.
	n := network(t, []int64{10, 10, 10}, feed("LUNA"))
	see(n.Validators[0], "LUNA", "100", 1)
	see(n.Validators[1], "LUNA", "100", 1)
	n.Next()
	n.Next()
	_, state := price(t, n, "LUNA")
	require.Equal(t, types.PriceState_PRICE_STATE_UNINITIALIZED, state)
}

// Fixture data must not reach a feed that is taken for real.
func TestFixtureQuoteOnRealFeed(t *testing.T) {
	f := feed("LUNA")
	f.Simulated = false
	n := network(t, []int64{10, 10, 10, 10}, f)
	for _, v := range n.Validators {
		see(v, "LUNA", "100", 1)
	}
	n.Next()
	n.Next()
	require.EqualValues(t, 4, n.Tally().Last.Empty)
}

func TestOldObservationsExpire(t *testing.T) {
	n := network(t, []int64{10, 10, 10, 10}, feed("LUNA"))
	for _, v := range n.Validators {
		see(v, "LUNA", "100", 1)
	}
	for range 5 {
		n.Next()
	}
	p, state := price(t, n, "LUNA")
	require.EqualValues(t, 5, p.AppliedHeight, "the publisher repeats a price that is still young")
	require.Equal(t, types.PriceState_PRICE_STATE_FRESH, state)
	n.Next()
	n.Next()
	_, state = price(t, n, "LUNA")
	require.Equal(t, types.PriceState_PRICE_STATE_STALE, state, "a new height does not make an old price young")
	for range 10 {
		n.Next()
	}
	p, _ = price(t, n, "LUNA")
	// Signed at 12 the price is 55 seconds old, and the block that applies it
	// is 60 seconds after it, which is the limit.
	require.EqualValues(t, 12, p.AppliedHeight)
}

func TestFeedChange(t *testing.T) {
	n := network(t, []int64{10, 10, 10, 10}, feed("LUNA"))
	a := n.Validators[0].App
	for h := int64(1); h <= 2; h++ {
		for _, v := range n.Validators {
			see(v, "LUNA", "100", h)
		}
		n.Next()
	}
	set := func(authority string, change func(*types.Feed)) *abci.ExecTxResult {
		for _, v := range n.Validators {
			see(v, "LUNA", "100", n.Height+1)
		}
		f := feed("LUNA")
		f.Version = 2
		change(&f)
		res := n.Next(a.Tx(t, &types.MsgSetFeed{Authority: authority, Feed: f}))
		return res.TxResults[len(res.TxResults)-1]
	}
	require.NotZero(t, set("terra1qqqsyqcyq5rqwzqfpg9scrgwpugpzysnrk363e", func(*types.Feed) {}).Code)
	require.NotZero(t, set(voteexttest.Authority, func(f *types.Feed) { f.Version = 3 }).Code)
	require.NotZero(t, set(voteexttest.Authority, func(f *types.Feed) { f.MinValue = sdkmath.ZeroInt() }).Code)
	_, state := price(t, n, "LUNA")
	require.Equal(t, types.PriceState_PRICE_STATE_FRESH, state)

	// The reports of this height were signed for version 1 and do not count.
	raise := func(f *types.Feed) { f.Decimals = 2 }
	res := set(voteexttest.Authority, raise)
	require.Zero(t, res.Code, res.Log)
	_, state = price(t, n, "LUNA")
	require.Equal(t, types.PriceState_PRICE_STATE_UNINITIALIZED, state)
	require.Zero(t, set(voteexttest.Authority, raise).Code, "an exact repeat has no effect")
	n.Next()
	p, state := price(t, n, "LUNA")
	require.Equal(t, types.PriceState_PRICE_STATE_FRESH, state)
	require.Equal(t, "10000", p.Value.String())
	require.EqualValues(t, 2, p.Version)
	n.Replay()
}

func TestHistoryAndGenesis(t *testing.T) {
	n := voteexttest.NewNetwork(t, voteexttest.Config{
		Powers: []int64{10, 10, 10, 10}, EnableHeight: 1,
		Prices: &types.GenesisState{Params: types.Params{HistoryBlocks: 5, MaxPageSize: 3}, Feeds: []types.Feed{feed("LUNA"), feed("OSMO")}},
	})
	for h := int64(1); h <= 12; h++ {
		for i, v := range n.Validators {
			see(v, "LUNA", sdkmath.NewInt(100*h+int64(i)).String(), h)
		}
		n.Next()
	}
	a := n.Validators[0].App
	ctx := a.Committed(t).WithBlockTime(voteexttest.Time(12))
	q := keeper.NewQueryServerImpl(a.Prices)
	page, err := q.History(ctx, &types.QueryHistoryRequest{Feed: "LUNA", Pagination: &query.PageRequest{Limit: 1000}})
	require.NoError(t, err)
	require.Len(t, page.Prices, 3)
	require.EqualValues(t, 7, page.Prices[0].AppliedHeight, "older prices are gone")
	page, err = q.History(ctx, &types.QueryHistoryRequest{Feed: "LUNA", Pagination: &query.PageRequest{Key: page.Pagination.NextKey}})
	require.NoError(t, err)
	require.Len(t, page.Prices, 3)
	require.Nil(t, page.Pagination.NextKey)
	_, err = q.History(ctx, &types.QueryHistoryRequest{Feed: "LUNA", Pagination: &query.PageRequest{Offset: 1}})
	require.Error(t, err)
	_, err = q.History(ctx, &types.QueryHistoryRequest{Feed: "none"})
	require.Error(t, err)

	past, err := q.GetPrice(ctx, &types.QueryGetPriceRequest{Feed: "LUNA", Height: 9})
	require.NoError(t, err)
	require.Equal(t, "801", past.Price.Value.String())
	require.EqualValues(t, 0, past.AgeBlocks)
	now, err := q.GetPrice(ctx, &types.QueryGetPriceRequest{Feed: "LUNA"})
	require.NoError(t, err)
	require.EqualValues(t, 5, now.AgeSeconds)
	none, err := q.GetPrice(ctx, &types.QueryGetPriceRequest{Feed: "OSMO"})
	require.NoError(t, err)
	require.Nil(t, none.Price)
	for _, h := range []int64{-1, 13, 6} {
		_, err = q.GetPrice(ctx, &types.QueryGetPriceRequest{Feed: "LUNA", Height: h})
		require.Error(t, err)
	}

	g, err := a.Prices.ExportGenesis(ctx)
	require.NoError(t, err)
	require.NoError(t, g.Validate())
	empty := network(t, []int64{1})
	empty.Next()
	other := empty.Validators[0].App
	fresh := other.Committed(t).WithBlockHeight(12).WithBlockTime(voteexttest.Time(12))
	require.NoError(t, other.Prices.InitGenesis(fresh, *g))
	again, err := other.Prices.ExportGenesis(fresh)
	require.NoError(t, err)
	require.Equal(t, g, again)
	require.ErrorIs(t, other.Prices.InitGenesis(fresh.WithBlockHeight(11), *g), pledgeway.ErrState)
	for name, change := range map[string]func(*types.GenesisState){
		"no feed":      func(g *types.GenesisState) { g.Feeds = g.Feeds[1:] },
		"feed twice":   func(g *types.GenesisState) { g.Feeds[1] = g.Feeds[0] },
		"price twice":  func(g *types.GenesisState) { g.Prices[1] = g.Prices[0] },
		"value":        func(g *types.GenesisState) { g.Prices[0].Value = sdkmath.ZeroInt() },
		"power":        func(g *types.GenesisState) { g.Prices[0].Power = 41 },
		"heights":      func(g *types.GenesisState) { g.Prices[0].SignedHeight-- },
		"version":      func(g *types.GenesisState) { g.Prices[0].Version = 2 },
		"other units":  func(g *types.GenesisState) { g.Prices[0].Decimals = 3 },
		"no page size": func(g *types.GenesisState) { g.Params.MaxPageSize = 0 },
	} {
		bad := *g
		bad.Feeds, bad.Prices = append([]types.Feed{}, g.Feeds...), append([]types.Price{}, g.Prices...)
		change(&bad)
		require.Error(t, bad.Validate(), name)
	}
}

// For random powers and reports the price is one that was reported, half of
// the reporting power is on each side, and one third of the power that lies
// cannot move it outside the honest reports.
func TestRandomReports(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	for range 40 {
		powers := make([]int64, 4+r.Intn(5))
		total := int64(0)
		for i := range powers {
			powers[i] = 1 + r.Int63n(100)
			total += powers[i]
		}
		n := network(t, powers, feed("LUNA"))
		type sent struct{ value, power int64 }
		var reports []sent
		power, lying := int64(0), int64(0)
		low, high := int64(1<<62), int64(0)
		for i, v := range n.Validators {
			value := 1000 + r.Int63n(100)
			switch lie := r.Intn(4) == 0 && (lying+powers[i])*3 < total; {
			case lie:
				lying += powers[i]
				value = []int64{1, 999_999}[r.Intn(2)]
			case r.Intn(8) == 0:
				continue
			default:
				low, high = min(low, value), max(high, value)
			}
			see(v, "LUNA", sdkmath.NewInt(value).String(), 1)
			reports = append(reports, sent{value, powers[i]})
			power += powers[i]
		}
		n.Next()
		n.Next()
		p, state := price(t, n, "LUNA")
		if power*3 <= total*2 {
			require.Equal(t, types.PriceState_PRICE_STATE_UNINITIALIZED, state)
			continue
		}
		require.Equal(t, types.PriceState_PRICE_STATE_FRESH, state)
		require.Equal(t, power, p.Power)
		sort.Slice(reports, func(i, j int) bool { return reports[i].value < reports[j].value })
		below, upTo := int64(0), int64(0)
		for _, s := range reports {
			if s.value < p.Value.Int64() {
				below += s.power
			}
			if s.value <= p.Value.Int64() {
				upTo += s.power
			}
		}
		require.Less(t, below*2, power)
		require.GreaterOrEqual(t, upTo*2, power)
		if lying*2 < power {
			require.GreaterOrEqual(t, p.Value.Int64(), low)
			require.LessOrEqual(t, p.Value.Int64(), high)
		}
	}
}

// Reports that a validator crafts by hand are checked by every node.
func TestCraftedReports(t *testing.T) {
	report := func(change func(*types.Report)) []byte {
		r := types.Report{Feed: "LUNA", Version: 1, Value: sdkmath.NewInt(7), ObservedAt: voteexttest.Time(1).Unix()}
		change(&r)
		b, err := (&types.PriceSlot{Reports: []types.Report{r}}).Marshal()
		require.NoError(t, err)
		return b
	}
	for name, data := range map[string][]byte{
		"valid":          report(func(*types.Report) {}),
		"other feed":     report(func(r *types.Report) { r.Feed = "OSMO" }),
		"other version":  report(func(r *types.Report) { r.Version = 2 }),
		"above bounds":   report(func(r *types.Report) { r.Value = sdkmath.NewInt(1_000_001) }),
		"negative":       report(func(r *types.Report) { r.Value = sdkmath.NewInt(-5) }),
		"from tomorrow":  report(func(r *types.Report) { r.ObservedAt += 86400 }),
		"from yesterday": report(func(r *types.Report) { r.ObservedAt -= 86400 }),
		"garbage":        []byte("garbage"),
	} {
		n := network(t, []int64{10, 10, 10}, feed("LUNA"))
		for _, v := range n.Validators {
			v.Forge = func(h int64, _ []byte) []byte {
				b, err := (&voteext.Envelope{Version: 1, Height: h, Slots: []voteext.SlotData{{Slot: voteext.SlotPrices, Version: 1, Data: data}}}).Marshal()
				require.NoError(t, err)
				return b
			}
		}
		n.Next()
		n.Next()
		_, state := price(t, n, "LUNA")
		require.Equal(t, name == "valid", state == types.PriceState_PRICE_STATE_FRESH, name)
	}
}
