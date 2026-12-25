package pledgeway_test

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/priceoracle/types"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
	"github.com/terra-money/core/v2/x/voteext/voteexttest"
)

// eVote is what one validator signs: a price, its time and its power then.
type eVote struct{ value, at, power int64 }

// eSign makes the validators report. A value of zero is no report.
func eSign(n *voteexttest.Network, votes []eVote) {
	for i, v := range n.Validators {
		v.Power, v.Absent, v.Observed.Observations.Quotes = votes[i].power, votes[i].power == 0, nil
		if votes[i].value > 0 {
			v.Observed.Observations.Quotes = eQuote(fmt.Sprint(votes[i].value), votes[i].at)
		}
	}
}

// eOmit hides votes of the last height, whatever the validator set is now.
func eOmit(t *testing.T, n *voteexttest.Network, hidden []bool) {
	n.Tamper = func(_ *voteexttest.Validator, txs [][]byte) [][]byte {
		n.Tamper = nil
		places := n.LastVotes()
		c, err := voteext.DecodeCommitted(txs[0], len(places))
		require.NoError(t, err)
		for i, v := range n.Validators {
			if hidden[i] {
				c.Votes[places[string(v.Address())]] = voteext.CommittedExtension{}
			}
		}
		tx, err := voteext.EncodeCommitted(c)
		require.NoError(t, err)
		return append([][]byte{tx}, txs[1:]...)
	}
}

func eAll(votes []eVote) *int64 {
	var powers, values []int64
	for _, v := range votes {
		powers, values = append(powers, v.power), append(values, v.value)
	}
	return eMedian(powers, values, func(int) bool { return true })
}

func eStored(t *testing.T, n *voteexttest.Network) types.Price {
	a := n.Validators[0].App
	p, _, err := a.Prices.Price(a.Committed(t).WithBlockTime(voteexttest.Time(n.Height)), "LUNA")
	require.NoError(t, err)
	return p
}

// A minority below a third reports what it likes, with near ties, and hides any
// votes in its own blocks. Others stay away, powers change, and validators come
// and go. Every block that shows a quorum has a new price that counts. It lies
// between the last one, while that is fresh, and the median of all votes, and
// else between honest reports.
func TestEHidingWithFalseReports(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	between, first, kept, ties := 0, 0, 0, 0
	for round := range 36 {
		size := []int{4, 7, 10}[round%3]
		powers := make([]int64, size)
		liar := make([]bool, size)
		for _, i := range r.Perm(size)[:(size-1)/3] {
			liar[i] = true
		}
		draw := func() {
			for {
				total, bad := int64(0), int64(0)
				for i := range powers {
					powers[i] = []int64{10, 1 + r.Int63n(40)}[round%2]
					if round%5 == 0 && r.Intn(6) == 0 {
						powers[i] = 0
					}
					if total += powers[i]; liar[i] {
						bad += powers[i]
					}
				}
				if bad*3 < total {
					return
				}
			}
		}
		draw()
		start := slices.Clone(powers)
		for i := range start {
			start[i] = max(start[i], 1)
		}
		feed := eFeed()
		// In half of the rounds the last price is soon too old.
		feed.StaleAfterBlocks, feed.StaleAfterSeconds = []uint32{20, 1}[round/3%2], 600
		n := eOracles(t, start, feed, eSource())
		price, last := int64(100_000), types.Price{}
		var signed []eVote
		for h := range 25 {
			// Validators join, leave and change their power between two blocks.
			if r.Intn(4) == 0 {
				draw()
			}
			price += r.Int63n(900) - 300
			before := int64(0)
			if h > 1 && !last.Value.IsNil() {
				before = last.Value.Int64()
			}
			votes := make([]eVote, size)
			lie := []int64{1, 1_000_000, price - 1, price + 1, price * 1_004 / 1_000, price * 97 / 100, before}[r.Intn(7)]
			for i := range votes {
				votes[i] = eVote{price + r.Int63n(3) - 1, voteexttest.Time(n.Height + 1).Unix(), powers[i]}
				switch {
				case liar[i]:
					votes[i].value = max(lie, 1)
				case r.Intn(5) == 0 && before > 0:
					votes[i].value = before
				case r.Intn(5) == 0:
					votes[i].value = price * 97 / 100
				}
			}
			eSign(n, votes)
			away := int64(0)
			for _, i := range r.Perm(size) {
				if r.Intn(5) == 0 && (away+powers[i])*3 < eTotal(votes) {
					n.Validators[i].Absent, votes[i].value, away = true, 0, away+powers[i]
				}
			}
			hidden := make([]bool, size)
			if h > 2 && liar[eProposer(n)] && r.Intn(4) > 0 {
				power := int64(0)
				for _, i := range r.Perm(size) {
					// Mostly it leaves a quorum.
					if signed[i].power > 0 && r.Intn(3) > 0 && (power+signed[i].power)*3 < eTotal(signed) {
						hidden[i], power = true, power+signed[i].power
					}
				}
				eOmit(t, n, hidden)
			}
			n.Next()
			require.Zero(t, n.Refused)
			if h == 0 {
				signed = votes
				continue
			}
			stored, now := eStored(t, n), eUsed(t, n)
			shown := slices.Clone(signed)
			low, high := int64(1_000_000), int64(0)
			for i, v := range signed {
				if hidden[i] {
					shown[i].value = 0
				}
				if !liar[i] && v.value > 0 && v.power > 0 {
					low, high = min(low, v.value), max(high, v.value)
				}
			}
			what := fmt.Sprintf("round %d, height %d, last %v, votes %v, hidden %v", round, n.Height, last, signed, hidden)
			fresh := !last.Value.IsNil() && feed.StateAt(last, n.Height, voteexttest.Time(n.Height).Unix()) == types.PriceState_PRICE_STATE_FRESH
			if eAll(shown) == nil {
				kept++
				require.Equal(t, last, stored, what)
				require.Equal(t, fresh, now > 0, what)
			} else {
				require.Equal(t, n.Height, stored.AppliedHeight, what)
				require.Equal(t, stored.Value.Int64(), now, what)
				right := *eAll(signed)
				if fresh {
					between++
					was := last.Value.Int64()
					require.GreaterOrEqual(t, now, min(was, right), what)
					require.LessOrEqual(t, now, max(was, right), what)
					if right-was < 2 && was-right < 2 {
						ties++
					}
				} else {
					first++
					require.GreaterOrEqual(t, now, low, what)
					require.LessOrEqual(t, now, high, what)
				}
			}
			last, signed = stored, votes
		}
		if round%10 == 0 {
			n.Replay()
		}
	}
	t.Logf("%d prices after a fresh one, %d nearly tied, %d without one, and %d blocks without a quorum", between, ties, first, kept)
	require.Greater(t, first, 20)
	require.Greater(t, kept, 20)
}

