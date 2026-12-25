package pledgeway_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/voteext/voteexttest"
)

// eStall is what a minority of three in ten reached with false times. fresh is
// the longest run of blocks that kept using one price, idle the longest run
// without a new one, and behind how far the price in use was from the one that
// the same chain has without the minority, in bps.
type eStall struct {
	fresh, idle, updates, unusable, blocks int
	behind                                 float64
}

func (s eStall) String() string {
	return fmt.Sprintf("%d of %d blocks have a new price, %d in a row have none, %d of them still use the old one, at most %.0f bps behind, and %d blocks have no usable price",
		s.updates, s.blocks, s.idle, s.fresh, s.behind, s.unusable)
}

// eStallRun shows every vote in every block. age is how old the quote of an
// honest validator is in the block of a height.
func eStallRun(t *testing.T, staleBlocks, staleSeconds uint32, blocks int, lies bool, age func(validator int, height int64) int64) (out []int64, s eStall) {
	const honest, all = 7, 10
	feed := eFeed()
	feed.StaleAfterBlocks, feed.StaleAfterSeconds = staleBlocks, staleSeconds
	powers := make([]int64, all)
	for i := range powers {
		powers[i] = 10
	}
	n := eOracles(t, powers, feed, eSource())
	start := voteexttest.Time(1).Unix()
	price := func(at int64) int64 { return 500_000 + (at-start)*300 }
	fresh, idle, last := 0, 0, int64(0)
	for range blocks {
		h := n.Height + 1
		now := voteexttest.Time(h).Unix()
		votes, times := make([]eVote, all), []int64{}
		for i := range honest {
			at := now - age(i, h)
			votes[i] = eVote{price(at), at, 10}
			if at > now+5-60 {
				times = append(times, at)
			}
		}
		// These votes count in the next block. The minority says old times when that
		// keeps the price that is recorded, and else the youngest time.
		at := now
		if lies {
			if at = now - 50; eMiddle(times, at) >= last {
				at = now + 5
			}
			last = max(last, eMiddle(times, at))
		}
		for i := honest; i < all; i++ {
			votes[i] = eVote{price(now), at, 10}
		}
		eSign(n, votes)
		n.Next()
		require.Zero(t, n.Refused)
		if h < 3 {
			out = append(out, 0)
			continue
		}
		s.blocks++
		used := eUsed(t, n)
		if out = append(out, used); used == 0 {
			s.unusable++
		}
		if eStored(t, n).AppliedHeight == h {
			s.updates++
			fresh, idle = 0, 0
			continue
		}
		idle++
		if used > 0 {
			fresh++
		}
		s.idle, s.fresh = max(s.idle, idle), max(s.fresh, fresh)
	}
	return out, s
}

// eMiddle is the median of the honest times and three that say at.
func eMiddle(honest []int64, at int64) int64 {
	all := append(slices.Clone(honest), at, at, at)
	slices.Sort(all)
	return all[(len(all)-1)/2]
}

// Three of ten validators report false times. With a quorum in every block,
// every block still has a new price, however old some honest quotes are.
func TestEFalseTimesStall(t *testing.T) {
	// Two of the seven honest readers have older quotes.
	apart := func(seconds int64) func(int, int64) int64 {
		return func(i int, _ int64) int64 {
			if i < 2 {
				return seconds
			}
			return 0
		}
	}
	worst := 0
	for _, c := range []struct {
		name                      string
		staleBlocks, staleSeconds uint32
		age                       func(int, int64) int64
	}{
		{"all quotes are new", 12, 60, apart(0)},
		{"5 seconds apart", 12, 60, apart(5)},
		{"10 seconds apart", 12, 60, apart(10)},
		{"20 seconds apart", 12, 60, apart(20)},
		{"20 seconds apart, the feed of the other tests", 4, 30, apart(20)},
		{"40 seconds apart", 12, 60, apart(40)},
		{"50 seconds apart", 12, 60, apart(50)},
		{"each reader reads every 30 seconds at its own time", 12, 60, func(i int, h int64) int64 { return (h*5 + int64(i)*4) % 30 }},
		{"two readers stop for good", 12, 60, func(i int, h int64) int64 {
			if i < 2 && h > 12 {
				return (h - 12) * 5
			}
			return 0
		}},
	} {
		right, honest := eStallRun(t, c.staleBlocks, c.staleSeconds, 60, false, c.age)
		used, s := eStallRun(t, c.staleBlocks, c.staleSeconds, 60, true, c.age)
		for i := range used {
			if used[i] > 0 && right[i] > 0 {
				s.behind = max(s.behind, eDistance(used[i], right[i]))
			}
		}
		t.Logf("%s, nobody lies: %s", c.name, honest)
		t.Logf("%s, three lie: %s", c.name, s)
		worst = max(worst, s.idle)
	}
	require.Zero(t, worst)
}
