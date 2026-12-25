package voteexttest_test

import (
	"crypto/sha256"
	"fmt"
	"math"
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	listkeeper "github.com/terra-money/core/v2/x/listoracle/keeper"
	listtypes "github.com/terra-money/core/v2/x/listoracle/types"
	pricekeeper "github.com/terra-money/core/v2/x/priceoracle/keeper"
	pricetypes "github.com/terra-money/core/v2/x/priceoracle/types"
	"github.com/terra-money/core/v2/x/voteext/observe"
	"github.com/terra-money/core/v2/x/voteext/types"
	"github.com/terra-money/core/v2/x/voteext/voteexttest"
)

// ordinary is a chain on which nobody lies. Shares are of blocks, and of power
// for offline.
type ordinary struct {
	powers []int64
	// offline is the power that never votes. missed is how often another
	// validator's precommit comes too late for the commit.
	offline, missed float64
	// failing readers have nothing. late ones have the price from 20 seconds
	// ago and the list from before. Either lasts ten blocks on average.
	failing, late float64
}

// shares says in what part of the blocks something did not count: by age or by
// a newer publication alone, and with the rule about hidden votes.
type shares struct{ priceBefore, priceAfter, listBefore, listAfter float64 }

func (s shares) String() string {
	return fmt.Sprintf("price %.2f%% -> %.2f%%, list %.2f%% -> %.2f%%", s.priceBefore*100, s.priceAfter*100, s.listBefore*100, s.listAfter*100)
}

// run makes the modules' own slots report and apply for one chain. The price
// moves by 0.03% a block, which is 75% a year with blocks of 5 seconds, and
// jumps by up to 2% every 400 blocks. Readers differ by 0.05%. A new list comes
// out every 500 blocks, and readers see it within four.
func (o ordinary) run(t *testing.T, seed int64, blocks int) shares {
	const feed, source, network = "LUNA", "test/ofac", "cosmos:Pledgeway-1"
	r := rand.New(rand.NewSource(seed))
	keys := storetypes.NewKVStoreKeys(pricetypes.StoreKey, listtypes.StoreKey)
	ctx := testutil.DefaultContextWithKeys(keys, storetypes.NewTransientStoreKeys("t"), nil).WithBlockHeight(1).WithBlockTime(voteexttest.Time(1))
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	// Each validator remembers what it reported, so each has its own keeper.
	validators, sources := make([]*pricekeeper.Keeper, len(o.powers)), make([]*voteexttest.Observed, len(o.powers))
	for i := range validators {
		validators[i] = pricekeeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[pricetypes.StoreKey]), voteexttest.Authority)
		sources[i] = &voteexttest.Observed{}
		validators[i].SetObservations(sources[i])
	}
	prices := validators[0]
	lists := listkeeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[listtypes.StoreKey]), voteexttest.Authority)
	f := pricetypes.Feed{
		Id: feed, Version: 1, Base: "LUNA", Quote: "USD", Decimals: 6, MinValue: sdkmath.NewInt(1), MaxValue: sdkmath.NewInt(1_000_000_000_000),
		MaxAgeSeconds: 60, MaxAheadSeconds: 5, StaleAfterBlocks: 12, StaleAfterSeconds: 60, ActivationHeight: 1, Source: "test", Simulated: true,
	}
	require.NoError(t, prices.InitGenesis(ctx, pricetypes.GenesisState{Params: pricetypes.DefaultParams(), Feeds: []pricetypes.Feed{f}}))
	g := listtypes.DefaultGenesis()
	g.Params.LocalNetwork = network
	s := listtypes.Source{Id: source, Version: 1, Parser: "test/1", Networks: []string{network}, StaleAfterBlocks: 100, ActivationHeight: 1, Simulated: true, MaxReadAgeSeconds: 60}
	g.Sources = []listtypes.Source{s}
	require.NoError(t, lists.InitGenesis(ctx, *g))

	total := int64(0)
	for _, p := range o.powers {
		total += p
	}
	// The validators that are offline for good are the ones closest to the
	// wanted share, smallest first.
	offline, down := make([]bool, len(o.powers)), int64(0)
	for i := len(o.powers) - 1; i >= 0; i-- {
		if float64(down+o.powers[i]) <= o.offline*float64(total)*1.05 {
			offline[i], down = true, down+o.powers[i]
		}
	}
	const failing, late, episode = 1, 2, 10.0
	state := make([]int, len(o.powers))
	publication, published := uint64(1), int64(1)
	value := []float64{100}
	delay := make([]int64, len(o.powers))
	var out shares
	for h := int64(1); h <= int64(blocks); h++ {
		// The validators sign at h.
		ctx = ctx.WithBlockHeight(h).WithBlockTime(voteexttest.Time(h))
		if h%500 == 0 {
			publication, published = publication+1, h
			for i := range delay {
				delay[i] = r.Int63n(4)
			}
		}
		next := value[len(value)-1] * math.Exp(r.NormFloat64()*0.0003)
		if h%400 == 0 {
			next *= 1 + (r.Float64()-0.5)*0.04
		}
		value = append(value, next)
		priceVotes := types.Votes{Height: h, SignedTime: voteexttest.Time(h).Unix(), TotalPower: total}
		listVotes, said := priceVotes, map[[2]int64][]byte{}
		for i, power := range o.powers {
			switch {
			case state[i] != 0 && r.Float64() < 1/episode:
				state[i] = 0
			case state[i] == 0:
				// Start as often as keeps the wanted share.
				healthy := 1 - o.failing - o.late
				if x := r.Float64(); x < o.failing/healthy/episode {
					state[i] = failing
				} else if x < (o.failing+o.late)/healthy/episode {
					state[i] = late
				}
			}
			if offline[i] || r.Float64() < o.missed {
				priceVotes.Unseen += power
				listVotes.Unseen += power
				continue
			}
			if state[i] == failing {
				continue
			}
			read, seen := h, publication
			if state[i] == late {
				read = max(0, h-4)
			}
			if seen > 1 && (h < published+delay[i] || state[i] == late && h < published+20) {
				seen--
			}
			at := voteexttest.Time(max(1, read)).Unix()
			name := fmt.Sprint("wallet", seen)
			address, digest := sha256.Sum256([]byte(name)), sha256.Sum256(fmt.Append(nil, seen))
			seenBy := &voteexttest.Observed{Observations: observe.Observations{
				Quotes: []observe.Quote{{Source: "test", Base: "LUNA", Quote: "USD", Price: fmt.Sprintf("%.6f", value[read]*(1+r.NormFloat64()*0.0005)), ObservedAt: at, Simulated: true}},
				Lists: []observe.List{{Source: source, Parser: "test/1", Publication: seen, Digest: digest[:], ReadAt: at, Simulated: true,
					Records: []observe.Record{{Network: network, Address: address[:20], ID: name, Category: "c"}}}},
			}}
			sources[i].Observations = seenBy.Observations
			lists.SetObservations(seenBy)
			validator := []byte{byte(i >> 8), byte(i)}
			data, err := validators[i].Slot().Extend(ctx)
			require.NoError(t, err)
			priceVotes.Votes = append(priceVotes.Votes, types.Vote{Validator: validator, Power: power, Data: data})
			// Readers of the same list say the same.
			view := [2]int64{int64(seen), at}
			data, ok := said[view]
			if !ok {
				data, err = lists.Slot().Extend(ctx)
				require.NoError(t, err)
				said[view] = data
			}
			if len(data) > 0 {
				listVotes.Votes = append(listVotes.Votes, types.Vote{Validator: validator, Power: power, Data: data})
			}
		}
		// The next block applies that.
		ctx = ctx.WithBlockHeight(h + 1).WithBlockTime(voteexttest.Time(h + 1)).WithEventManager(sdk.NewEventManager())
		require.NoError(t, prices.Slot().Apply(ctx, priceVotes))
		require.NoError(t, lists.Slot().Apply(ctx, listVotes))
		if h < 20 {
			continue
		}
		p, now, err := prices.Price(ctx, feed)
		require.NoError(t, err)
		if f.StateAt(p, h+1, ctx.BlockTime().Unix()) != pricetypes.PriceState_PRICE_STATE_FRESH {
			out.priceBefore++
		}
		if now != pricetypes.PriceState_PRICE_STATE_FRESH {
			out.priceAfter++
		}
		res, err := listkeeper.NewQueryServerImpl(lists).GetSourceStatus(ctx, &listtypes.QueryGetSourceStatusRequest{Source: source})
		require.NoError(t, err)
		if c := res.LastComplete; c.Updating || !c.FreshAt(s, h+1, ctx.BlockTime().Unix()) {
			out.listBefore++
		}
		if res.Coverage != listtypes.Coverage_COVERAGE_COMPLETE {
			out.listAfter++
		}
	}
	n := float64(blocks - 19)
	return shares{out.priceBefore / n, out.priceAfter / n, out.listBefore / n, out.listAfter / n}
}

