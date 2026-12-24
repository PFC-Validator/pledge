package keeper

import (
	"math/rand"
	"slices"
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

	"github.com/terra-money/core/v2/x/priceoracle/types"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
)

// No way for the unseen validators to report gives a median outside the range,
// and both of its ends can happen. So the value that is closest to the last one
// is never past the median of all votes.
func TestMedianRange(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	value := func(r report) sdkmath.Int { return r.Value }
	says := func(value, power int64) report {
		return report{Report: types.Report{Value: sdkmath.NewInt(value)}, power: power}
	}
	unbounded := 0
	for range 5000 {
		var seen []report
		power, unseen := int64(0), int64(r.Intn(12))
		for range 1 + r.Intn(6) {
			p := says(int64(100+r.Intn(20)), int64(1+r.Intn(5)))
			seen, power = append(seen, p), power+p.power
		}
		with := func(hidden ...report) sdkmath.Int {
			all, total := append([]report{}, seen...), power
			for _, h := range hidden {
				all, total = append(all, h), total+h.power
			}
			return weightedMedian(all, total, value, compareInt)
		}
		low, high, bounded := medianRange(seen, power, unseen)
		if !bounded {
			unbounded++
			require.Equal(t, int64(1), with(says(1, unseen)).Int64())
			continue
		}
		require.Equal(t, low, with(says(1, unseen)))
		require.Equal(t, high, with(says(1000, unseen)))
		for range 5 {
			first := r.Int63n(unseen + 1)
			got := with(says(int64(90+r.Intn(40)), first), says(int64(90+r.Intn(40)), r.Int63n(unseen-first+1)))
			require.True(t, got.GTE(low) && got.LTE(high), "%s is not from %s to %s", got, low, high)
			last := sdkmath.NewInt(int64(90 + r.Intn(40)))
			next := sdkmath.MaxInt(low, sdkmath.MinInt(high, last))
			require.True(t, next.GTE(sdkmath.MinInt(last, got)) && next.LTE(sdkmath.MaxInt(last, got)), "%s is not from %s to %s", next, last, got)
		}
	}
	require.Positive(t, unbounded)
}

