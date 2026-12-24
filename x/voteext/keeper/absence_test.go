package keeper

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/voteext/types"
)

func absenceKeeper() (*Keeper, sdk.Context) {
	key := storetypes.NewKVStoreKey(types.StoreKey)
	k := NewKeeper(codec.NewProtoCodec(codectypes.NewInterfaceRegistry()), runtime.NewKVStoreService(key), nil)
	return k, testutil.DefaultContext(key, storetypes.NewTransientStoreKey("t"))
}

func member(i int, power int64) types.Validator {
	h := sha256.Sum256(binary.BigEndian.AppendUint64(nil, uint64(i)))
	return types.Validator{Address: h[:addressBytes], Power: power}
}

func TestAbsentAfterAThird(t *testing.T) {
	k, ctx := absenceKeeper()
	var set []types.Validator
	for i := range 7 {
		set = append(set, member(i, 10))
	}
	block := func(proposer int, set []types.Validator, missing ...int) int64 {
		m := make([]bool, len(set))
		for _, i := range missing {
			m[i] = true
		}
		unseen, err := k.Unseen(ctx, member(proposer, 0).Address, set, m)
		require.NoError(t, err)
		return unseen
	}
	require.EqualValues(t, 10, block(0, set, 6))
	require.EqualValues(t, 10, block(0, set, 6), "one proposer counts once")
	require.EqualValues(t, 20, block(1, set, 5, 6))
	require.EqualValues(t, 10, block(2, set, 5, 6), "three of seven missed the last one")
	require.EqualValues(t, 0, block(3, set, 5, 6))
	require.EqualValues(t, 10, block(3, set, 4), "each has its own count")
	require.EqualValues(t, 0, block(0, set), "nothing is missing")
	require.EqualValues(t, 0, block(2, set), "nothing is missing")
	require.EqualValues(t, 20, block(3, set, 5, 6), "a proposer's latest block counts")
	require.EqualValues(t, 0, block(4, set, 5, 6))
	require.EqualValues(t, 0, block(2, set, 5, 6))

	// Other powers and another order change nothing that is remembered.
	turned := []types.Validator{member(6, 5), member(5, 10), member(4, 10), member(3, 10), member(2, 10), member(1, 10), member(0, 10)}
	require.EqualValues(t, 0, block(9, turned, 0, 1), "nobody in the set proposed this")
	// Two of those who missed them leave, and somebody joins.
	other := []types.Validator{member(8, 10), member(6, 10), member(5, 10), member(3, 10), member(2, 10), member(1, 10), member(0, 10)}
	require.EqualValues(t, 0, block(9, other, 1, 2))
	other = []types.Validator{member(8, 10), member(6, 10), member(5, 10), member(3, 10), member(7, 10), member(10, 10), member(0, 10)}
	require.EqualValues(t, 20, block(9, other, 1, 2))
	require.EqualValues(t, 10, block(9, other, 0), "the new one was never missed")
	words, err := k.words(ctx)
	require.NoError(t, err)
	require.Len(t, words, 1)
	other[1].Power = 0
	require.EqualValues(t, 10, block(3, other, 1, 2), "no power is like not being in the set")
	other[1].Power = 10
	require.EqualValues(t, 20, block(9, other, 1, 2))
	// Those who come back have to be missed again.
	require.EqualValues(t, 20, block(9, set, 5, 6))
}

// The remembered state equals a plain list of who missed whom, and has at most
// one entry for each member, while validators come and go.
func TestMissingFollowsTheSet(t *testing.T) {
	r := rand.New(rand.NewSource(5))
	k, ctx := absenceKeeper()
	missed := map[int]map[int]bool{}
	var in []int
	for range 3_000 {
		if len(in) == 0 || r.Intn(10) == 0 {
			old := in
			in = r.Perm(20)[:1+r.Intn(19)]
			for _, i := range old {
				if !slices.Contains(in, i) {
					delete(missed, i)
					for _, m := range missed {
						delete(m, i)
					}
				}
			}
		}
		set, missing, total := make([]types.Validator, len(in)), make([]bool, len(in)), int64(0)
		for at, i := range in {
			set[at], missing[at] = member(i, 1+r.Int63n(30)), r.Intn(3) == 0
			total += set[at].Power
		}
		proposer := in[r.Intn(len(in))]
		missed[proposer] = map[int]bool{}
		for at, i := range in {
			if missing[at] {
				missed[proposer][i] = true
			}
		}
		want := int64(0)
		for at, i := range in {
			said := int64(0)
			for by, j := range in {
				if missed[j][i] {
					said += set[by].Power
				}
			}
			if missing[at] && said*3 <= total {
				want += set[at].Power
			}
		}
		got, err := k.Unseen(ctx, member(proposer, 0).Address, set, missing)
		require.NoError(t, err)
		require.Equal(t, want, got)
		words, err := k.words(ctx)
		require.NoError(t, err)
		require.LessOrEqual(t, len(words), len(in))
	}
}

// The worst case: every proposer missed somebody, a third is missing now, and
// every word changes. "new set" also moves all of them to other places.
func BenchmarkUnseen(b *testing.B) {
	for _, size := range []int{100, 150} {
		for _, changes := range []bool{false, true} {
			name := map[bool]string{false: "same set", true: "new set"}[changes]
			b.Run(fmt.Sprint(name, " ", size), func(b *testing.B) {
				k, ctx := absenceKeeper()
				set, missing := make([]types.Validator, size), make([]bool, size)
				for i := range set {
					set[i] = member(i, 100)
				}
				n := 0
				block := func() {
					for i := range missing {
						missing[i] = i%3 == n/size%3
					}
					if changes {
						set[0] = member(size+n%2, 100)
					}
					_, err := k.Unseen(ctx, set[n%size].Address, set, missing)
					require.NoError(b, err)
					n++
				}
				for range size {
					block()
				}
				for b.Loop() {
					block()
				}
			})
		}
	}
}