// uneven gives each validator a fixed part less than the one before.
func uneven(validators int, ratio float64) (powers []int64) {
	for i := range validators {
		powers = append(powers, int64(1_000_000*math.Pow(ratio, float64(i))))
	}
	return powers
}

// In how many blocks payments and trades have to wait although nobody attacks,
// because validators are offline or their readers fail. The rules about hidden
// votes must add little to what age and new publications cause.
func TestOrdinaryLife(t *testing.T) {
	const seeds = 5
	for _, c := range []struct {
		name   string
		powers []int64
	}{
		{"7, the largest has 28%", []int64{28, 20, 15, 13, 11, 8, 5}},
		{"7, the largest has 31%", []int64{31, 21, 15, 12, 9, 7, 5}},
		{"7, equal but one", []int64{16, 16, 16, 16, 16, 15, 5}},
		{"100, the largest has 5%", uneven(100, 0.95)},
		{"100, the largest has 10%", uneven(100, 0.9)},
	} {
		blocks := 2000
		if len(c.powers) > 7 {
			blocks = 600
		}
		var mean, worst shares
		for seed := range int64(seeds) {
			got := ordinary{c.powers, 0.05, 0.01, 0.05, 0.025}.run(t, seed+1, blocks)
			for _, of := range []struct{ got, mean, worst *float64 }{
				{&got.priceBefore, &mean.priceBefore, &worst.priceBefore}, {&got.priceAfter, &mean.priceAfter, &worst.priceAfter},
				{&got.listBefore, &mean.listBefore, &worst.listBefore}, {&got.listAfter, &mean.listAfter, &worst.listAfter},
			} {
				*of.mean += *of.got / seeds
				*of.worst = max(*of.worst, *of.got)
			}
			require.Less(t, got.priceAfter-got.priceBefore, 0.01, "%s, seed %d", c.name, seed+1)
			require.Less(t, got.listAfter-got.listBefore, 0.01, "%s, seed %d", c.name, seed+1)
		}
		t.Logf("%s: 5%% offline, 5%% failing, 2.5%% late: mean %s; worst %s", c.name, mean, worst)
		require.Less(t, mean.priceAfter-mean.priceBefore, 0.005, c.name)
		require.Less(t, mean.listAfter-mean.listBefore, 0.005, c.name)
	}
}
