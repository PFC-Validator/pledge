package keeper_test

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/alliancelp/testutil"
	liquidity "github.com/terra-money/core/v2/x/liquidity/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/scoring/keeper"
	"github.com/terra-money/core/v2/x/scoring/types"
)

// A contract can write a long number for little gas. It is refused before it
// is parsed, and errors do not repeat what the contract said.
func TestHugeAnswersCostNothing(t *testing.T) {
	pool := func(amount string) string {
		return `{"assets":[{"info":{"native_token":{"denom":"uaa"}},"amount":` + amount + `},{"info":{"native_token":{"denom":"uusd"}},"amount":"1"}],"total_share":"6"}`
	}
	most := strings.Repeat("9", 39)
	for name, x := range map[string]struct {
		answer string
		good   bool
	}{
		"longest":     {pool(`"` + most + `"`), true},
		"one more":    {pool(`"` + most + `9"`), false},
		"millions":    {pool(`"` + strings.Repeat("7", 2_000_000) + `"`), false},
		"long number": {pool(strings.Repeat("7", 2_000_000)), false},
		"padding":     {pool(`"1"`) + strings.Repeat(" ", 1<<20), false},
		"signed":      {pool(`"-1"`), false},
		"no digits":   {pool(`""`), false},
		"null":        {pool(`null`), false},
	} {
		t.Run(name, func(t *testing.T) {
			p := keeper.Pools{Contracts: contracts{`{"pair":{}}`: `{"liquidity_token":"lp"}`, `{"pool":{}}`: x.answer}}
			start := time.Now()
			_, err := p.ReadPool(sdk.Context{}, types.Pool{Id: poolA, Contract: testutil.Addr("pair")})
			require.Less(t, time.Since(start), time.Second)
			if x.good {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.Less(t, len(err.Error()), 300)
		})
	}
}

func isDue(app []byte, height int64, pool string, every uint64) bool {
	h := sha256.New()
	h.Write(app)
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(height)))
	h.Write([]byte(pool))
	return binary.BigEndian.Uint64(h.Sum(nil))%every == 0
}

// The maker of a block has liquidity in the pool at its end and tries variants
// of the block until its hash makes the next one read the pool. It is gone in
// every other block. A single maker gains nothing.
func TestAMakerCannotChooseBothReadings(t *testing.T) {
	for _, share := range []float64{0.05, 0.20} {
		f := newFixture(t, func(p *types.Params) { p.PeriodBlocks, p.SampleBlocks = 5_000, 5 })
		f.eachPoolMetric()
		poor, rich := reading(1_000_000, 2_000_000, 1_000_000, 0), reading(1_000_000_000, 2_000_000_000, 1_000_000_000, 0)
		f.pools[poolA] = poor
		f.watch(types.Pool{Id: poolA})
		r := rand.New(rand.NewPCG(1, 2))
		header := f.ctx.BlockHeader()
		header.ProposerAddress = []byte("somebody 0")
		f.ctx = f.ctx.WithBlockHeader(header)
		f.blocks(1)
		for f.closed() == 0 {
			h := f.ctx.BlockHeight() + 1
			app := []byte(fmt.Sprint("state ", h))
			f.pools[poolA] = poor
			if string(f.ctx.BlockHeader().ProposerAddress) == "visitor" {
				for i := 0; !isDue(app, h, poolA, 5); i++ {
					app = []byte(fmt.Sprint("state ", h, i))
				}
				f.pools[poolA] = rich
			}
			header := f.ctx.BlockHeader()
			header.Height, header.Time, header.AppHash = h, time.Unix(1_000+6*h, 0), app
			header.ProposerAddress = fmt.Append(nil, "somebody ", h%10)
			if r.Float64() < share {
				header.ProposerAddress = []byte("visitor")
			}
			f.ctx = f.ctx.WithBlockHeader(header).WithEventManager(sdk.NewEventManager())
			f.k.BeginBlocker(f.ctx)
		}
		require.Equal(t, "4.000000000000000000", f.value("depth", poolA))
		require.Greater(t, f.record(poolA).Samples, uint64(300))
	}
}

