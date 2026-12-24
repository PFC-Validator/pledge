package keeper

import (
	"fmt"
	"math"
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

// A third of the power less one unit works together against everyone else. It
// reports false times and prices, is silent or absent, and hides votes when it
// proposes. The price moves fast in one direction, and honest quotes have
// different ages. Whatever it does, every block that hides nothing has a new
// price that lies between honest reports. So the longest time without one is the
// longest run of its own blocks.
func TestMinorityCannotHoldBackThePrice(t *testing.T) {
	const rounds, blocks, seconds = 72, 600, 5
	start := time.Unix(1_700_000_000, 0).UTC()
	feed := types.Feed{
		Id: "LUNA", Version: 1, Base: "LUNA", Quote: "USD", MinValue: sdkmath.NewInt(1), MaxValue: sdkmath.NewInt(1_000_000_000_000),
		MaxAgeSeconds: 60, MaxAheadSeconds: 5, StaleAfterBlocks: 12, StaleAfterSeconds: 60, ActivationHeight: 1, Source: "test", Simulated: true,
	}
	r := rand.New(rand.NewSource(1))
	type result struct {
		blocks, hidden, held, heldInFull int
		stall, usedOld, ownRun           int
		worst, sum, worstInFull          float64
		used                             int
	}
	results := map[int64]*result{0: {}, 20: {}, 50: {}}
	for round := range rounds {
		apart := []int64{0, 20, 50}[round%3]
		out := results[apart]
		size := []int{4, 7, 10, 25}[round/3%4]
		powers, total := make([]int64, size), int64(0)
		for i := range powers {
			powers[i] = []int64{10, 1 + r.Int63n(40)}[round/12%2]
			total += powers[i]
		}
		liar, bad := make([]bool, size), int64(0)
		for _, i := range r.Perm(size) {
			if (bad+powers[i])*3 < total {
				liar[i], bad = true, bad+powers[i]
			}
		}
		set := make([]voteext.Validator, size)
		for i := range set {
			set[i] = voteext.Validator{Address: []byte{byte(i)}, Power: powers[i]}
		}
		age, every := make([]int64, size), make([]int64, size)
		for i := range age {
			age[i] = []int64{0, r.Int63n(apart + 1), apart}[r.Intn(3)]
			every[i] = []int64{1, 5, max(1, apart/2)}[r.Intn(3)]
		}
		key := storetypes.NewKVStoreKey(types.StoreKey)
		ctx := testutil.DefaultContext(key, storetypes.NewTransientStoreKey("t")).WithBlockHeight(1).WithBlockTime(start)
		k := NewKeeper(codec.NewProtoCodec(codectypes.NewInterfaceRegistry()), runtime.NewKVStoreService(key), "authority")
		require.NoError(t, k.InitGenesis(ctx, types.GenesisState{Params: types.DefaultParams(), Feeds: []types.Feed{feed}}))
		up := round/3%2 == 0
		value := func(at int64) sdkmath.Int {
			// 0.3% a block, one way.
			steps := float64(at-start.Unix()+100) * 0.0006
			if up {
				return sdkmath.NewInt(int64(1e6 * math.Exp(steps)))
			}
			return sdkmath.NewInt(int64(1e11 * math.Exp(-steps/4)))
		}
		var last types.Price
		youngest, stall, usedOld, ownRun := int64(0), 0, 0, 0
		tactic := 0
		for h := int64(1); h < blocks; h++ {
			now := start.Unix() + h*seconds
			if h%20 == 1 {
				tactic = r.Intn(6)
			}
			lie := tactic
			if tactic == 5 {
				lie = r.Intn(5)
			}
			proposer := 0
			for turn := r.Int63n(total); turn >= powers[proposer]; proposer++ {
				turn -= powers[proposer]
			}
			hides := h > 1 && liar[proposer]
			var honest, shown []report
			votes := voteext.Votes{Height: h, SignedTime: now, TotalPower: total, Proposer: set[proposer].Address, Validators: set}
			honestPower, hiddenPower := int64(0), int64(0)
			hideAll := r.Intn(4) == 0
			for _, i := range r.Perm(size) {
				at := now - age[i]
				// An older quote would not count any more.
				at = max(at-at%every[i], now-54)
				p := report{types.Report{Feed: feed.Id, Version: 1, Value: value(at), ObservedAt: at}, powers[i]}
				if !liar[i] {
					honest, honestPower = append(honest, p), honestPower+p.power
					youngest = max(youngest, at)
					if hides && (hideAll || (hiddenPower+p.power)*3 < total && r.Intn(3) > 0) {
						hiddenPower += p.power
						votes.Unseen += p.power
						continue
					}
				} else {
					old := value(now - 60)
					switch lie {
					case 0:
						// Young and old times in turn, always with an old price.
						p.Value, p.ObservedAt = old, now+seconds+5
						if h%int64(2+round%9) != 0 {
							p.ObservedAt = now - 50
						}
					case 1:
						p.Value = []sdkmath.Int{sdkmath.OneInt(), sdkmath.NewInt(1_000_000_000_000)}[r.Intn(2)]
					case 2:
						// Absent, which looks like a hidden vote.
						votes.Unseen += p.power
						continue
					case 3:
						votes.Votes = append(votes.Votes, voteext.Vote{Validator: []byte{byte(i)}, Power: p.power})
						continue
					case 4:
						p.ObservedAt = now - 100 + r.Int63n(150)
						if last.Value.IsNil() {
							break
						}
						p.Value = last.Value
					}
				}
				shown = append(shown, p)
				data, err := (&types.PriceSlot{Reports: []types.Report{p.Report}}).Marshal()
				require.NoError(t, err)
				votes.Votes = append(votes.Votes, voteext.Vote{Validator: []byte{byte(i)}, Power: p.power, Data: data})
			}
			ctx = ctx.WithBlockHeight(h + 1).WithBlockTime(start.Add(time.Duration(h+1) * seconds * time.Second)).WithEventManager(sdk.NewEventManager())
			require.NoError(t, k.Slot().Apply(ctx, votes))
			before := last
			var state types.PriceState
			var err error
			last, state, err = k.Price(ctx, feed.Id)
			require.NoError(t, err)
			fresh := state == types.PriceState_PRICE_STATE_FRESH
			what := fmt.Sprintf("round %d, height %d, reports %v", round, h+1, shown)

			out.blocks++
			byValue := func(r report) sdkmath.Int { return r.Value }
			slices.SortFunc(honest, func(a, b report) int { return compareInt(a.Value, b.Value) })
			if hides {
				out.hidden++
				ownRun++
			} else {
				ownRun = 0
				require.Equal(t, h+1, last.AppliedHeight, what)
				require.True(t, last.Value.GTE(honest[0].Value) && last.Value.LTE(honest[len(honest)-1].Value), what)
				if votes.Unseen == 0 {
					require.True(t, fresh, what)
				}
			}
			require.GreaterOrEqual(t, last.ObservedAt, before.ObservedAt, what)
			require.LessOrEqual(t, last.ObservedAt, youngest, what)
			if last.AppliedHeight == h+1 {
				stall, usedOld = 0, 0
			} else {
				stall++
				if fresh {
					usedOld++
				}
			}
			require.LessOrEqual(t, stall, ownRun, what)
			out.stall, out.usedOld, out.ownRun = max(out.stall, stall), max(out.usedOld, usedOld), max(out.ownRun, ownRun)
			if !fresh {
				out.held++
				if !hides {
					out.heldInFull++
				}
				continue
			}
			right := weightedMedian(honest, honestPower, byValue, compareInt)
			lag := math.Abs(float64(last.Value.Int64())/float64(right.Int64())-1) * 100
			out.used++
			out.sum += lag
			out.worst = max(out.worst, lag)
			if !hides && votes.Unseen == 0 {
				out.worstInFull = max(out.worstInFull, lag)
			}
		}
	}
	for _, apart := range []int64{0, 20, 50} {
		o := results[apart]
		t.Logf("honest quotes up to %d seconds apart: %d blocks, %d hide votes. At most %d blocks in a row without a new price, %d of them with the old one in use, in a run of %d of the minority's own blocks. %d blocks without a usable price, %d of them hide nothing. Off the honest median by %.2f%% on average, %.2f%% at most, and %.2f%% when every vote is there",
			apart, o.blocks, o.hidden, o.stall, o.usedOld, o.ownRun, o.held, o.heldInFull, o.sum/float64(o.used), o.worst, o.worstInFull)
	}
}
