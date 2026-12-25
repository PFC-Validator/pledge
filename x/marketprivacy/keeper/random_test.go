package keeper_test

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/marketapps/appstest"
	marketexecution "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/marketprivacy/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// sealedOrder is what the model knows of a sealed order.
type sealedOrder struct {
	secret
	terms    marketexecution.OrderPayload
	sequence int
	id       string
	good     bool
}

// TestRandomRounds compares rounds in which traders do whatever they like with
// the published matching rules applied to the orders that should count.
func TestRandomRounds(t *testing.T) {
	settled, unpaid := 0, 0
	for seed := range int64(60) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			f := newFixture(t)
			// The minimum of an order depends on what one batch has to offer, so only
			// large batches trade as if the round was one.
			limited := rng.Intn(2) == 0
			if limited {
				f.limitBatch(uint32(1 + rng.Intn(3)))
			}
			traders := []appstest.Account{alice, bob, carol}
			for n := uint64(1); n <= 6; n++ {
				require.Equal(t, n, f.now().Round)
				var orders []*sealedOrder
				for i := range rng.Intn(9) {
					side := []marketexecution.Side{buy, sell}[rng.Intn(2)]
					s := f.draft(traders[rng.Intn(3)], side, uint64(1+rng.Intn(9)), uint64(90+rng.Intn(20)))
					if !limited && rng.Intn(3) == 0 {
						p := must(marketexecution.DecodeOrder(s.doc))
						p.MinLots = uint64(1 + rng.Int63n(int64(p.Lots)))
						s.doc.Payload = must(p.Marshal())
					}
					require.NoError(t, f.commit(s))
					orders = append(orders, &sealedOrder{secret: s, sequence: i + 1, terms: must(marketexecution.DecodeOrder(s.doc))})
				}
				f.maybeRestart(rng)
				f.toReveal()
				for _, i := range rng.Perm(len(orders)) {
					o := orders[i]
					if rng.Intn(4) == 0 {
						continue
					}
					o.id, o.good = f.reveal(o.secret), true
					switch rng.Intn(6) {
					case 0:
						o.good = false
						_, _, err := f.Exec.CancelOrder(f.Ctx, &marketexecution.MsgCancelOrder{Principal: o.trader.Addr, OrderId: o.id})
						require.NoError(t, err)
					case 1:
						o.good = false
						_, err := f.Funds.Release(f.Ctx, &collateral.MsgRelease{Owner: o.trader.Addr, Reservation: o.terms.Reservation})
						require.NoError(t, err)
					}
				}
				f.maybeRestart(rng)
				if f.play(rng, n, orders, &unpaid) {
					settled++
				}
				f.sound()
				f.toNext()
				if n > 1 && rng.Intn(2) == 0 {
					_, _ = f.advance(n-1, uint32(1+rng.Intn(4)))
				}
			}
			// In the end nothing is left but the receipts.
			for n := uint64(1); n <= 6; n++ {
				for f.has(n) && f.round(n).Removed < f.round(n).Commitments {
					_, err := f.advance(n, 3)
					require.NoError(t, err)
				}
			}
			g := must(f.Privacy.ExportGenesis(f.Ctx))
			require.Empty(t, g.Commitments)
			require.Empty(t, g.Reveals)
			for _, a := range traders {
				for _, id := range f.openOrders(a) {
					require.Failf(t, "an order outlived its round", id)
				}
			}
			f.sound()
		})
	}
	require.Greater(t, settled, 20, "the seeds exercise settlement")
	require.Greater(t, unpaid, 15, "the seeds exercise orders that do not pay")
}

func (f *fixture) maybeRestart(rng *rand.Rand) {
	if rng.Intn(4) == 0 {
		f.Restart()
	}
}

func (f *fixture) has(round uint64) bool {
	return must(f.Privacy.Rounds.Has(f.Ctx, collections.Join(sealed, round)))
}

func (f *fixture) openOrders(a appstest.Account) (ids []string) {
	f.Helper()
	require.NoError(f, f.Exec.OrdersByAccount.Walk(f.Ctx, collections.NewPrefixedPairRange[string, string](a.Addr), func(key collections.Pair[string, string]) (bool, error) {
		if f.order(key.K2()).IsOpen() {
			ids = append(ids, key.K2())
		}
		return false, nil
	}))
	return ids
}