// A chain with one maker of blocks still gets its samples, only later.
func TestASoleMaker(t *testing.T) {
	f := newFixture(t, func(p *types.Params) { p.PeriodBlocks, p.SampleBlocks = 10_000, 2 })
	f.pools[poolA] = reading(1, 1, 1, 0)
	f.watch(types.Pool{Id: poolA})
	header := f.ctx.BlockHeader()
	header.ProposerAddress = []byte("alone")
	f.ctx = f.ctx.WithBlockHeader(header)
	f.blocks(4_300)
	require.InDelta(t, 100, f.record(poolA).Samples, 5)
	f.reimport()
}

// A pool that answers only sometimes is not scored on its good days.
func TestAPoolThatHides(t *testing.T) {
	f := newFixture(t, many)
	f.eachPoolMetric()
	good := reading(100_000_000, 200_000_000, 1_000_000, 0)
	f.pools[poolA] = good
	f.watch(types.Pool{Id: poolA})
	for f.closed() == 0 {
		f.pools[poolA] = good
		if f.ctx.BlockHeight()%2 == 0 {
			delete(f.pools, poolA)
		}
		f.blocks(1)
	}
	// Both readings of a sample have to work, so about a quarter does.
	require.Zero(t, f.scores("depth")[poolA].Score)
	require.NotEmpty(t, f.scores("depth")[poolA].Refused)
}

// A rating goes with the pool it was given to, whatever else changes.
func TestRatingsGoWithTheirPool(t *testing.T) {
	f := newFixture(t, many)
	c := two()
	c.Id, c.Kind = "rated", liquid
	c.Criteria[0].Metric = types.Metric_METRIC_AVAILABILITY
	f.card(c)
	const poolC = "acme/c"
	all := []types.Pool{{Id: poolA}, {Id: poolB}, {Id: poolC}}
	for _, p := range all {
		f.pools[p.Id] = reading(100_000_000, 200_000_000, 1_000_000, 0)
	}
	f.watch(all...)
	for _, p := range all {
		_, err := f.msg.Rate(f.ctx, &types.MsgRate{Signer: gov, Scorecard: "rated", Subject: p.Id, Rating: 5, Evidence: "x", Blocks: 10_000})
		require.NoError(t, err)
	}
	// A is another pool now, B is gone, C is the same, and one exponent changed.
	set := watched(types.Pool{Id: poolA, LpDenom: "lpa"}, types.Pool{Id: poolC})
	set.Assets[0].Exponent = 5
	r := f.pools[poolA]
	r.LPDenom = "lpa"
	f.pools[poolA] = r
	_, err := f.msg.SetPools(f.ctx, &types.MsgSetPools{Authority: gov, Pools: set})
	require.NoError(t, err)
	res, err := f.query.Ratings(f.ctx, &types.QueryRatingsRequest{Scorecard: "rated"})
	require.NoError(t, err)
	require.Len(t, res.Ratings, 1)
	require.Equal(t, poolC, res.Ratings[0].Subject)
}

// An asset that no pool has can go without a loss, and one that a pool has
// cannot go.
func TestRemovingAnAsset(t *testing.T) {
	f := newFixture(t, many)
	f.eachPoolMetric()
	f.pools[poolA] = reading(100_000_000, 200_000_000, 1_000_000, 0)
	set := watched(types.Pool{Id: poolA})
	set.Assets = append(set.Assets, liquidity.Asset{Denom: "uzz", Base: "USD", Exponent: 6})
	_, err := f.msg.SetPools(f.ctx, &types.MsgSetPools{Authority: gov, Pools: set})
	require.NoError(t, err)
	f.close()
	n := f.record(poolA).Samples
	require.NotZero(t, n)
	f.watch(types.Pool{Id: poolA})
	require.Equal(t, n, f.record(poolA).Samples)
	f.refused(pledgeway.ErrNotAllowed, func() error {
		set := watched(types.Pool{Id: poolA})
		set.Assets = set.Assets[1:]
		_, err := f.msg.SetPools(f.ctx, &types.MsgSetPools{Authority: gov, Pools: set})
		return err
	})
}

func TestPreviewAtTheLongestLookback(t *testing.T) {
	f := newFixture(t)
	c := one(validators, types.Metric_METRIC_SIGNING, "0", "1")
	c.LookbackPeriods = 5
	f.card(c)
	f.join("0", 1)
	for i := range 12 {
		f.absent[1] = i%5 == 4
		f.close()
		published, err := f.query.Scores(f.ctx, &types.QueryScoresRequest{Scorecard: "card"})
		require.NoError(t, err)
		preview, err := f.query.Preview(f.ctx, &types.QueryPreviewRequest{Scorecard: "card"})
		require.NoError(t, err)
		require.Equal(t, published.Scores, preview.Scores)
	}
}

