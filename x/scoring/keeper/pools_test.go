package keeper_test

import (
	"context"
	"errors"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/alliancelp/testutil"
	lptypes "github.com/terra-money/core/v2/x/alliancelp/types"
	liquidity "github.com/terra-money/core/v2/x/liquidity/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/scoring/keeper"
	"github.com/terra-money/core/v2/x/scoring/types"
)

const poolA, poolB = "acme/a", "acme/b"

// eachPoolMetric has one card for every metric of a pool.
func (f *fixture) eachPoolMetric() {
	for name, m := range map[string]types.Metric{
		"depth": types.Metric_METRIC_DEPTH, "steadiness": types.Metric_METRIC_STEADINESS, "gap": types.Metric_METRIC_PRICE_GAP,
		"availability": types.Metric_METRIC_AVAILABILITY, "fees": types.Metric_METRIC_FEE_RETURN,
	} {
		c := one(liquid, m, "0", "1")
		if m == types.Metric_METRIC_DEPTH {
			c.Criteria[0].Target = dec("1000")
		}
		c.Id = name
		f.card(c)
	}
}

func many(p *types.Params) { p.PeriodBlocks, p.MaxScorecards = 200, 8 }

func TestPoolMetrics(t *testing.T) {
	f := newFixture(t, many)
	f.eachPoolMetric()
	// 100 whole AA at 2 dollars and 200 dollars: 400 dollars, of which the
	// book has a quarter.
	f.pools[poolA] = reading(100_000_000, 200_000_000, 1_000_000, 250_000)
	f.refused(nil, func() error {
		_, err := f.msg.SetPools(f.ctx, &types.MsgSetPools{Authority: gov, Pools: watched(types.Pool{Id: poolA}, types.Pool{Id: poolB})})
		return err
	})
	f.watch(types.Pool{Id: poolA})
	f.close()
	want := func(depth, steadiness, gap, availability, fees string) {
		t.Helper()
		for card, w := range map[string]string{"depth": depth, "steadiness": steadiness, "gap": gap, "availability": availability, "fees": fees} {
			require.Equal(t, w, f.value(card, poolA), card)
		}
	}
	const zero, whole = "0.000000000000000000", "1.000000000000000000"
	want("300.000000000000000000", whole, zero, whole, zero)
	require.Equal(t, uint32(3_000), f.scores("depth")[poolA].Score)

	// The pool earns ten percent on every share.
	f.pools[poolA] = reading(110_000_000, 220_000_000, 1_000_000, 250_000)
	f.close()
	require.Equal(t, "0.100000000000000000", f.value("fees", poolA))
	// It cannot be read any more. The rest says what it said.
	depth := f.value("depth", poolA)
	delete(f.pools, poolA)
	f.close()
	require.Equal(t, depth, f.value("depth", poolA))
	require.Less(t, f.scores("availability")[poolA].Score, uint32(7_000))
	// A stale price is the same to it.
	f.pools[poolA] = reading(110_000_000, 220_000_000, 1_000_000, 250_000)
	delete(f.prices, "aa")
	f.close()
	require.NotEmpty(t, f.scores("availability")[poolA].Refused)
	require.Zero(t, f.scores("depth")[poolA].Score)
	f.prices["aa"] = 2_000_000
	// Somebody trades the price away. The fair depth hardly moves, though the
	// sum of both sides would grow by a quarter.
	f.pools[poolA] = reading(55_000_000, 440_000_000, 1_000_000, 250_000)
	for range 3 {
		f.close()
	}
	want("330.000000000000000000", whole, whole, whole, zero)
	f.reimport()
}

