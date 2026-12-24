package pledgeway_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/voteext/voteexttest"
)

// Validators 7 to 9 of ten hide honest votes in their own blocks while honest
// quotes are 3% apart. Before that they stay away once, or an honest proposer
// has not received two honest votes in time. Neither lets them make a price that
// is not between the last one and the median of all votes.
func TestEHidingAfterAMissedVote(t *testing.T) {
	const right, outlier = 100_000, 97_000
	for _, c := range []struct {
		name         string
		away, hidden []int
	}{
		{"the minority stays away once", []int{7, 8, 9}, []int{4, 5, 6}},
		{"honest votes were late once", []int{5, 6}, []int{5, 6}},
	} {
		for turn := range int64(10) {
			feed := eFeed()
			feed.StaleAfterBlocks, feed.StaleAfterSeconds = 20, 600
			powers := make([]int64, 10)
			for i := range powers {
				powers[i] = 10
			}
			n := eOracles(t, powers, feed, eSource())
			var signed []eVote
			last := int64(0)
			for h := int64(1); h <= 45; h++ {
				votes := make([]eVote, 10)
				for i := range votes {
					votes[i] = eVote{right, voteexttest.Time(h).Unix(), 10}
					if i == 0 || i == 1 && h < 24 || i >= 7 && h >= 24 {
						votes[i].value = outlier
					}
				}
				eSign(n, votes)
				if h == 13+turn {
					for _, i := range c.away {
						n.Validators[i].Absent, votes[i].value = true, 0
					}
				}
				if h > 10 && eProposer(n) >= 7 {
					hidden := make([]bool, 10)
					for _, i := range c.hidden {
						hidden[i] = true
					}
					eOmit(t, n, hidden)
				}
				n.Next()
				require.Zero(t, n.Refused)
				if h > 2 {
					all, used := *eAll(signed), eUsed(t, n)
					require.GreaterOrEqual(t, used, min(last, all), "%s, at %d, height %d", c.name, 13+turn, h)
					require.LessOrEqual(t, used, max(last, all), "%s, at %d, height %d", c.name, 13+turn, h)
				}
				if signed = votes; h > 1 {
					last = eStored(t, n).Value.Int64()
				}
			}
		}
	}
}
