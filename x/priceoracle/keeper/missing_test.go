package keeper

import (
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

// votesOf is a feed whose blocks a test makes from values and from who is
// missing.
type votesOf struct {
	t      *testing.T
	k      *Keeper
	ctx    sdk.Context
	powers []int64
	// value is what each validator reports. Zero is no report.
	value []int64
}

func newVotesOf(t *testing.T, powers []int64) *votesOf {
	key := storetypes.NewKVStoreKey(types.StoreKey)
	v := &votesOf{
		t: t, k: NewKeeper(codec.NewProtoCodec(codectypes.NewInterfaceRegistry()), runtime.NewKVStoreService(key), "authority"),
		ctx:    testutil.DefaultContext(key, storetypes.NewTransientStoreKey("t")).WithBlockHeight(1).WithBlockTime(time.Unix(1_700_000_000, 0)),
		powers: powers, value: make([]int64, len(powers)),
	}
	feed := types.Feed{
		Id: "LUNA", Version: 1, Base: "LUNA", Quote: "USD", MinValue: sdkmath.NewInt(1), MaxValue: sdkmath.NewInt(1_000_000_000_000),
		MaxAgeSeconds: 60, MaxAheadSeconds: 5, StaleAfterBlocks: 12, StaleAfterSeconds: 60, ActivationHeight: 1, Source: "test",
	}
	require.NoError(t, v.k.InitGenesis(v.ctx, types.GenesisState{Params: types.DefaultParams(), Feeds: []types.Feed{feed}}))
	return v
}

// block applies the reports of those who are not missing, five seconds after the
// last block. It returns the price and whether it counts.
func (v *votesOf) block(missing []bool) (types.Price, bool) {
	now := v.ctx.BlockTime().Unix()
	votes := voteext.Votes{Height: v.ctx.BlockHeight(), SignedTime: now}
	for i, power := range v.powers {
		votes.TotalPower += power
		if missing[i] {
			votes.Unseen += power
		} else if v.value[i] > 0 {
			data, err := (&types.PriceSlot{Reports: []types.Report{{Feed: "LUNA", Version: 1, Value: sdkmath.NewInt(v.value[i]), ObservedAt: now}}}).Marshal()
			require.NoError(v.t, err)
			votes.Votes = append(votes.Votes, voteext.Vote{Validator: []byte{byte(i)}, Power: power, Data: data})
		}
	}
	v.ctx = v.ctx.WithBlockHeight(votes.Height + 1).WithBlockTime(v.ctx.BlockTime().Add(5 * time.Second)).WithEventManager(sdk.NewEventManager())
	require.NoError(v.t, v.k.Slot().Apply(v.ctx, votes))
	price, state, err := v.k.Price(v.ctx, "LUNA")
	require.NoError(v.t, err)
	return price, state == types.PriceState_PRICE_STATE_FRESH
}

// medianOf is the median of the values that count, or zero without any.
func medianOf(powers, values []int64, counts func(int) bool) int64 {
	var reports []report
	total := int64(0)
	for i, v := range values {
		if v > 0 && powers[i] > 0 && counts(i) {
			reports, total = append(reports, report{types.Report{Value: sdkmath.NewInt(v)}, powers[i]}), total+powers[i]
		}
	}
	if total == 0 {
		return 0
	}
	return weightedMedian(reports, total, value, compareInt).Int64()
}

// drawPowers returns random powers and a set with less than a third of them.
func drawPowers(r *rand.Rand, size int) (powers []int64, minority []bool) {
	total := int64(0)
	powers, minority = make([]int64, size), make([]bool, size)
	for i := range powers {
		powers[i] = 1 + r.Int63n([]int64{1, 40}[r.Intn(2)])
		total += powers[i]
	}
	sum := int64(0)
	for _, i := range r.Perm(size) {
		if (sum+powers[i])*3 < total {
			minority[i], sum = true, sum+powers[i]
		}
	}
	return powers, minority
}

// Votes are missing for any reason: a minority hides them or stays away, honest
// validators are slow or offline, and all of it at once. Powers change between
// blocks. A new price is always between the last one, while that counts, and the
// median of all votes, whatever the missing ones would have said. It is new and
// counts in every block with reports of more than two thirds.
func TestPriceIsBetweenTheLastAndAllVotes(t *testing.T) {
	r := rand.New(rand.NewSource(11))
	updated, moved, old := 0, 0, 0
	for range 300 {
		size := 4 + r.Intn(12)
		powers, minority := drawPowers(r, size)
		v := newVotesOf(t, powers)
		last := int64(0)
		center := int64(100_000)
		for range 60 {
			if r.Intn(10) == 0 {
				v.powers, minority = drawPowers(r, size)
			}
			center += r.Int63n(4_001) - 2_000
			lie := []int64{0, 1, 1_000_000_000, last, center * 97 / 100}[r.Intn(5)]
			missing := make([]bool, size)
			most := r.Intn(8)
			for i := range v.value {
				v.value[i] = center + r.Int63n([]int64{1, 50, 3_000}[r.Intn(3)])
				if minority[i] {
					v.value[i] = lie
				} else if r.Intn(20) == 0 {
					v.value[i] = 0
				}
				missing[i] = r.Intn(8) < most
			}
			total, shown := int64(0), int64(0)
			for i, p := range v.powers {
				if total += p; !missing[i] && v.value[i] > 0 {
					shown += p
				}
			}
			_, state, err := v.k.priceAt(v.ctx, "LUNA", v.ctx.BlockHeight()+1, v.ctx.BlockTime().Unix()+5)
			require.NoError(t, err)
			counts := state == types.PriceState_PRICE_STATE_FRESH
			price, ok := v.block(missing)
			if shown*3 <= total*2 {
				// The last price stays, and ages.
				if price.Value.IsNil() {
					continue
				}
				require.Equal(t, last, price.Value.Int64())
				require.Equal(t, counts, ok)
				old++
				continue
			}
			updated++
			require.True(t, ok)
			got := price.Value.Int64()
			// Those who are missing had a vote, or none, or another one.
			for range 4 {
				all := medianOf(v.powers, v.value, func(i int) bool { return !missing[i] || r.Intn(3) > 0 })
				if counts {
					require.True(t, got >= min(last, all) && got <= max(last, all), "%d is not from %d to %d", got, last, all)
				}
				for i := range v.value {
					if missing[i] {
						v.value[i] = 1 + r.Int63n(200_000)
					}
				}
			}
			if got != last {
				moved++
			}
			last = got
		}
	}
	t.Logf("%d new prices, %d of them moved, %d blocks with an older one", updated, moved, old)
	require.Greater(t, moved, 5_000)
	require.Greater(t, old, 1_000)
}

// In a block that hides no honest vote, a minority gains nothing by staying
// away. Whatever a missing vote leaves open, its owner could have reached by
// reporting it.
func TestStayingAwayIsNoBetterThanLying(t *testing.T) {
	r := rand.New(rand.NewSource(12))
	for range 20_000 {
		size := 4 + r.Intn(12)
		powers, minority := drawPowers(r, size)
		values := make([]int64, size)
		var there []report
		power, away := int64(0), int64(0)
		for i := range values {
			values[i] = 100 + r.Int63n(50)
			if minority[i] && r.Intn(2) == 0 {
				away += powers[i]
				continue
			}
			if minority[i] {
				values[i] = 1 + r.Int63n(300)
			}
			there, power = append(there, report{types.Report{Value: sdkmath.NewInt(values[i])}, powers[i]}), power+powers[i]
		}
		reach := func(lie int64) int64 {
			told := slices.Clone(values)
			for i := range told {
				if minority[i] {
					told[i] = lie
				}
			}
			return medianOf(powers, told, func(int) bool { return true })
		}
		low, high := medianRange(there, power, away)
		require.GreaterOrEqual(t, low.Int64(), reach(1))
		require.LessOrEqual(t, high.Int64(), reach(1_000))
		require.True(t, reach(1) >= 100 && reach(1_000) < 150, "between honest reports")
	}
}

// How far the price in use can be above what the market and the honest readers
// say, when a third of the power less one unit works for that. Prices of honest
// sources are apart, or the market falls by 20% in a minute.
func TestHowFarThePriceTrails(t *testing.T) {
	const start, top = 20, 1_000_000
	fall := func(now int64) int64 { return top - top/5*min(max(now, 0), 60)/60 }
	apart := func(bps int64) func(int, int, int64) int64 {
		return func(i, honest int, _ int64) int64 {
			if i*2 < honest {
				return top - top*bps/10_000
			}
			return top
		}
	}
	flat := func(int64) int64 { return top }
	for _, c := range []struct {
		name   string
		reader func(i, honest int, now int64) int64
		market func(int64) int64
		// away and turns are the most that the price may be off, in basis points
		// of the median of honest reports: when the minority is missing or lies,
		// and when 2 or 33 of its own blocks in a row hide votes too.
		away, few, many int64
	}{
		{"sources 0.6% apart", apart(60), flat, 61, 61, 61},
		{"sources 3% apart", apart(300), flat, 310, 310, 310},
		{"20% down in a minute, new quotes", func(_, _ int, now int64) int64 { return fall(now) }, fall, 0, 420, 2_500},
		{"20% down in a minute, each reads every 30 seconds", func(i, honest int, now int64) int64 {
			return fall(now - (now+3_000+int64(i)*30/int64(honest))%30)
		}, fall, 370, 750, 2_500},
	} {
		for _, size := range []int{7, 100} {
			run := map[int]int{7: 2, 100: 33}[size]
			for _, tactic := range []string{"nobody misbehaves", "away", "lies", "lies and hides"} {
				bad := (size - 1) / 3
				if tactic == "nobody misbehaves" {
					bad = 0
				}
				powers := make([]int64, size)
				for i := range powers {
					powers[i] = 1
				}
				off, behind := int64(0), int64(0)
				// The turns of the minority come at any time of the fall.
				for first := int64(start); first < start+14; first++ {
					v, last := newVotesOf(t, powers), int64(top)
					for h := range int64(start + 60) {
						now := (h - start) * 5
						honest := make([]int64, 0, size)
						missing := make([]bool, size)
						for i := range v.value {
							if i < bad {
								// The last price or more, which holds it up.
								v.value[i], missing[i] = max(last, top), tactic == "away" && h > 2
								continue
							}
							v.value[i] = c.reader(i-bad, size-bad, now)
							honest = append(honest, v.value[i])
						}
						if own := h >= first && h < first+int64(run); own && tactic == "lies and hides" {
							order := make([]int, 0, size)
							for i := bad; i < size; i++ {
								order = append(order, i)
							}
							slices.SortStableFunc(order, func(a, b int) int { return int(v.value[a] - v.value[b]) })
							for _, i := range order[:(size-1)/3] {
								missing[i] = true
							}
						}
						price, ok := v.block(missing)
						if h < 2 {
							continue
						}
						require.True(t, ok)
						last = price.Value.Int64()
						slices.Sort(honest)
						right, market := honest[(len(honest)-1)/2], c.market(now+5)
						off = max(off, int64(math.Ceil(float64(last-right)*10_000/float64(right))))
						behind = max(behind, (last-market)*10_000/last)
					}
				}
				most := map[string]int64{"nobody misbehaves": 0, "away": c.away, "lies": c.away, "lies and hides": c.few}[tactic]
				if tactic == "lies and hides" && size == 100 {
					most = c.many
				}
				t.Logf("%s, %d validators, a third %s: at most %.2f%% above the median of honest reports, and the market at most %.1f%% below the price", c.name, size, tactic, float64(off)/100, float64(behind)/100)
				require.LessOrEqual(t, off, most)
			}
		}
	}
}
