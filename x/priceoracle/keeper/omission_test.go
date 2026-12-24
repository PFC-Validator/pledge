package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/priceoracle/types"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
	"github.com/terra-money/core/v2/x/voteext/voteexttest"
)

// A proposer cannot trade on the last price by hiding the new one. That price
// does not count in its block, and the next block has the new one.
func TestProposerHidesPrices(t *testing.T) {
	const fresh, stale = types.PriceState_PRICE_STATE_FRESH, types.PriceState_PRICE_STATE_STALE
	for name, hidden := range map[string]int{"everything": 0, "one vote too many": 2} {
		n := network(t, []int64{10, 10, 10, 10}, feed("LUNA"))
		at := func(value string) {
			for _, v := range n.Validators {
				see(v, "LUNA", value, n.Height+1)
			}
			n.Next()
		}
		at("100")
		at("50")
		p, state := price(t, n, "LUNA")
		require.Equal(t, "100", p.Value.String())
		require.Equal(t, fresh, state)
		n.Tamper = func(_ *voteexttest.Validator, txs [][]byte) [][]byte {
			n.Tamper = nil
			if hidden == 0 {
				return txs[1:]
			}
			c, err := voteext.DecodeCommitted(txs[0], 4)
			require.NoError(t, err)
			for i := range hidden {
				c.Votes[i] = voteext.CommittedExtension{}
			}
			tx, err := voteext.EncodeCommitted(c)
			require.NoError(t, err)
			return append([][]byte{tx}, txs[1:]...)
		}
		at("50")
		p, state = price(t, n, "LUNA")
		require.Equal(t, "100", p.Value.String(), name)
		require.Equal(t, stale, state, name)
		at("50")
		p, state = price(t, n, "LUNA")
		require.Equal(t, "50", p.Value.String(), name)
		require.Equal(t, fresh, state, name)
		require.Zero(t, n.Refused)

		// Everyone sees that the readers are silent. The price ages as before.
		for _, v := range n.Validators {
			v.Observed.Observations.Quotes = nil
		}
		n.Next()
		n.Next()
		_, state = price(t, n, "LUNA")
		require.Equal(t, fresh, state, name)
		n.Replay()
	}
}

// Without vote extensions in the consensus parameters no block hides anything.
func TestNothingIsHeldWithoutExtensions(t *testing.T) {
	n := network(t, []int64{10, 10, 10, 10}, feed("LUNA"))
	for range 2 {
		for _, v := range n.Validators {
			see(v, "LUNA", "100", n.Height+1)
		}
		n.Next()
	}
	a := n.Validators[0].App
	g, err := a.Prices.ExportGenesis(a.Committed(t))
	require.NoError(t, err)
	off := voteexttest.NewNetwork(t, voteexttest.Config{Powers: []int64{10, 10, 10, 10}, InitialHeight: n.Height + 1, Prices: g})
	for range 2 {
		off.Next()
		_, state := price(t, off, "LUNA")
		require.Equal(t, types.PriceState_PRICE_STATE_FRESH, state)
	}
}

// Missing votes that could not move the price far do not stop trading. Two of
// five are missing, so the lowest and the highest report seen are the limits.
func TestMissingVotesThatDoNotMatter(t *testing.T) {
	const fresh, stale = types.PriceState_PRICE_STATE_FRESH, types.PriceState_PRICE_STATE_STALE
	for _, c := range []struct {
		name  string
		seen  [3]string
		limit uint32
		state types.PriceState
	}{
		{"the same", [3]string{"10000", "10000", "10000"}, 0, fresh},
		{"at the limit", [3]string{"9950", "10000", "10050"}, 0, fresh},
		{"one could make it lower", [3]string{"9949", "10000", "10000"}, 0, stale},
		{"one could make it higher", [3]string{"10000", "10000", "10051"}, 0, stale},
		{"all moved", [3]string{"10051", "10051", "10051"}, 0, stale},
		{"a wider limit", [3]string{"9900", "10000", "10100"}, 100, fresh},
		{"past a wider limit", [3]string{"9899", "10000", "10100"}, 100, stale},
		{"a narrow limit", [3]string{"9998", "10000", "10000"}, 1, stale},
	} {
		f := feed("LUNA")
		f.HiddenMoveBps = c.limit
		n := network(t, []int64{10, 10, 10, 10, 10}, f)
		for range 2 {
			for _, v := range n.Validators {
				see(v, "LUNA", "10000", n.Height+1)
			}
			n.Next()
		}
		for i, v := range n.Validators {
			if i < len(c.seen) {
				see(v, "LUNA", c.seen[i], n.Height+1)
			}
		}
		n.Next()
		n.Tamper = func(_ *voteexttest.Validator, txs [][]byte) [][]byte {
			n.Tamper = nil
			committed, err := voteext.DecodeCommitted(txs[0], 5)
			require.NoError(t, err)
			for _, v := range n.Validators[len(c.seen):] {
				committed.Votes[n.LastVotes()[string(v.Address())]] = voteext.CommittedExtension{}
			}
			tx, err := voteext.EncodeCommitted(committed)
			require.NoError(t, err)
			return append([][]byte{tx}, txs[1:]...)
		}
		n.Next()
		p, state := price(t, n, "LUNA")
		require.Equal(t, "10000", p.Value.String(), c.name)
		require.Equal(t, c.state, state, c.name)
		require.Zero(t, n.Refused, c.name)
		n.Replay()
	}
}
