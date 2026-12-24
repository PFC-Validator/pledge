package pledgeway_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	pricetypes "github.com/terra-money/core/v2/x/priceoracle/types"
	"github.com/terra-money/core/v2/x/voteext/voteexttest"
)

// eMedian is the price that these reports give: the first value at which half
// of their power is reached. Nil without more than two thirds of the power.
func eMedian(powers []int64, values []int64, counts func(int) bool) *int64 {
	order, total, power := []int{}, int64(0), int64(0)
	for i, p := range powers {
		if total += p; values[i] > 0 && counts(i) {
			order, power = append(order, i), power+p
		}
	}
	if power*3 <= total*2 {
		return nil
	}
	slices.SortStableFunc(order, func(a, b int) int { return int(values[a] - values[b]) })
	sum := int64(0)
	for _, i := range order {
		if sum += powers[i]; sum*2 >= power {
			return &values[i]
		}
	}
	return nil
}

// eDistance is how far two prices are apart, in hundredths of a percent of the
// second.
func eDistance(used, right int64) float64 {
	return float64(max(used-right, right-used)) * 10_000 / float64(right)
}

// eUsed is the price that modules may use now, or zero.
func eUsed(t *testing.T, n *voteexttest.Network) int64 {
	a := n.Validators[0].App
	p, state, err := a.Prices.Price(a.Committed(t).WithBlockTime(voteexttest.Time(n.Height)), "LUNA")
	require.NoError(t, err)
	if state != pricetypes.PriceState_PRICE_STATE_FRESH {
		return 0
	}
	return p.Value.Int64()
}

func eRead(n *voteexttest.Network, values []int64) {
	for i, v := range n.Validators {
		v.Observed.Observations.Quotes = nil
		if values[i] > 0 {
			v.Observed.Observations.Quotes = eQuote(fmt.Sprint(values[i]), voteexttest.Time(n.Height+1).Unix())
		}
	}
}

// The price moved by 2%, and four of seven readers saw it. A proposer that
// hides two of the four keeps the last price in its own block. The next one
// shows them.
func TestEHiddenVotesWithAQuorumLeft(t *testing.T) {
	n := eOracles(t, []int64{10, 10, 10, 10, 10, 10, 10}, eFeed(), eSource())
	for range 4 {
		eRead(n, []int64{10_000, 10_000, 10_000, 10_000, 10_000, 10_000, 10_000})
		n.Next()
	}
	eRead(n, []int64{10_200, 10_200, 10_200, 10_200, 10_000, 10_000, 10_000})
	n.Next()
	n.Tamper = func(_ *voteexttest.Validator, txs [][]byte) [][]byte {
		n.Tamper = nil
		return eHide(t, n, txs, func(i int) bool { return i < 2 })
	}
	n.Next()
	require.EqualValues(t, 10_000, eUsed(t, n))
	n.Next()
	require.EqualValues(t, 10_200, eUsed(t, n))
}