// Liquidity that comes for a day makes a pool less steady.
func TestSteadiness(t *testing.T) {
	f := newFixture(t, many)
	f.eachPoolMetric()
	f.pools[poolA] = reading(100_000_000, 200_000_000, 1_000_000, 0)
	f.watch(types.Pool{Id: poolA})
	f.close()
	f.pools[poolA] = reading(900_000_000, 1_800_000_000, 9_000_000, 0)
	f.close()
	// The average of about 2000 is five times the lower day.
	s := f.scores("steadiness")[poolA].Score
	require.InDelta(t, 2_000, s, 300)
	// Nothing at all is a depth of zero and not a failure to read.
	f.pools[poolA] = reading(0, 0, 0, 0)
	f.close()
	require.Less(t, f.scores("steadiness")[poolA].Score, uint32(150))
	require.Equal(t, uint32(10_000), f.scores("availability")[poolA].Score)
}

// Liquidity that is there for one block, even one that somebody chose, does
// not count, for a sample is the worse of two readings.
func TestVisitingLiquidityDoesNotCount(t *testing.T) {
	f := newFixture(t, func(p *types.Params) { p.PeriodBlocks, p.SampleBlocks = 400, 4 })
	f.eachPoolMetric()
	poor, rich := reading(1_000_000, 2_000_000, 1_000_000, 0), reading(1_000_000_000, 2_000_000_000, 1_000_000_000, 0)
	f.pools[poolA] = poor
	f.watch(types.Pool{Id: poolA})
	for f.closed() == 0 {
		// The visitor knows the hash and comes for every first reading.
		cached, _ := f.ctx.CacheContext()
		live := f.ctx
		f.ctx = cached
		f.pools[poolA] = rich
		f.blocks(1)
		first := f.record(poolA).OpenHeight == f.ctx.BlockHeight()
		f.ctx = live
		if !first {
			f.pools[poolA] = poor
		}
		f.blocks(1)
		f.pools[poolA] = poor
	}
	require.Equal(t, "4.000000000000000000", f.value("depth", poolA))
	require.Greater(t, f.record(poolA).Samples, uint64(30))
}

func (f *fixture) record(pool string) types.PoolRecord {
	f.Helper()
	res, err := f.query.Pools(f.ctx, &types.QueryPoolsRequest{})
	require.NoError(f, err)
	for _, r := range res.Records {
		if r.Pool == pool {
			return r
		}
	}
	f.Fatalf("%s has no record", pool)
	return types.PoolRecord{}
}

// A pool is read once in sample_blocks on average, and two readings are one
// sample.
func TestSamplingRate(t *testing.T) {
	f := newFixture(t, func(p *types.Params) { p.PeriodBlocks, p.SampleBlocks = 100_000, 10 })
	f.pools[poolA] = reading(1, 1, 1, 0)
	f.watch(types.Pool{Id: poolA})
	f.blocks(20_000)
	require.InDelta(t, 1_000, f.record(poolA).Samples, 100)
}

// A pool that never answers costs its own gas and nothing else.
func TestAPoolThatHangs(t *testing.T) {
	f := newFixture(t, many)
	f.eachPoolMetric()
	f.pools[poolA], f.pools[poolB] = reading(1, 1, 1, 0), reading(100_000_000, 200_000_000, 1_000_000, 0)
	f.watch(types.Pool{Id: poolA}, types.Pool{Id: poolB})
	f.pools[poolA] = keeper.Reading{}
	f.close()
	require.Equal(t, uint32(0), f.scores("availability")[poolA].Score)
	require.Equal(t, uint32(10_000), f.scores("availability")[poolB].Score)
	require.Zero(t, f.scores("depth")[poolA].Score)
	require.Equal(t, "could not be read most of the time", f.scores("depth")[poolA].Refused)
	require.Empty(t, f.scores("depth")[poolB].Refused)
}

