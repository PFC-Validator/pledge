package keeper_test

import (
	"cmp"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

func (f *fixture) state() types.Market {
	f.Helper()
	res, err := f.query.Market(f.ctx, &types.QueryMarketRequest{Id: venue})
	require.NoError(f, err)
	return res.Market
}

func (f *fixture) mustSettle() *types.MsgSettleBatchResponse {
	f.Helper()
	res, err := f.settle(f.state().LastBatch + 1)
	require.NoError(f, err)
	return res
}

// Small orders at a better price fill a batch, and more of them come in every
// block. They go first, but only those that were there before.
func TestSmallOrdersOnlyDelayALargeOne(t *testing.T) {
	f := newFixture(t)
	f.limitBatch(2)
	large := f.buy(alice, 1_000, 100)
	f.sell(bob, 1_000, 90)
	dust := func() (ids []string) {
		for range 3 {
			ids = append(ids, f.buy(carol, 1, 110))
		}
		return ids
	}
	first := dust()
	f.block()
	require.EqualValues(t, 2, f.mustSettle().Batch.Lots)
	require.NotZero(t, f.state().RunSequence)
	late := dust()
	f.restart()
	require.EqualValues(t, 998, f.mustSettle().Batch.Lots, "the next batch of a run comes in the same block")
	require.EqualValues(t, 997, f.get(large).Filled)
	for i := range first {
		require.EqualValues(t, 1, f.get(first[i]).Filled)
		require.Zero(t, f.get(late[i]).Filled, "a later order waits for the end of the run")
	}
	f.sound()

	// The run is over, and the late orders are not forgotten.
	f.sell(bob, 10, 90)
	f.refused(pledgeway.ErrState, func() error { _, err := f.settle(3); return err })
	f.block()
	preview, err := f.query.Preview(f.ctx.WithBlockHeight(f.ctx.BlockHeight()-1), &types.QueryPreviewRequest{Market: venue})
	require.NoError(t, err)
	res := f.mustSettle()
	require.Equal(t, preview.Digest, res.Batch.Digest)
	require.EqualValues(t, 1, f.get(late[0]).Filled)
}

// A run has a budget in each block, and goes on in the next one without waiting
// for the market's own pace.
func TestRunIsBoundedInABlock(t *testing.T) {
	f := newFixture(t)
	f.limitBatch(1)
	m := f.state()
	m.BatchBlocks = 50
	require.NoError(t, f.k.Markets.Set(f.ctx, venue, m))
	for range types.MaxBlockBatches + 2 {
		f.buy(carol, 1, 110)
	}
	f.sell(bob, 100, 90)
	f.block()
	for range types.MaxBlockBatches {
		f.mustSettle()
	}
	f.refused(pledgeway.ErrState, func() error { _, err := f.settle(types.MaxBlockBatches + 1); return err })
	f.block()
	f.mustSettle()
	f.mustSettle()
	f.refused(pledgeway.ErrState, func() error { _, err := f.settle(types.MaxBlockBatches + 3); return err })
	f.sound()
}

// A run whose last orders fail or go away does not keep later ones out.
func TestStuckRunLetsOthersIn(t *testing.T) {
	for name, stop := range map[string]func(f *fixture, id string){
		"failing":   func(f *fixture, _ string) { f.failTo(alice.Addr) },
		"cancelled": func(f *fixture, id string) { _, err := f.cancel(alice, id); require.NoError(f, err) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.limitBatch(1)
			f.buy(carol, 1, 110)
			next := f.buy(alice, 5, 105)
			f.sell(bob, 20, 90)
			f.block()
			f.mustSettle()
			stop(f, next)
			f.refused(nil, func() error { _, err := f.settle(2); return err })
			late := f.buy(carol, 5, 100)
			f.block()
			f.mustSettle()
			require.EqualValues(t, 5, f.get(late).Filled)
			f.sound()
		})
	}
}

// Whatever comes in meanwhile, the batches of a run add up to what one batch
// without a limit does with the orders that were there when it began.
func TestRunFillsWhatOneBatchWould(t *testing.T) {
	seeds := int64(40)
	if testing.Short() {
		seeds = 5
	}
	batches := 0
	for seed := range seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r := rand.New(rand.NewSource(seed))
			f := newFixture(t)
			f.limitBatch(uint32(1 + r.Intn(4)))
			people := []account{alice, bob, carol}
			sides := map[types.Side][]types.Entry{}
			add := func() {
				side, lots, price := types.Side(1+r.Intn(2)), uint64(1+r.Intn(20)), uint64(95+r.Intn(11))
				id := f.place(people[r.Intn(3)], side, lots, price, 0)
				sides[side] = append(sides[side], types.Entry{ID: id, Price: price, Lots: lots})
			}
			for range 4 + r.Intn(20) {
				add()
			}
			bids, asks := sides[types.Side_SIDE_BUY], sides[types.Side_SIDE_SELL]
			slices.SortStableFunc(bids, func(a, b types.Entry) int { return cmp.Compare(b.Price, a.Price) })
			slices.SortStableFunc(asks, func(a, b types.Entry) int { return cmp.Compare(a.Price, b.Price) })
			_, lots, fills := types.Match(slices.Clone(bids), slices.Clone(asks))
			want := map[string]uint64{}
			for _, fill := range fills {
				want[fill.OrderId] = fill.Lots
			}
			got := map[string]uint64{}
			f.block()
			for traded := uint64(0); traded < lots; batches++ {
				res, err := f.settle(f.state().LastBatch + 1)
				if err != nil {
					require.Len(t, f.batchesNow(), types.MaxBlockBatches, "%v", err)
					f.block()
					continue
				}
				require.Positive(t, res.Batch.Lots)
				for _, fill := range res.Fills {
					got[fill.OrderId] += fill.Lots
				}
				if traded += res.Batch.Lots; r.Intn(3) == 0 {
					add()
				}
				if traded < lots {
					require.NotZero(t, f.state().RunSequence)
				}
				if r.Intn(8) == 0 {
					f.restart()
				}
			}
			require.Equal(t, want, got)
			f.sound()
		})
	}
	require.Greater(t, batches, int(seeds)*2)
}

func (f *fixture) batchesNow() (now []types.Batch) {
	f.Helper()
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(f, err)
	for _, b := range g.Batches {
		if b.Height == f.ctx.BlockHeight() {
			now = append(now, b)
		}
	}
	return now
}

func TestGenesisChecksTheRun(t *testing.T) {
	f := newFixture(t)
	f.limitBatch(1)
	f.buy(carol, 1, 110)
	f.buy(alice, 5, 105)
	f.sell(bob, 20, 90)
	f.block()
	f.mustSettle()
	f.sell(bob, 1, 95)
	for name, change := range map[string]func(m *types.Market){
		"run of orders to come": func(m *types.Market) { m.RunSequence = m.LastSequence + 1 },
		"run before a batch":    func(m *types.Market) { m.LastBatch = 0 },
		"no newest order":       func(m *types.Market) { m.PriorSequence = m.LastSequence },
		"older newest order":    func(m *types.Market) { m.SequenceHeight-- },
		"more new orders":       func(m *types.Market) { m.PriorSequence-- },
	} {
		g, err := f.k.ExportGenesis(f.ctx)
		require.NoError(t, err)
		require.NoError(t, g.Validate())
		change(&g.Markets[0])
		require.Error(t, g.Validate(), name)
	}
}