// Two chains get the same votes for a long time, and on one of them a proposer
// now and then hides some. A minority below a third, the same all the time,
// reports false prices and times to help it. The price moves fast in one
// direction, and the readers' quotes have different ages. In every block that
// shows all votes that were sent, the attacked chain has the new price if the
// other one has it. So a bad proposer costs its own block and no more.
func TestHidingCostsOneBlock(t *testing.T) {
	const blocks, seconds = 400, 5
	start := time.Unix(1_700_000_000, 0).UTC()
	feed := types.Feed{
		Id: "LUNA", Version: 1, Base: "LUNA", Quote: "USD", MinValue: sdkmath.NewInt(1), MaxValue: sdkmath.NewInt(1_000_000_000_000),
		MaxAgeSeconds: 60, MaxAheadSeconds: 5, StaleAfterBlocks: 12, StaleAfterSeconds: 60, ActivationHeight: 1, Source: "test", Simulated: true,
	}
	type chain struct {
		k    *Keeper
		ctx  sdk.Context
		last types.Price
	}
	open := func() *chain {
		key := storetypes.NewKVStoreKey(types.StoreKey)
		ctx := testutil.DefaultContext(key, storetypes.NewTransientStoreKey("t")).WithBlockHeight(1).WithBlockTime(start)
		k := NewKeeper(codec.NewProtoCodec(codectypes.NewInterfaceRegistry()), runtime.NewKVStoreService(key), "authority")
		require.NoError(t, k.InitGenesis(ctx, types.GenesisState{Params: types.DefaultParams(), Feeds: []types.Feed{feed}}))
		return &chain{k: k, ctx: ctx}
	}
	r := rand.New(rand.NewSource(1))
	attacked, held, newer := 0, 0, 0
	for round := range 60 {
		size := []int{4, 7, 10, 25}[round%4]
		powers, order, total := make([]int64, size), r.Perm(size), int64(0)
		for i := range powers {
			powers[i] = []int64{10, 1 + r.Int63n(40)}[round/4%2]
			total += powers[i]
		}
		// In some rounds a part of the minority is honest and offline for good.
		liar, offline, minority, away := make([]bool, size), make([]bool, size), int64(0), int64(0)
		for _, i := range order {
			if (minority+powers[i])*3 >= total {
				continue
			}
			minority += powers[i]
			if offline[i] = round%3 == 0 && r.Intn(2) == 0; offline[i] {
				away += powers[i]
			}
			liar[i] = !offline[i]
		}
		age := make([]int64, size)
		for i := range age {
			age[i] = []int64{0, r.Int63n(20), 20 * r.Int63n(2)}[r.Intn(3)]
		}
		honest, victim := open(), open()
		value := func(at int64) int64 {
			step := (at - start.Unix() + 100) * 60
			if round%2 == 0 {
				return 1_000_000 + step
			}
			return 1_000_000_000 - step*300
		}
		for h := int64(1); h < blocks; h++ {
			now := start.Unix() + h*seconds
			attack := h > 1 && r.Intn(5) == 0
			lie := r.Intn(5)
			reports := make([]report, size)
			for i := range reports {
				at := now - age[i] - r.Int63n(3)
				reports[i] = report{types.Report{Feed: feed.Id, Version: 1, Value: sdkmath.NewInt(value(at)), ObservedAt: at}, powers[i]}
				if !liar[i] {
					continue
				}
				switch {
				case attack:
					// The youngest time that counts, with an old price.
					reports[i].ObservedAt, reports[i].Value = now+seconds+5, sdkmath.NewInt(value(now-60))
				case lie == 0:
					reports[i].ObservedAt = now - 50
				case lie == 1:
					reports[i].Value = sdkmath.NewInt(1 + r.Int63n(2_000_000_000))
				case lie == 2:
					reports[i].ObservedAt, reports[i].Value = now-50+r.Int63n(60), sdkmath.NewInt(value(now)*2)
				}
			}
			votes := func(hidden func(int) bool) voteext.Votes {
				out := voteext.Votes{Height: h, SignedTime: now, TotalPower: total}
				for i, p := range reports {
					if offline[i] || hidden(i) {
						out.Unseen += p.power
						continue
					}
					data, err := (&types.PriceSlot{Reports: []types.Report{p.Report}}).Marshal()
					require.NoError(t, err)
					out.Votes = append(out.Votes, voteext.Vote{Validator: []byte{byte(i)}, Power: p.power, Data: data})
				}
				return out
			}
			hide := make([]bool, size)
			if attack {
				attacked++
				// It hides the oldest quotes, the youngest or any, and mostly
				// leaves a quorum.
				pick, kind, power := r.Perm(size), r.Intn(4), away
				if kind < 3 {
					slices.SortStableFunc(pick, func(a, b int) int { return int(reports[a].ObservedAt - reports[b].ObservedAt) })
				}
				if kind == 2 {
					slices.Reverse(pick)
				}
				enough := r.Intn(8) > 0
				for _, i := range pick {
					if !liar[i] && !offline[i] && (!enough || (power+powers[i])*3 < total) {
						hide[i], power = true, power+powers[i]
					}
				}
			}
			for _, c := range []*chain{honest, victim} {
				c.ctx = c.ctx.WithBlockHeight(h + 1).WithBlockTime(start.Add(time.Duration(h+1) * seconds * time.Second)).WithEventManager(sdk.NewEventManager())
				before := c.last
				require.NoError(t, c.k.Slot().Apply(c.ctx, votes(func(i int) bool { return c == victim && hide[i] })))
				var err error
				c.last, _, err = c.k.lastPrice(c.ctx, feed.Id, h+1)
				require.NoError(t, err)
				require.GreaterOrEqual(t, c.last.ObservedAt, before.ObservedAt)
				if c.last.AppliedHeight == h+1 {
					// Nobody can make a price look younger than the votes that were sent.
					var sent []report
					power := int64(0)
					for i, p := range reports {
						if !offline[i] {
							sent, power = append(sent, p), power+p.power
						}
					}
					require.LessOrEqual(t, c.last.ObservedAt, oldestMedian(sent, power, 0), "round %d, height %d", round, h+1)
				}
			}
			_, state, err := victim.k.Price(victim.ctx, feed.Id)
			require.NoError(t, err)
			if attack {
				if state != types.PriceState_PRICE_STATE_FRESH {
					held++
				}
				continue
			}
			if honest.last.AppliedHeight != h+1 {
				continue
			}
			newer++
			require.Equal(t, h+1, victim.last.AppliedHeight, "round %d, height %d has no new price", round, h+1)
			require.Equal(t, honest.last.ObservedAt, victim.last.ObservedAt, "round %d, height %d", round, h+1)
			if away == 0 {
				require.Equal(t, honest.last.Value, victim.last.Value, "round %d, height %d", round, h+1)
				require.Equal(t, types.PriceState_PRICE_STATE_FRESH, state, "round %d, height %d", round, h+1)
			}
		}
	}
	t.Logf("%d blocks hid votes, and in %d of them no price counted. In %d others both chains had the same new price", attacked, held, newer)
	require.Positive(t, held)
	require.Greater(t, newer, 60*blocks/2)
}