func TestReadingsThatAreRefused(t *testing.T) {
	good := func() keeper.Reading { return reading(100_000_000, 200_000_000, 1_000_000, 0) }
	for name, spoil := range map[string]func(*keeper.Reading){
		"unknown denom": func(r *keeper.Reading) { r.Reserves[1].Denom = "uxx" },
		"same denom":    func(r *keeper.Reading) { r.Reserves[1].Denom = "uaa" },
		"LP denom":      func(r *keeper.Reading) { r.LPDenom = "other" },
		"no amount":     func(r *keeper.Reading) { r.Reserves[0].Amount = sdkmath.Int{} },
		"negative":      func(r *keeper.Reading) { r.Reserves[0].Amount = sdkmath.NewInt(-1) },
		"impossible":    func(r *keeper.Reading) { r.Shares = sdkmath.NewIntWithDecimal(1, 60) },
		"too much worth": func(r *keeper.Reading) {
			r.Reserves[0].Amount, r.Reserves[1].Amount = sdkmath.NewIntWithDecimal(3, 38), sdkmath.NewIntWithDecimal(3, 38)
		},
		"managed": func(r *keeper.Reading) { r.Managed = sdkmath.NewInt(1_000_001) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, many)
			f.eachPoolMetric()
			f.pools[poolA] = good()
			f.watch(types.Pool{Id: poolA})
			r := good()
			spoil(&r)
			f.pools[poolA] = r
			f.close()
			require.Equal(t, "0.000000000000000000", f.value("availability", poolA))
		})
	}
}

// Pools that stay keep their history. A change of what values mean does not
// mix old numbers with new ones.
func TestChangingTheWatchedPools(t *testing.T) {
	f := newFixture(t, many)
	c := two()
	c.Id, c.Kind = "rated", liquid
	c.Criteria[0].Metric = types.Metric_METRIC_AVAILABILITY
	f.card(c)
	f.pools[poolA], f.pools[poolB] = reading(100_000_000, 200_000_000, 1_000_000, 0), reading(100_000_000, 200_000_000, 1_000_000, 0)
	f.watch(types.Pool{Id: poolA})
	f.close()
	rate := func(pool string) {
		_, err := f.msg.Rate(f.ctx, &types.MsgRate{Signer: gov, Scorecard: "rated", Subject: pool, Rating: 5, Evidence: "x", Blocks: 10_000})
		require.NoError(t, err)
	}
	rate(poolA)
	n := f.record(poolA).Samples
	require.NotZero(t, n)
	f.watch(types.Pool{Id: poolA}, types.Pool{Id: poolB})
	require.Equal(t, n, f.record(poolA).Samples)
	rate(poolB)
	// Another pool under the same name starts from nothing, without the rating.
	set := watched(types.Pool{Id: poolA, LpDenom: "lpa"}, types.Pool{Id: poolB})
	r := f.pools[poolA]
	r.LPDenom = "lpa"
	f.pools[poolA] = r
	_, err := f.msg.SetPools(f.ctx, &types.MsgSetPools{Authority: gov, Pools: set})
	require.NoError(t, err)
	require.Zero(t, f.record(poolA).Samples)
	ratings, err := f.query.Ratings(f.ctx, &types.QueryRatingsRequest{Scorecard: "rated"})
	require.NoError(t, err)
	require.Len(t, ratings.Ratings, 1)
	f.close()
	require.NotZero(t, f.record(poolB).Samples)
	// So does everything when a price changes.
	set.Assets = append([]liquidity.Asset(nil), set.Assets...)
	set.Assets[0].Exponent = 5
	_, err = f.msg.SetPools(f.ctx, &types.MsgSetPools{Authority: gov, Pools: set})
	require.NoError(t, err)
	require.Zero(t, f.record(poolB).Samples)
	f.close()
	require.Len(t, f.scores("rated"), 2)
	_, err = f.msg.SetPools(f.ctx, &types.MsgSetPools{Authority: gov})
	require.NoError(t, err)
	f.close()
	res, err := f.query.Scores(f.ctx, &types.QueryScoresRequest{Scorecard: "rated"})
	require.NoError(t, err)
	require.Empty(t, res.Scores)
	f.reimport()
}