// The parameters cannot make the end of a period take long, and after they are
// lowered the old history goes in steps.
func TestTheEndOfAPeriodIsBounded(t *testing.T) {
	p := types.DefaultParams()
	p.MaxPools, p.MaxLookbackPeriods, p.MaxScorecards = 200, 100, 5
	require.NoError(t, p.Validate())
	p.MaxScorecards = 6
	require.Error(t, p.Validate())

	f := newFixture(t, func(p *types.Params) {
		p.PeriodBlocks, p.SampleBlocks, p.MaxLookbackPeriods, p.KeepPeriods = 1, 1, 40, 40
	})
	f.card(two())
	f.join("0", 1)
	f.blocks(42)
	history := func() (int, int) {
		g, err := f.k.ExportGenesis(f.ctx)
		require.NoError(t, err)
		return len(g.Periods), len(g.Publications)
	}
	periods, publications := history()
	require.Equal(t, []int{41, 40}, []int{periods, publications})
	params, err := f.k.Params.Get(f.ctx)
	require.NoError(t, err)
	params.MaxLookbackPeriods, params.KeepPeriods = 3, 2
	_, err = f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: params})
	require.NoError(t, err)
	f.blocks(1)
	periods, publications = history()
	require.Equal(t, []int{32, 31}, []int{periods, publications})
	f.blocks(10)
	periods, publications = history()
	require.Equal(t, []int{4, 2}, []int{periods, publications})
	f.reimport()
}

// x/gov calls no hook for a proposal that it cannot read.
func TestBallotsOfAProposalThatFailed(t *testing.T) {
	f := newFixture(t)
	f.join("0", 1)
	f.blocks(1)
	f.open(1)
	f.vote(1, 1)
	f.close()
	ballots := func() int {
		g, err := f.k.ExportGenesis(f.ctx)
		require.NoError(t, err)
		return len(g.Ballots)
	}
	require.Equal(t, 1, ballots())
	p := f.proposals[1]
	p.Status = govv1.StatusFailed
	f.proposals[1] = p
	f.close()
	require.Zero(t, ballots())
}

// After a scorecard is removed nobody can use it for new work, while work that
// is late still finds the scores of its time.
func TestTheEndOfAScorecard(t *testing.T) {
	f := newFixture(t)
	f.card(two())
	f.join("0", 1)
	f.close()
	at := f.ctx.BlockHeight()
	f.blocks(3)
	_, err := f.msg.RemoveScorecard(f.ctx, &types.MsgRemoveScorecard{Authority: gov, Scorecard: "card"})
	require.NoError(t, err)
	check := func(late bool) {
		t.Helper()
		_, scores, err := f.k.ScoresAt(f.ctx, "card", at+2)
		if late {
			require.NoError(t, err)
			require.Len(t, scores, 1)
		} else {
			require.Error(t, err)
		}
		_, _, err = f.k.ScoresAt(f.ctx, "card", f.ctx.BlockHeight())
		require.Error(t, err)
		require.ErrorIs(t, f.k.CheckScorecard(f.ctx, "card", validators), pledgeway.ErrNotFound)
	}
	check(true)
	f.reimport()
	f.close()
	check(true)
	f.reimport()
	// The name is free for the same kind only, while anybody could mean the old one.
	f.refused(pledgeway.ErrConflict, func() error {
		c := one(liquid, types.Metric_METRIC_DEPTH, "0", "1")
		_, err := f.msg.SetScorecard(f.ctx, &types.MsgSetScorecard{Authority: gov, Scorecard: c})
		return err
	})
	for range 7 {
		f.close()
	}
	check(false)
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Empty(t, g.Publications)
	f.card(one(liquid, types.Metric_METRIC_DEPTH, "0", "1"))
	// One that is made again in the same period publishes at its end.
	f.card(func() types.Scorecard { c := two(); c.Id = "again"; return c }())
	_, err = f.msg.RemoveScorecard(f.ctx, &types.MsgRemoveScorecard{Authority: gov, Scorecard: "again"})
	require.NoError(t, err)
	f.card(func() types.Scorecard { c := two(); c.Id = "again"; return c }())
	f.reimport()
	f.close()
	_, scores, err := f.k.ScoresAt(f.ctx, "again", f.ctx.BlockHeight())
	require.NoError(t, err)
	require.Len(t, scores, 1)
}
