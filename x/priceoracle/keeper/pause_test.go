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
	voteextkeeper "github.com/terra-money/core/v2/x/voteext/keeper"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
)

// pauses is a validator set whose proposers take turns by power, as in CometBFT.
type pauses struct {
	t        *testing.T
	k        *Keeper
	votes    *voteextkeeper.Keeper
	ctx      sdk.Context
	height   int64
	set      []voteext.Validator
	total    int64
	priority []int64
	// value is what each validator reports. Zero is no report.
	value []int64
}

func newPauses(t *testing.T, powers []int64) *pauses {
	keys := storetypes.NewKVStoreKeys(types.StoreKey, voteext.StoreKey)
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	p := &pauses{
		t: t, k: NewKeeper(cdc, runtime.NewKVStoreService(keys[types.StoreKey]), "authority"),
		votes:  voteextkeeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[voteext.StoreKey]), nil),
		ctx:    testutil.DefaultContextWithKeys(keys, nil, nil).WithBlockHeight(1).WithBlockTime(time.Unix(1_700_000_000, 0)),
		height: 1, priority: make([]int64, len(powers)), value: make([]int64, len(powers)),
	}
	feed := types.Feed{
		Id: "LUNA", Version: 1, Base: "LUNA", Quote: "USD", MinValue: sdkmath.NewInt(1), MaxValue: sdkmath.NewInt(1_000_000_000_000),
		MaxAgeSeconds: 60, MaxAheadSeconds: 5, StaleAfterBlocks: 12, StaleAfterSeconds: 60, ActivationHeight: 1, Source: "test",
	}
	require.NoError(t, p.k.InitGenesis(p.ctx, types.GenesisState{Params: types.DefaultParams(), Feeds: []types.Feed{feed}}))
	for i, power := range powers {
		p.set = append(p.set, voteext.Validator{Address: address(1, i), Power: power})
		p.total += power
	}
	return p
}

func address(set, i int) []byte {
	a := make([]byte, 20)
	a[0], a[1] = byte(i), byte(set)
	return a
}

// proposer returns the next block's proposer.
func (p *pauses) proposer() int {
	next := 0
	for i, v := range p.set {
		if p.priority[i] += v.Power; p.priority[i] > p.priority[next] {
			next = i
		}
	}
	p.priority[next] -= p.total
	return next
}

// block applies the reports of the validators that it shows, and returns the
// price if it counts.
func (p *pauses) block(proposer int, shows func(int) bool) (types.Price, bool) {
	now := p.ctx.BlockTime().Unix()
	votes := voteext.Votes{Height: p.height, SignedTime: now, TotalPower: p.total, Proposer: p.set[proposer].Address, Validators: p.set}
	missing := make([]bool, len(p.set))
	for i, v := range p.set {
		if missing[i] = !shows(i); missing[i] {
			continue
		}
		if p.value[i] > 0 {
			data, err := (&types.PriceSlot{Reports: []types.Report{{Feed: "LUNA", Version: 1, Value: sdkmath.NewInt(p.value[i]), ObservedAt: now}}}).Marshal()
			require.NoError(p.t, err)
			votes.Votes = append(votes.Votes, voteext.Vote{Validator: v.Address, Power: v.Power, Data: data})
		}
	}
	p.apply(votes, missing)
	price, state, err := p.k.Price(p.ctx, "LUNA")
	require.NoError(p.t, err)
	return price, state == types.PriceState_PRICE_STATE_FRESH
}

// empty is a block without any extension. Its commit still tells who was away.
func (p *pauses) empty(proposer int, away []bool) {
	p.apply(voteext.Votes{Height: p.height, SignedTime: p.ctx.BlockTime().Unix(), TotalPower: p.total, Unseen: p.total, Proposer: p.set[proposer].Address, Validators: p.set}, away)
	_, state, err := p.k.Price(p.ctx, "LUNA")
	require.NoError(p.t, err)
	require.NotEqual(p.t, types.PriceState_PRICE_STATE_FRESH, state)
}

func (p *pauses) apply(votes voteext.Votes, missing []bool) {
	p.height++
	p.ctx = p.ctx.WithBlockHeight(p.height).WithBlockTime(p.ctx.BlockTime().Add(5 * time.Second)).WithEventManager(sdk.NewEventManager())
	unseen, err := p.votes.Unseen(p.ctx, votes.Proposer, votes.Validators, missing)
	require.NoError(p.t, err)
	if votes.Unseen == 0 {
		votes.Unseen = unseen
	}
	require.NoError(p.t, p.k.Slot().Apply(p.ctx, votes))
}

// split picks nearly a third of the power, the biggest or the smallest first.
func (p *pauses) split(biggest bool) (liar []bool) {
	liar = make([]bool, len(p.set))
	order := make([]int, len(p.set))
	for i := range order {
		order[i] = i
	}
	if !biggest {
		slices.Reverse(order)
	}
	sum := int64(0)
	for _, i := range order {
		if (sum+p.set[i].Power)*3 < p.total {
			liar[i], sum = true, sum+p.set[i].Power
		}
	}
	return liar
}