func TestAllianceGauge(t *testing.T) {
	f := newFixture(t, many)
	c := one(liquid, types.Metric_METRIC_DEPTH, "0", "1000")
	f.card(c)
	lp := func(a, b int64, denom string) keeper.Reading {
		r := reading(a, b, 1_000_000, 0)
		r.LPDenom = denom
		return r
	}
	f.pools[poolA], f.pools[poolB] = lp(100_000_000, 200_000_000, "lpa"), lp(50_000_000, 100_000_000, "lpb")
	const poolC, poolD = "acme/c", "acme/d"
	f.pools[poolC], f.pools[poolD] = lp(0, 0, "lpc"), lp(0, 0, "lpx")
	watch := func(ids ...string) {
		var list []types.Pool
		for _, id := range ids {
			list = append(list, types.Pool{Id: id, LpDenom: f.pools[id].LPDenom})
		}
		f.watch(list...)
	}
	watch(poolA, poolB, poolC, poolD)
	f.alliances["lpa"], f.alliances["lpb"] = allied("lpa", "0", "1", "0.1"), allied("lpb", "0", "1", "0.1")
	f.alliances["lpc"] = allied("lpc", "0.01", "1", "0.1")
	set := func(g types.AllianceGauge) error {
		_, err := f.msg.SetAllianceGauge(f.ctx, &types.MsgSetAllianceGauge{Authority: gov, Gauge: g})
		return err
	}
	g := types.AllianceGauge{Scorecard: "card", Denoms: []string{"lpa", "lpb", "lpc"}, TotalWeight: dec("0.31"), EveryPeriods: 2}
	bad := g
	bad.Denoms = []string{"lpa", "lpx"}
	f.refused(pledgeway.ErrNotFound, func() error { return set(bad) })
	watch(poolA, poolB, poolD)
	f.refused(pledgeway.ErrNotFound, func() error { return set(g) })
	watch(poolA, poolB, poolC)
	bad = g
	bad.TotalWeight = dec("0.009")
	f.refused(nil, func() error { return set(bad) })
	bad = g
	bad.Scorecard = "none"
	f.refused(pledgeway.ErrNotFound, func() error { return set(bad) })
	decaying := f.alliances["lpa"]
	decaying.RewardChangeRate, decaying.RewardChangeInterval = dec("0.9"), 1
	f.alliances["lpa"] = decaying
	f.refused(pledgeway.ErrConflict, func() error { return set(g) })
	f.alliances["lpa"] = allied("lpa", "0", "1", "0.1")

	require.NoError(t, set(g))
	f.refused(pledgeway.ErrState, func() error {
		_, err := f.msg.RemoveScorecard(f.ctx, &types.MsgRemoveScorecard{Authority: gov, Scorecard: "card"})
		return err
	})
	weights := func(a, b, c string) {
		t.Helper()
		for denom, w := range map[string]string{"lpa": a, "lpb": b, "lpc": c} {
			require.Equal(t, dec(w).String(), f.alliances[denom].RewardWeight.String(), denom)
		}
	}
	f.close()
	// 4000 to 2000 points for what the third leaves, whose pool is empty.
	weights("0.2", "0.1", "0.01")
	// Not every period, and never out of the ranges.
	f.pools[poolB] = lp(200_000_000, 400_000_000, "lpb")
	capped := f.alliances["lpb"]
	capped.RewardWeightRange.Max = dec("0.12")
	f.alliances["lpb"] = capped
	f.close()
	weights("0.2", "0.1", "0.01")
	f.close()
	weights("0.18", "0.12", "0.01")
	// No scores, no change.
	c.Criteria[0].AtLeast = ptr("1000000")
	f.card(c)
	f.close()
	f.close()
	weights("0.18", "0.12", "0.01")
	// Nor when one of the pools is not watched any more: that it has no score
	// does not say that it earned none.
	c.Criteria[0].AtLeast = nil
	f.card(c)
	watch(poolA, poolC)
	f.close()
	f.close()
	weights("0.18", "0.12", "0.01")
	watch(poolA, poolB, poolC)
	f.pools[poolB] = lp(0, 0, "lpb")
	f.close()
	f.close()
	weights("0.3", "0", "0.01")
	require.NoError(t, set(types.AllianceGauge{}))
	f.reimport()
}