// play loads and settles a round in random steps and compares the result. Some
// transfers to the clearing account fail, whatever the reason, and the orders
// that wanted them must not have a part in anything.
func (f *fixture) play(rng *rand.Rand, n uint64, orders []*sealedOrder, unpaid *int) bool {
	f.Helper()
	if !f.has(n) {
		return false
	}
	f.toSettle()
	for f.round(n).LoadedHeight == 0 {
		_, err := f.advance(n, uint32(1+rng.Intn(5)))
		require.NoError(f, err)
	}
	f.maybeRestart(rng)
	f.Block()
	refusing := rng.Intn(2) == 0
	var err error
	for err == nil && f.round(n).Batch == 0 {
		f.maybeRestart(rng)
		f.Bank.Fail = func(_, to string, _ sdk.Coin) error {
			if refusing && to == marketexecution.ClearingAddress().String() && rng.Intn(2) == 0 {
				return pledgeway.ErrNotAllowed
			}
			return nil
		}
		_, err = f.advance(n, 0)
		f.Bank.Fail = nil
		f.sound()
	}
	// The last step of a search that finds nothing leaves no trace, so what it
	// would have found without refusals decides.
	for _, o := range orders {
		if o.good && f.order(o.id).Reason == marketexecution.ReasonNotCollected {
			require.Zero(f, f.order(o.id).Filled)
			require.False(f, f.order(o.id).Collected)
			o.good = false
			*unpaid++
		}
	}
	price, lots, fills := marketexecution.Match(book(orders, buy), book(orders, sell))
	r := f.round(n)
	if err != nil {
		require.True(f, refusing || lots == 0)
		require.Zero(f, r.Batch)
		return false
	}
	require.Equal(f, price, r.Price)
	want, got, traded := map[string]uint64{}, map[string]uint64{}, uint64(0)
	for _, fill := range fills {
		want[fill.OrderId] = fill.Lots
	}
	for i := range r.Batches {
		batch := must(f.Exec.Batches.Get(f.Ctx, collections.Join(sealed, r.Batch-i)))
		require.Equal(f, price, batch.Price, "a round has one price")
		traded += batch.Lots
	}
	for _, o := range orders {
		if o.good && f.order(o.id).Filled > 0 {
			got[o.id] = f.order(o.id).Filled
		}
	}
	require.Equal(f, lots, traded)
	require.Equal(f, want, got)
	return true
}

func book(orders []*sealedOrder, side marketexecution.Side) []marketexecution.Entry {
	var in []*sealedOrder
	for _, o := range orders {
		if o.good && o.terms.Side == side {
			in = append(in, o)
		}
	}
	slices.SortFunc(in, func(a, b *sealedOrder) int {
		if a.terms.Price != b.terms.Price {
			if (a.terms.Price > b.terms.Price) == (side == buy) {
				return -1
			}
			return 1
		}
		return a.sequence - b.sequence
	})
	entries := make([]marketexecution.Entry, len(in))
	for i, o := range in {
		entries[i] = marketexecution.Entry{ID: o.id, Revision: 1, Price: o.terms.Price, Lots: o.terms.Lots, MinLots: o.terms.MinLots}
	}
	return entries
}

// FuzzSchedule checks that the rounds of a venue cover every height once.
func FuzzSchedule(f *testing.F) {
	f.Add(uint64(3), uint64(3), uint64(4), int64(17), int64(1_000))
	f.Fuzz(func(t *testing.T, commit, reveal, settle uint64, start, after int64) {
		v := types.Venue{StartHeight: 1 + abs(start)%(1<<40), Terms: types.VenueTerms{
			CommitBlocks: 1 + commit%1_000_000, RevealBlocks: 1 + reveal%1_000_000, SettleBlocks: 2 + settle%999_999,
		}}
		height := v.StartHeight + abs(after)%(1<<40)
		_, started := v.Current(v.StartHeight - 1)
		require.False(t, started)
		now, started := v.Current(height)
		require.True(t, started)
		require.Greater(t, now.EndHeight, height)
		require.NotEqual(t, types.Phase_PHASE_OVER, now.Phase)
		require.NotEqual(t, types.Phase_PHASE_UNSPECIFIED, now.Phase)
		require.Equal(t, now, v.Schedule(now.Round, height))
		next, _ := v.Current(now.EndHeight)
		require.Equal(t, now.Round+1, next.Round)
		require.Equal(t, types.Phase_PHASE_COMMIT, next.Phase)
		require.Equal(t, types.Phase_PHASE_OVER, v.Schedule(now.Round, now.EndHeight).Phase)
	})
}

func abs(i int64) int64 {
	if i < 0 {
		return -(i + 1)
	}
	return i
}
