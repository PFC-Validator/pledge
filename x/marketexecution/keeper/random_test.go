package keeper_test

import (
	"math/rand"
	"slices"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/marketexecution/types"
)

// signed is what an owner agreed to, kept apart from the chain.
type signed struct {
	owner              account
	side               types.Side
	lots, price, least uint64
	fee                int64
}

// TestRandomTrading places, cancels, resumes and settles orders of three
// accounts while transfers fail now and then. After every batch each order is
// compared with what its owner signed, and every balance with the fills.
func TestRandomTrading(t *testing.T) {
	seeds := int64(12)
	if testing.Short() {
		seeds = 2
	}
	batches := 0
	for seed := range seeds {
		batches += trading(t, rand.New(rand.NewSource(seed)))
	}
	require.Greater(t, batches, int(seeds)*20)
}

func trading(t *testing.T, r *rand.Rand) int {
	f := newFixture(t)
	if r.Intn(2) == 0 {
		f.limitBatch(uint32(1 + r.Intn(4)))
	}
	bps := int64(10)
	people := []account{alice, bob, carol}
	orders := map[string]signed{}
	var ids []string
	number := uint64(1)
	// luna and usd that each account should have, from the fills alone.
	want := map[string]map[string]int64{}
	for _, a := range people {
		want[a.Addr] = map[string]int64{luna: 1_000_000_000, usd: 1_000_000_000}
	}
	for step := range 160 {
		for range r.Intn(4) {
			a := people[r.Intn(3)]
			s := signed{owner: a, side: types.Side(1 + r.Intn(2)), lots: uint64(1 + r.Intn(20)), price: uint64(95 + r.Intn(11)), fee: bps}
			if r.Intn(3) == 0 {
				s.least = uint64(r.Intn(int(s.lots) + 1))
			}
			id := f.place(a, s.side, s.lots, s.price, s.least)
			orders[id], ids = s, append(ids, id)
		}
		if len(ids) > 0 && r.Intn(3) == 0 {
			id := ids[r.Intn(len(ids))]
			before := f.get(id)
			_, err := f.cancel(orders[id].owner, id)
			require.Equal(t, before.IsOpen(), err == nil)
			require.Equal(t, before.Filled, f.get(id).Filled)
		}
		for _, id := range ids {
			if f.get(id).State == suspended && r.Intn(4) == 0 {
				_, _ = f.msg.ResumeOrder(f.ctx, &types.MsgResumeOrder{Principal: orders[id].owner.Addr, OrderId: id})
			}
		}
		f.bank.Fail = nil
		if r.Intn(4) == 0 {
			f.failTo(people[r.Intn(3)].Addr)
		}
		if step%50 == 49 {
			bps++
			f.setFee(uint32(bps))
		}
		f.block()
		preview, err := f.query.Preview(f.ctx.WithBlockHeight(f.ctx.BlockHeight()-1), &types.QueryPreviewRequest{Market: venue})
		require.NoError(t, err)
		var before []string
		if r.Intn(4) == 0 {
			before = f.dump()
		}
		// Another node with the same state has to reach the same state.
		twin, _ := f.ctx.CacheContext()
		other, twinErr := f.msg.SettleBatch(twin, &types.MsgSettleBatch{Executor: solver.Addr, Market: venue, Number: number})
		res, err := f.settle(number)
		require.Equal(t, twinErr == nil, err == nil)
		if err != nil {
			if before != nil {
				require.Equal(t, before, f.dump())
			}
			continue
		}
		require.Equal(t, other, res)
		if f.bank.Fail == nil && res.Batch.Lots > 0 {
			require.Equal(t, preview.Digest, res.Batch.Digest)
		}
		for _, fill := range res.Fills {
			s := orders[fill.OrderId]
			gives, gets := int64(fill.Lots*fill.Price*tick), int64(fill.Lots*lot)
			spend, receive := usd, luna
			if s.side == types.Side_SIDE_BUY {
				require.LessOrEqual(t, fill.Price, s.price)
			} else {
				require.GreaterOrEqual(t, fill.Price, s.price)
				gives, gets, spend, receive = gets, gives, luna, usd
			}
			require.Equal(t, sdkmath.NewInt(gives), fill.Spent.Amount)
			require.Equal(t, sdkmath.NewInt(gets), fill.Received.Amount)
			want[s.owner.Addr][spend] -= gives + fill.Fee.Int64()
			want[s.owner.Addr][receive] += gets
		}
		for _, id := range ids {
			o, s := f.get(id), orders[id]
			require.LessOrEqual(t, o.Filled, s.lots)
			most := int64(o.Filled) * int64(s.price) * tick
			if s.side == types.Side_SIDE_BUY {
				require.LessOrEqual(t, o.Spent.Int64(), most)
			} else {
				require.GreaterOrEqual(t, o.Received.Int64(), most)
			}
			require.Equal(t, o.Spent.Int64()*s.fee/types.BasisPoints, o.Fee.Int64())
		}
		for _, a := range people {
			for _, denom := range []string{luna, usd} {
				require.Equal(t, want[a.Addr][denom], f.has(a, denom))
			}
		}
		if res.Batch.Lots > 0 {
			number++
		}
		f.sound()
		if step%40 == 39 {
			f.restart()
		}
	}
	// Once all is cancelled, nothing is set aside any more.
	f.bank.Fail = nil
	for _, id := range slices.Clone(ids) {
		if f.get(id).IsOpen() {
			_, err := f.cancel(orders[id].owner, id)
			require.NoError(t, err)
		}
	}
	for _, a := range people {
		require.Zero(t, f.reserved(a, luna)+f.reserved(a, usd))
	}
	f.sound()
	f.restart()
	return int(number) - 1
}