func powersOf(size int, uneven bool) (powers []int64) {
	for i := range size {
		power := int64(100)
		if uneven {
			// The first has twenty times the power of the last.
			power = int64(2_000 * math.Pow(20, -float64(i)/float64(size-1)))
		}
		powers = append(powers, power)
	}
	return powers
}

// Less than a third of the power keeps away or hides votes to stop the price,
// while the honest sources are 0.6% apart. The pause ends when proposers with
// more than a third of the power have left the same open.
func TestPauseEnds(t *testing.T) {
	for _, size := range []int{7, 100} {
		for _, uneven := range []bool{false, true} {
			for _, tactic := range []string{
				"away for good", "away, and nothing in own blocks", "away for others, and nothing in own blocks", "away for some proposers", "back once in a while", "one at a time",
			} {
				longest, stopped, all, bound := 0, 0, 0, 0
				for _, biggest := range []bool{false, true} {
					p := newPauses(t, powersOf(size, uneven))
					liar := p.split(biggest)
					var liars []int
					low := int64(0)
					for i := range p.value {
						if liar[i] {
							liars = append(liars, i)
						}
						// A bit more than a quarter of the power has the lower source.
						if p.value[i] = 100_600; !liar[i] && low*4 <= p.total {
							p.value[i], low = 100_000, low+p.set[i].Power
						}
					}
					// The liars show themselves to all but these proposers.
					chosen, sum := make([]bool, size), int64(0)
					for i, v := range p.set {
						if !liar[i] && (sum+v.Power)*3 <= p.total {
							chosen[i], sum = true, sum+v.Power
						}
					}
					var schedule []int
					inRow := 0
					for h := range 12 * size {
						proposer := p.proposer()
						schedule = append(schedule, proposer)
						away := slices.Clone(liar)
						switch {
						case h < 2, tactic == "away for some proposers" && !chosen[proposer],
							tactic == "back once in a while" && h/size%3 == 2,
							tactic == "away for others, and nothing in own blocks" && liar[proposer]:
							clear(away)
						case tactic == "one at a time":
							// Each is away for few proposers. The others report what
							// makes the missing one decide.
							clear(away)
							one := liars[proposer%len(liars)]
							away[one] = true
							sum := low
							for _, i := range liars {
								if p.value[i] = 100_600; i != one && sum*2 < p.total-2*p.set[one].Power {
									p.value[i], sum = 100_000, sum+p.set[i].Power
								}
							}
						}
						ok := false
						if h >= 2 && liar[proposer] && (tactic == "away, and nothing in own blocks" || tactic == "away for others, and nothing in own blocks") {
							p.empty(proposer, away)
						} else {
							var price types.Price
							if price, ok = p.block(proposer, func(i int) bool { return !away[i] }); ok {
								require.True(t, price.Value.GTE(sdkmath.NewInt(100_000)) && price.Value.LTE(sdkmath.NewInt(100_600)))
							}
						}
						if all++; ok {
							inRow = 0
						} else {
							stopped++
							inRow++
						}
						longest = max(longest, inRow)
					}
					bound = max(bound, p.longestRun(schedule, liar))
				}
				t.Logf("%d validators, uneven %v, %s: %d blocks in a row without a price, %d of %d. No tactic can do more than %d", size, uneven, tactic, longest, stopped, all, bound)
				require.LessOrEqual(t, longest, bound)
			}
		}
	}
}

// longestRun is the longest run of blocks from proposers that have at most a
// third of the power together, and of the minority's own blocks after it. Those
// can always be without a quorum. An honest block is not held after such a run.
func (p *pauses) longestRun(schedule []int, liar []bool) (longest int) {
	for from := range schedule {
		seen, sum := map[int]bool{}, int64(0)
		for to := from; to < len(schedule); to++ {
			if i := schedule[to]; !seen[i] {
				seen[i], sum = true, sum+p.set[i].Power
			}
			if sum*3 > p.total && !liar[schedule[to]] {
				break
			}
			longest = max(longest, to-from+1)
		}
	}
	return longest
}

// While honest validators show each other's votes, the minority cannot end the
// protection against its own hiding. A used price is then within the limit.
func TestMinorityAloneCannotMakeHiddenVotesUsual(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	for _, size := range []int{7, 100} {
		p := newPauses(t, powersOf(size, false))
		liar := p.split(true)
		held := 0
		for h := range 10 * size {
			for i := range p.value {
				p.value[i] = 100_000
				if i%2 == 0 {
					p.value[i] = 103_000
				}
			}
			proposer := p.proposer()
			all := slices.Sorted(slices.Values(p.value))[(size-1)/2]
			hidden, some := p.split(r.Intn(2) == 0), r.Intn(3)
			price, ok := p.block(proposer, func(i int) bool { return h < 2 || !liar[proposer] || some == 0 || !hidden[i] })
			if !ok {
				held++
				require.True(t, liar[proposer])
				continue
			}
			require.Equal(t, all, price.Value.Int64())
		}
		require.Positive(t, held)
	}
}

