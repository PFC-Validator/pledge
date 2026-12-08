package liquidstaking

import (
	"math/big"
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	distrkeeper "github.com/cosmos/cosmos-sdk/x/distribution/keeper"
	"github.com/stretchr/testify/require"
)

func TestAllocationUsesStableBoundedRoster(t *testing.T) {
	a, b, c := sdk.ValAddress{1}, sdk.ValAddress{2}, sdk.ValAddress{3}
	roster := []Target{{c, 1}, {a, 2}, {b, 1}}
	k, err := NewKeeper(nil, nil, distrkeeper.Keeper{}, roster)
	require.NoError(t, err)
	roster[1].Validator[0] = 4 // changing caller-owned input cannot redirect stake
	require.Equal(t, sdk.ValAddress{1}, k.targets[0].Validator)
	for _, tc := range []struct {
		amount int64
		want   []int64
	}{
		{1, []int64{1, 0, 0}},
		{2, []int64{2, 0, 0}},
		{3, []int64{2, 1, 0}},
		{100, []int64{50, 25, 25}},
	} {
		got := k.allocate(math.NewInt(tc.amount))
		for i := range got {
			require.EqualValues(t, tc.want[i], got[i].Int64())
		}
	}
	for _, invalid := range [][]Target{nil, {{b, 1}, {b, 2}}, {{a, 0}}, {{nil, 1}}, make([]Target, MaxTargets+1)} {
		_, err := NewKeeper(nil, nil, distrkeeper.Keeper{}, invalid)
		require.Error(t, err)
	}
}

func TestQuoteRetainsFractionalBackingAndRefusesInconsistentSupply(t *testing.T) {
	// A valuation rounded down to 10 would wrongly issue one share for this deposit.
	_, err := quote(math.NewInt(1), math.NewInt(10), big.NewRat(21, 2))
	require.Error(t, err)
	_, err = quote(math.OneInt(), math.OneInt(), new(big.Rat))
	require.Error(t, err)
	_, err = quote(math.OneInt(), math.ZeroInt(), big.NewRat(1, 1))
	require.Error(t, err)

	// An individually valid issuance can still overflow the total bank supply.
	max := math.NewIntFromBigInt(new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1)))
	_, err = quote(math.OneInt(), max, new(big.Rat).SetInt(max.BigInt()))
	require.Error(t, err)
}