// book is the LP book of the reader.
type book struct {
	pool    lptypes.Pool
	managed sdkmath.Int
}

func (b book) GetPool(sdk.Context, string) (lptypes.Pool, error)      { return b.pool, nil }
func (b book) ManagedShares(sdk.Context, string) (sdkmath.Int, error) { return b.managed, nil }

type contracts map[string]string

func (c contracts) QuerySmart(_ context.Context, _ sdk.AccAddress, query []byte) ([]byte, error) {
	if a, ok := c[string(query)]; ok {
		return []byte(a), nil
	}
	return nil, errors.New("unknown query")
}

func TestReadingPairContracts(t *testing.T) {
	native := func(denom, amount string) string {
		return `{"info":{"native_token":{"denom":"` + denom + `"}},"amount":"` + amount + `"}`
	}
	read := func(pair, pool string) (keeper.Reading, error) {
		p := keeper.Pools{Contracts: contracts{`{"pair":{}}`: pair, `{"pool":{}}`: pool}}
		return p.ReadPool(sdk.Context{}, types.Pool{Id: poolA, Contract: testutil.Addr("pair")})
	}
	assets := native("uusd", "7") + "," + native("uaa", "5")
	for name, token := range map[string]string{
		"factory denom": `"factory/x/lp"`, "as an asset": `{"native_token":{"denom":"factory/x/lp"}}`,
	} {
		r, err := read(`{"liquidity_token":`+token+`,"pair_type":{"xyk":{}}}`, `{"assets":[`+assets+`],"total_share":"6"}`)
		require.NoError(t, err, name)
		require.Equal(t, "factory/x/lp", r.LPDenom)
		require.Equal(t, "5uaa 7uusd 6", r.Reserves[0].String()+" "+r.Reserves[1].String()+" "+r.Shares.String())
		require.True(t, r.Managed.IsZero())
	}
	const pair = `{"liquidity_token":"lp"}`
	for name, pool := range map[string]string{
		"not JSON":     `x`,
		"three assets": `{"assets":[` + assets + "," + native("uxx", "1") + `],"total_share":"6"}`,
		"a CW20 token": `{"assets":[` + native("uaa", "5") + `,{"info":{"token":{"contract_addr":"x"}},"amount":"1"}],"total_share":"6"}`,
		"amount":       `{"assets":[` + native("uaa", "5") + "," + native("uusd", "x") + `],"total_share":"6"}`,
	} {
		_, err := read(pair, pool)
		require.Error(t, err, name)
	}
	_, err := keeper.Pools{Contracts: contracts{}}.ReadPool(sdk.Context{}, types.Pool{Id: poolA, Contract: testutil.Addr("pair")})
	require.Error(t, err)

	v := lptypes.Pool{Reserves: reading(5, 7, 6, 0).Reserves, Shares: sdkmath.NewInt(6), Open: true}
	v.ShareDenom = "lp"
	r, err := keeper.Pools{Book: book{v, sdkmath.NewInt(2)}}.ReadPool(sdk.Context{}, types.Pool{Id: poolA})
	require.NoError(t, err)
	require.Equal(t, "2", r.Managed.String())
	require.Equal(t, "lp", r.LPDenom)
	v.Open = false
	_, err = keeper.Pools{Book: book{v, sdkmath.NewInt(2)}}.ReadPool(sdk.Context{}, types.Pool{Id: poolA})
	require.ErrorIs(t, err, pledgeway.ErrHeld)
}