// eProposer is who makes the next block.
func eProposer(n *voteexttest.Network) int {
	for i := int(n.Height + 1); ; i++ {
		if at := i % len(n.Validators); !n.Validators[at].Absent {
			return at
		}
	}
}

func eTotal(votes []eVote) (sum int64) {
	for _, v := range votes {
		sum += v.power
	}
	return sum
}

// The price rises by 0.3% a block, and votes are hidden in every block or a
// validator is offline. The log says how far behind the price in use is.
func TestEFastMoveWithBadProposers(t *testing.T) {
	const blocks = 40
	for _, kind := range []string{"honest", "one offline", "the newest hidden", "the newest hidden, no quorum left"} {
		r := rand.New(rand.NewSource(3))
		feed := eFeed()
		feed.StaleAfterBlocks, feed.StaleAfterSeconds = 12, 60
		powers := []int64{25, 13, 13, 13, 12, 12, 12}
		n := eOracles(t, powers, feed, eSource())
		price, sum, worst, used, run, longest, last := 100_000.0, 0.0, 0.0, 0, 0, 0, int64(0)
		var signed []eVote
		for h := range blocks {
			at := voteexttest.Time(n.Height + 1).Unix()
			votes := make([]eVote, len(powers))
			for i := range votes {
				votes[i] = eVote{int64(price * (1 + r.NormFloat64()*0.0005)), at, powers[i]}
				// Some readers have the price from the block before.
				if r.Intn(4) == 0 {
					votes[i].value = int64(price / 1.003)
				}
			}
			eSign(n, votes)
			if kind == "one offline" {
				n.Validators[0].Absent = true
				votes[0].value = 0
			}
			if h > 2 && kind[:3] == "the" {
				order := []int{0, 1, 2, 3, 4, 5, 6}
				slices.SortStableFunc(order, func(a, b int) int { return int(signed[b].value - signed[a].value) })
				hidden, power := make([]bool, len(powers)), int64(0)
				for _, i := range order {
					if power += powers[i]; power*3 >= 100 && kind == "the newest hidden" {
						break
					}
					if hidden[i] = true; power*3 >= 100 {
						break
					}
				}
				eOmit(t, n, hidden)
			}
			n.Next()
			if h > 2 {
				right := eAll(signed)
				if kind == "one offline" {
					var values []int64
					for _, v := range signed {
						values = append(values, v.value)
					}
					right = eMedian(powers, values, func(int) bool { return true })
				}
				if now := eUsed(t, n); now == 0 {
					run++
					longest = max(longest, run)
				} else {
					run = 0
					used++
					sum += eDistance(now, *right)
					worst = max(worst, eDistance(now, *right))
					require.GreaterOrEqual(t, now, min(last, *right), kind)
					require.LessOrEqual(t, now, max(last, *right), kind)
					last = now
				}
			}
			signed, price = votes, price*1.003
		}
		t.Logf("%s: %d of %d blocks have a price, behind the median of all votes by %.1f bps on average and %.1f at most. Without one for %d blocks in a row at most",
			kind, used, blocks-3, sum/float64(max(used, 1)), worst, longest)
	}
}

