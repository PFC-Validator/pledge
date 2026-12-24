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

// Validators that are known to be absent do not make a block harmless that shows
// too few votes. Two are away, and come back when the proposer hides them again
// together with a third one.
func TestNothingShownWithAbsentValidators(t *testing.T) {
	n := network(t, []int64{10, 10, 10, 10, 10, 10, 10}, feed("LUNA"))
	next := func(value string) types.PriceState {
		for _, v := range n.Validators {
			see(v, "LUNA", value, n.Height+1)
		}
		n.Next()
		_, state := price(t, n, "LUNA")
		return state
	}
	next("100")
	n.Validators[0].Absent, n.Validators[1].Absent = true, true
	for range 7 {
		next("100")
	}
	require.Equal(t, types.PriceState_PRICE_STATE_FRESH, next("100"))
	n.Tamper = func(_ *voteexttest.Validator, txs [][]byte) [][]byte { return txs[1:] }
	require.Equal(t, types.PriceState_PRICE_STATE_STALE, next("100"))
	n.Tamper = nil
	require.Equal(t, types.PriceState_PRICE_STATE_FRESH, next("100"))
	n.Validators[0].Absent, n.Validators[1].Absent = false, false
	next("100")
	next("50")
	hide(t, n, n.Validators[:3]...)
	require.Equal(t, types.PriceState_PRICE_STATE_STALE, next("50"))
	require.Equal(t, types.PriceState_PRICE_STATE_FRESH, next("50"))
	n.Replay()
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
		{"a wider limit", [3]string{"9925", "10000", "10075"}, 75, fresh},
		{"past a wider limit", [3]string{"9924", "10000", "10075"}, 75, stale},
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
		hide(t, n, n.Validators[len(c.seen):]...)
		n.Next()
		p, state := price(t, n, "LUNA")
		require.Equal(t, "10000", p.Value.String(), c.name)
		require.Equal(t, c.state, state, c.name)
		require.Zero(t, n.Refused, c.name)
		n.Replay()
	}
}

// hide makes the next proposer leave out the votes of some validators.
func hide(t *testing.T, n *voteexttest.Network, validators ...*voteexttest.Validator) {
	n.Tamper = func(_ *voteexttest.Validator, txs [][]byte) [][]byte {
		n.Tamper = nil
		committed, err := voteext.DecodeCommitted(txs[0], len(n.Validators))
		require.NoError(t, err)
		for _, v := range validators {
			committed.Votes[n.LastVotes()[string(v.Address())]] = voteext.CommittedExtension{}
		}
		tx, err := voteext.EncodeCommitted(committed)
		require.NoError(t, err)
		return append([][]byte{tx}, txs[1:]...)
	}
}

// With more than two thirds left, hidden votes cannot push the price past the
// median of all votes, and it does not count when they could have moved it far.
func TestHiddenVotesWithAQuorum(t *testing.T) {
	const fresh, stale = types.PriceState_PRICE_STATE_FRESH, types.PriceState_PRICE_STATE_STALE
	for _, c := range []struct {
		name   string
		seen   [7]string
		hidden []int
		value  string
		state  types.PriceState
	}{
		{"all votes", [7]string{"9960", "9960", "9960", "9970", "9980", "9980", "9980"}, nil, "9970", fresh},
		{"the highest hidden", [7]string{"9960", "9960", "9960", "9970", "9980", "9980", "9980"}, []int{5, 6}, "9970", fresh},
		{"the lowest hidden", [7]string{"9960", "9960", "9960", "9970", "9980", "9980", "9980"}, []int{0, 1}, "9980", fresh},
		{"no push past the last price", [7]string{"9960", "9960", "9960", "10000", "10000", "10000", "10000"}, []int{5, 6}, "10000", fresh},
		{"nor above it", [7]string{"10000", "10000", "10000", "10000", "10040", "10040", "10040"}, []int{0, 1}, "10000", fresh},
		{"the old price after a jump", [7]string{"10000", "10000", "10000", "10200", "10200", "10200", "10200"}, []int{5, 6}, "10000", stale},
		{"everyone moved", [7]string{"10200", "10200", "10200", "10200", "10200", "10200", "10200"}, []int{5, 6}, "10200", fresh},
	} {
		n := network(t, []int64{10, 10, 10, 10, 10, 10, 10}, feed("LUNA"))
		for range 2 {
			for _, v := range n.Validators {
				see(v, "LUNA", "10000", n.Height+1)
			}
			n.Next()
		}
		for i, v := range n.Validators {
			see(v, "LUNA", c.seen[i], n.Height+1)
		}
		n.Next()
		if len(c.hidden) > 0 {
			var validators []*voteexttest.Validator
			for _, i := range c.hidden {
				validators = append(validators, n.Validators[i])
			}
			hide(t, n, validators...)
		}
		n.Next()
		p, state := price(t, n, "LUNA")
		require.Equal(t, c.value, p.Value.String(), c.name)
		require.Equal(t, c.state, state, c.name)
		require.Zero(t, n.Refused, c.name)
		n.Replay()
	}
}

// A reader that fell back does not replace what its validator reported before.
// With a third of them the price ages until they caught up.
func TestReadersThatFellBack(t *testing.T) {
	for back, updates := range map[int]bool{2: true, 3: false, 7: false} {
		n := network(t, []int64{10, 10, 10, 10, 10, 10, 10}, feed("LUNA"))
		for h := int64(1); h <= 11; h++ {
			for i, v := range n.Validators {
				if h > 6 && i < back {
					see(v, "LUNA", "9000", h-4)
				} else {
					see(v, "LUNA", "10000", h)
				}
			}
			n.Next()
			if h != 10 {
				continue
			}
			// This block has the reports of height 9, where they are still behind.
			p, state := price(t, n, "LUNA")
			require.Equal(t, "10000", p.Value.String())
			if updates {
				require.Equal(t, h, p.AppliedHeight, "%d of 7 fell back", back)
			} else {
				require.EqualValues(t, 7, p.AppliedHeight, "%d of 7 fell back", back)
				require.Equal(t, types.PriceState_PRICE_STATE_FRESH, state)
			}
		}
		p, _ := price(t, n, "LUNA")
		require.EqualValues(t, 11, p.AppliedHeight, "%d of 7 caught up", back)
	}
}