// A minority hides votes in its own blocks, is away for some honest proposers so
// that this looks usual, reports anything, and comes back. A price that counts
// lies between the last one and that of all votes that were there.
func TestHidingNeverMovesThePrice(t *testing.T) {
	r := rand.New(rand.NewSource(11))
	after := 0
	for round := range 60 {
		size := []int{7, 10, 31}[round%3]
		p := newPauses(t, powersOf(size, round%2 == 0))
		liar := p.split(round%4 < 2)
		last := int64(0)
		for h := range 200 {
			proposer := p.proposer()
			away, outliers := h > 2 && !liar[proposer] && r.Intn(size) == 0, r.Intn(size/2)
			hidden, sum := make([]bool, size), int64(0)
			for _, i := range r.Perm(size) {
				p.value[i] = 100_000
				if liar[i] {
					p.value[i] = []int64{1, 97_000, 100_000, 1_000_000}[r.Intn(4)]
				} else if outliers > 0 {
					p.value[i], outliers = 97_000, outliers-1
				}
				if away && liar[i] || h > 2 && liar[proposer] && !liar[i] && (sum+p.set[i].Power)*3 < p.total {
					hidden[i], sum = true, sum+p.set[i].Power
				}
			}
			price, ok := p.block(proposer, func(i int) bool { return !hidden[i] })
			var there []report
			power := int64(0)
			for i, v := range p.set {
				if !away || !liar[i] {
					there, power = append(there, report{types.Report{Value: sdkmath.NewInt(p.value[i])}, v.Power}), power+v.Power
				}
			}
			all := weightedMedian(there, power, value, compareInt).Int64()
			if got := price.Value.Int64(); h > 0 {
				require.True(t, got >= min(last, all) && got <= max(last, all), "round %d, block %d: %d is not from %d to %d", round, h, got, last, all)
				if ok && sum > 0 {
					after++
				}
			}
			last = price.Value.Int64()
		}
	}
	require.Positive(t, after)
}

// Only validators of the present set have a word, and a new chain starts anew.
func TestWideWordsAreBounded(t *testing.T) {
	p := newPauses(t, powersOf(7, false))
	for i := range p.value {
		p.value[i] = 100_000 + int64(i%2)*3_000
	}
	away := func(i int) bool { return i > 1 }
	for range 2 {
		p.block(p.proposer(), away)
	}
	words := func() int {
		it, err := p.k.Wide.Iterate(p.ctx, nil)
		require.NoError(t, err)
		keys, err := it.Keys()
		require.NoError(t, err)
		return len(keys)
	}
	require.Equal(t, 2, words())
	for i := range p.set {
		p.set[i].Address = address(2, i)
	}
	_, ok := p.block(0, away)
	require.False(t, ok, "the new validators have not said it yet")
	require.Equal(t, 1, words())

	// The held price does not count on the new chain either.
	g, err := p.k.ExportGenesis(p.ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"LUNA"}, g.Held)
	other := newPauses(t, powersOf(7, false))
	ctx := other.ctx.WithBlockHeight(p.height).WithBlockTime(p.ctx.BlockTime())
	require.NoError(t, other.k.InitGenesis(ctx, *g))
	again, err := other.k.ExportGenesis(ctx)
	require.NoError(t, err)
	require.Equal(t, g, again)
	_, state, err := other.k.Price(ctx.WithBlockHeight(p.height+1), "LUNA")
	require.NoError(t, err)
	require.Equal(t, types.PriceState_PRICE_STATE_STALE, state)
	for _, held := range [][]string{{"OSMO"}, {"LUNA", "LUNA"}} {
		g.Held = held
		require.Error(t, g.Validate())
	}
}

// A price that did not count in its block does not count later, also when the
// next block was held without a new price.
func TestHeldPriceStaysHeld(t *testing.T) {
	p := newPauses(t, powersOf(10, false))
	report := func(values ...int64) { copy(p.value, values) }
	report(100, 100, 100, 100, 100, 100, 100, 100, 100, 100)
	all, away := func(int) bool { return true }, func(i int) bool { return i < 7 }
	_, ok := p.block(0, all)
	require.True(t, ok)
	report(100, 100, 100, 103, 103, 103, 103, 100, 100, 100)
	_, ok = p.block(1, away)
	require.False(t, ok)
	p.value[6] = 0
	_, ok = p.block(2, away)
	require.False(t, ok)
	// Everyone is here again, but too many have no quote.
	p.value[7], p.value[8], p.value[9] = 0, 0, 0
	_, ok = p.block(3, all)
	require.False(t, ok)
	report(103, 103, 103, 103, 103, 103, 103)
	_, ok = p.block(4, all)
	require.True(t, ok)
}