// The readers have quotes of different ages. A proposer that hides two slow ones
// makes the new price look younger than what the honest majority reports next.
// The blocks after it hide nothing, so there the price follows the reports.
func TestEHidingDoesNotFreezeThePrice(t *testing.T) {
	const slow = 20
	lag := map[bool]float64{}
	frozen := map[bool]int{}
	for _, attack := range []bool{false, true} {
		feed := eFeed()
		feed.StaleAfterBlocks, feed.StaleAfterSeconds = 12, 60
		n := eOracles(t, []int64{10, 10, 10, 10, 10, 10, 10}, feed, eSource())
		price := func(h int64) int64 { return 100_000 + max(0, h-8)*400 }
		var signed []eVote
		for range 20 {
			h := n.Height + 1
			votes := make([]eVote, 7)
			for i := range votes {
				at := voteexttest.Time(h).Unix()
				if i < 4 {
					at -= slow
				}
				votes[i] = eVote{price(h), at, 10}
			}
			eSign(n, votes)
			if attack && h == 9 {
				eOmit(t, n, []bool{true, true, false, false, false, false, false})
			}
			n.Next()
			if h > 9 {
				if now := eUsed(t, n); now > 0 {
					lag[attack] = max(lag[attack], eDistance(now, *eAll(signed)))
				}
				if eStored(t, n).AppliedHeight != h {
					frozen[attack]++
				}
			}
			signed = votes
		}
	}
	t.Logf("honest: %d blocks without a new price, at most %.0f bps behind. After one block with hidden votes: %d and %.0f", frozen[false], lag[false], frozen[true], lag[true])
	require.LessOrEqual(t, lag[true], 50.3)
}

// The first price after a halt, and the first of a new version of a feed, come
// from a block with hidden votes. They are the median of the votes that are
// there, because the last price says nothing any more.
func TestEFirstPriceWithHiddenVotes(t *testing.T) {
	start := voteexttest.Start
	defer func() { voteexttest.Start = start }()
	equal := func(values ...int64) (out []eVote) {
		for _, v := range values {
			out = append(out, eVote{v, 0, 10})
		}
		return out
	}
	now := func(n *voteexttest.Network, votes []eVote) []eVote {
		for i := range votes {
			votes[i].at = voteexttest.Time(n.Height + 1).Unix()
		}
		return votes
	}
	for name, c := range map[string]struct {
		votes  []eVote
		hidden []bool
		used   int64
	}{
		"all agree":           {equal(12_000, 12_000, 12_000, 12_000, 12_000, 12_000, 12_000), []bool{true, true, false, false, false, false, false}, 12_000},
		"two prices":          {equal(12_000, 12_000, 12_000, 12_000, 11_000, 11_000, 11_000), []bool{true, true, false, false, false, false, false}, 11_000},
		"the last price lies": {equal(12_000, 12_000, 12_000, 12_000, 12_000, 10_000, 10_000), []bool{true, true, false, false, false, false, false}, 12_000},
	} {
		for _, kind := range []string{"halt", "new version"} {
			voteexttest.Start = start
			n := eOracles(t, []int64{10, 10, 10, 10, 10, 10, 10}, eFeed(), eSource())
			for range 4 {
				eSign(n, now(n, equal(10_000, 10_000, 10_000, 10_000, 10_000, 10_000, 10_000)))
				n.Next()
			}
			if kind == "halt" {
				voteexttest.Start = start.Add(6 * time.Hour)
			} else {
				a := n.Validators[0].App
				g, err := a.Prices.ExportGenesis(a.Committed(t))
				require.NoError(t, err)
				g.Feeds[0].Version = 2
				voteexttest.Authority = eAuthority()
				height := n.Height
				n = voteexttest.NewNetwork(t, voteexttest.Config{Powers: []int64{10, 10, 10, 10, 10, 10, 10}, EnableHeight: height + 1, InitialHeight: height + 1, Prices: g})
			}
			votes := now(n, slices.Clone(c.votes))
			eSign(n, votes)
			n.Next()
			require.Zero(t, eUsed(t, n), "%s, %s: nothing new is known yet", name, kind)
			eOmit(t, n, c.hidden)
			n.Next()
			used := eUsed(t, n)
			require.Equal(t, c.used, used, "%s, %s", name, kind)
			n.Next()
			t.Logf("%s, %s: %d, and then %d", name, kind, used, eUsed(t, n))
		}
	}
}
