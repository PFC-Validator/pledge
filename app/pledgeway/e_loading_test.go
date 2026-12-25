package pledgeway_test

import (
	"bytes"
	"fmt"
	"math/rand"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cometbft/cometbft/crypto/ed25519"
	cmttypes "github.com/cometbft/cometbft/types"
	"github.com/stretchr/testify/require"

	listtypes "github.com/terra-money/core/v2/x/listoracle/types"
	policy "github.com/terra-money/core/v2/x/policy/types"
	pricetypes "github.com/terra-money/core/v2/x/priceoracle/types"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
	"github.com/terra-money/core/v2/x/voteext/voteexttest"
)

// ePayload lets a test change what a proposer brings for the wallet lists. The
// function gets nil when it brings nothing, and returns nil to drop it.
func ePayload(t *testing.T, n *voteexttest.Network, change func(proposer *voteexttest.Validator, p *listtypes.Payload) *listtypes.Payload) {
	n.Tamper = func(proposer *voteexttest.Validator, txs [][]byte) [][]byte {
		if len(txs) == 0 || !voteext.IsCommitted(txs[0]) {
			return txs
		}
		c, err := voteext.DecodeCommitted(txs[0], len(n.Validators))
		require.NoError(t, err)
		var p *listtypes.Payload
		if len(c.Payloads) > 0 {
			p = &listtypes.Payload{}
			require.NoError(t, p.Unmarshal(c.Payloads[0].Data))
		}
		p = change(proposer, p)
		c.Payloads = nil
		if p != nil {
			data, err := p.Marshal()
			require.NoError(t, err)
			c.Payloads = []voteext.SlotData{{Slot: voteext.SlotWallets, Version: 1, Data: data}}
		}
		tx, err := voteext.EncodeCommitted(c)
		require.NoError(t, err)
		return append([][]byte{tx}, txs[1:]...)
	}
}

func eFree(t *testing.T, n *voteexttest.Network, wallet string) bool {
	f := eFind(t, n, wallet, 0)
	return f.Fresh && f.Verdict != policy.Verdict_VERDICT_BLOCK
}

// eCopies hands every validator one list, with this block's time.
func eCopies(n *voteexttest.Network, publication uint64, wallets ...string) {
	l := eListed(n, publication, wallets...)
	for _, v := range n.Validators {
		v.Observed.Observations.Lists = l
	}
}

// From the block after more than two thirds of the power read a list with a
// wallet, no block pays it. Two of seven validators lie in their votes and in
// their proposals. When the publications stop, the list becomes current.
func TestENoReportedWalletIsFreeToBePaid(t *testing.T) {
	counts, slowest := map[string]int{}, 0
	for seed := range int64(3) {
		r := rand.New(rand.NewSource(seed))
		n := eOracles(t, []int64{10, 10, 10, 10, 10, 10, 10}, eFeed(), eSource())
		// Little room, so that a load takes several proposers.
		n.MaxTxBytes = 60_000
		evil := map[string]bool{string(n.Validators[0].Address()): true, string(n.Validators[3].Address()): true}
		for _, i := range []int{0, 3} {
			n.Validators[i].Forge = func(h int64, honest []byte) []byte {
				report := listtypes.SourceReport{Source: eList, Version: 1, Publication: uint64(1 + r.Intn(8)), Evidence: make([]byte, 32)}
				switch r.Intn(5) {
				case 0:
					return honest
				case 1:
					report.Batch = &listtypes.Batch{Index: uint64(r.Intn(400)), Changes: uint32(1 + r.Intn(400)), Hash: make([]byte, 32)}
				case 2:
					report.Complete, report.ConfirmedIndex = true, uint64(r.Intn(400))
				case 3:
					return nil
				}
				data, err := (&listtypes.WalletSlot{Reports: []listtypes.SourceReport{report}}).Marshal()
				require.NoError(t, err)
				return eForge(t, h, voteext.SlotData{Slot: voteext.SlotWallets, Version: 1, Data: data})
			}
		}
		ePayload(t, n, func(proposer *voteexttest.Validator, p *listtypes.Payload) *listtypes.Payload {
			if p == nil || !evil[string(proposer.Address())] {
				return p
			}
			chunks := p.Sources[0].Chunks
			first := &chunks[0]
			switch r.Intn(6) {
			case 0:
				counts["withheld"]++
				return nil
			case 1:
				counts["one chunk only"]++
				p.Sources[0].Chunks = chunks[:1]
			case 2:
				counts["part of a chunk"]++
				first.Changes = first.Changes[:len(first.Changes)/2]
			case 3:
				counts["another wallet"]++
				first.Changes[0].Address = bytes.Clone(eWallet("victim"))
			case 4:
				counts["another order"]++
				if last := len(first.Changes) - 1; last > 0 {
					first.Changes[0], first.Changes[last] = first.Changes[last], first.Changes[0]
				}
			default:
				counts["without an end"]++
				for len(p.Sources[0].Chunks) < 16 && p.Size() < 25_000 {
					p.Sources[0].Chunks = append(p.Sources[0].Chunks, *first)
				}
			}
			return p
		})

		lists := [][]string{nil, {"w0"}}
		reads := make([]int, len(n.Validators))
		see := func() {
			for i, v := range n.Validators {
				if reads[i] < len(lists)-1 && r.Intn(3) > 0 {
					reads[i]++
				}
				if reads[i] > 0 {
					v.Observed.Observations.Lists = eListed(n, uint64(reads[i]), lists[reads[i]]...)
				}
			}
		}
		watched, next := []string{"w0"}, 1
		for range 60 {
			if r.Intn(8) == 0 && len(lists) < 9 {
				var kept []string
				for _, w := range lists[len(lists)-1] {
					if r.Intn(4) > 0 {
						kept = append(kept, w)
					}
				}
				size := []int{1, 5, 40, 600, 1500}[r.Intn(5)]
				for range size {
					kept = append(kept, fmt.Sprint("w", next))
					next++
				}
				lists = append(lists, kept)
				watched = append(watched, kept[len(kept)-1], kept[len(kept)-size], kept[len(kept)-size/2-1])
			}
			see()
			reported := map[string]int64{}
			for i, v := range n.Validators {
				if reads[i] == 0 || evil[string(v.Address())] {
					continue
				}
				on := map[string]bool{}
				for _, w := range lists[reads[i]] {
					on[w] = true
				}
				for w := range on {
					reported[w] += v.Power
				}
			}
			n.Next()
			n.Next()
			for _, w := range watched {
				if reported[w]*3 > 70*2 {
					counts["looked"]++
					require.False(t, eFree(t, n, w), "seed %d, height %d: %s was reported by %d of 70", seed, n.Height, w, reported[w])
				}
			}
			require.Equal(t, policy.Verdict_VERDICT_UNSPECIFIED, eFind(t, n, "victim", 0).Verdict)
		}
		blocks := 0
		for ; !eFind(t, n, "someone", 0).Fresh || reads[1] < len(lists)-1; blocks++ {
			require.Less(t, blocks, 60, "seed %d: the list does not become current", seed)
			see()
			n.Next()
		}
		slowest = max(slowest, blocks)
		counts["refused proposals"] += n.Refused
		require.Equal(t, n.Validators[0].App.LastCommitID().Hash, n.Replay().LastCommitID().Hash)
	}
	t.Logf("%v, current again after at most %d blocks", counts, slowest)
}

// One proposer leaves the reports out of its own block. All validators have
// said that the wallet is listed now, and this block pays it.
func TestEProposerThatLeavesTheReportsOut(t *testing.T) {
	n := eOracles(t, []int64{10, 10, 10, 10}, eFeed(), eSource())
	eCopies(n, 1, "old")
	for range 4 {
		n.Next()
	}
	require.True(t, eFree(t, n, "new"))
	eCopies(n, 2, "old", "new")
	n.Next()
	n.Tamper = func(_ *voteexttest.Validator, txs [][]byte) [][]byte { return txs[1:] }
	n.Next()
	free := eFree(t, n, "new")
	n.Tamper = nil
	n.Next()
	require.False(t, eFree(t, n, "new"), "the next proposer ends it")
	require.False(t, free, "all reported the wallet, and the block of one proposer can pay it")
}

// eHide takes these validators' votes out of a proposal, or all of them.
func eHide(t *testing.T, n *voteexttest.Network, txs [][]byte, hidden func(validator int) bool) [][]byte {
	c, err := voteext.DecodeCommitted(txs[0], len(n.Validators))
	require.NoError(t, err)
	places := n.LastVotes()
	for i, v := range n.Validators {
		if hidden(i) {
			c.Votes[places[string(v.Address())]] = voteext.CommittedExtension{}
		}
	}
	tx, err := voteext.EncodeCommitted(c)
	require.NoError(t, err)
	return append([][]byte{tx}, txs[1:]...)
}

// A proposer hides any set of the votes, and validators with less than a third
// of the power say nothing about a new list and a new price. When more than two
// thirds reported them, the old list does not count in that block. The price is
// the old or the new one. When nothing is new and it hides less than a third, all
// goes on.
func TestENoSetOfReportsCanBeHidden(t *testing.T) {
	counts := map[string]int{}
	r := rand.New(rand.NewSource(1))
	for round := range 24 {
		powers := [][]int64{{10, 10, 10, 10}, {10, 10, 10, 10, 10, 10, 10}, {30, 25, 20, 15, 10}, {33, 34, 33}}[round%4]
		total, silentPower, hiddenPower, silent, hidden := int64(0), int64(0), int64(0), map[int]bool{}, map[int]bool{}
		for _, p := range powers {
			total += p
		}
		few := r.Intn(2) == 0
		for _, i := range r.Perm(len(powers)) {
			if (silentPower+powers[i])*3 < total && r.Intn(2) == 0 {
				silent[i], silentPower = true, silentPower+powers[i]
			}
		}
		for _, i := range r.Perm(len(powers)) {
			if r.Intn(2) == 0 && (!few || (hiddenPower+powers[i])*3 < total) {
				hidden[i], hiddenPower = true, hiddenPower+powers[i]
			}
		}
		n := eOracles(t, powers, eFeed(), eSource())
		news := r.Intn(3) > 0
		read := func(publication uint64, price string, wallets ...string) {
			for i, v := range n.Validators {
				if publication == 1 || !silent[i] {
					v.Observed.Observations.Lists = eListed(n, publication, wallets...)
					v.Observed.Observations.Quotes = eQuote(price, voteexttest.Time(n.Height+1).Unix())
				} else {
					v.Observed.Observations.Quotes = nil
				}
			}
		}
		for range 4 {
			read(1, "100", "old")
			n.Next()
		}
		if news {
			read(2, "200", "old", "new")
		}
		n.Next()
		n.Tamper = func(_ *voteexttest.Validator, txs [][]byte) [][]byte {
			n.Tamper = nil
			return eHide(t, n, txs, func(i int) bool { return hidden[i] })
		}
		n.Next()
		a := n.Validators[0].App
		p, state, err := a.Prices.Price(a.Committed(t).WithBlockTime(voteexttest.Time(n.Height)), "LUNA")
		require.NoError(t, err)
		free := eFree(t, n, "new")
		what := fmt.Sprintf("round %d: powers %v, silent %v, hidden %v", round, powers, silent, hidden)
		require.Equal(t, pricetypes.PriceState_PRICE_STATE_FRESH, state, what)
		switch {
		case news:
			require.Greater(t, (total-silentPower)*3, total*2)
			counts["new, hidden"]++
			require.False(t, free, what)
			require.Contains(t, []int64{100, 200}, p.Value.Int64(), what)
		case hiddenPower*3 < total:
			counts["nothing new, less than a third hidden"]++
			require.True(t, free, what)
		default:
			counts["nothing new, more hidden"]++
		}
		n.Next()
		require.Equal(t, !news, eFree(t, n, "new"), "%s: the next proposer shows all", what)
		require.Equal(t, n.Validators[0].App.LastCommitID().Hash, n.Replay().LastCommitID().Hash)
	}
	t.Log(counts)
}

// Proposers with less than a third of the power hide all votes whenever it is
// their turn. Payments wait in their blocks, and in no other.
func TestEProposersInARow(t *testing.T) {
	n := eOracles(t, []int64{10, 10, 10, 10, 10, 10, 10}, eFeed(), eSource())
	eCopies(n, 1, "old")
	for range 4 {
		n.Next()
	}
	bad := func(proposer []byte) bool {
		return bytes.Equal(proposer, n.Validators[2].Address()) || bytes.Equal(proposer, n.Validators[3].Address())
	}
	n.Tamper = func(proposer *voteexttest.Validator, txs [][]byte) [][]byte {
		if bad(proposer.Address()) {
			return txs[1:]
		}
		return txs
	}
	held, run, longest := 0, 0, 0
	for range 70 {
		eCopies(n, 1, "old")
		n.Next()
		hides := bad(n.Blocks[len(n.Blocks)-1].ProposerAddress)
		require.Equal(t, !hides, eFind(t, n, "someone", 0).Fresh, "height %d", n.Height)
		run++
		if !hides {
			run = 0
		} else {
			held++
		}
		longest = max(longest, run)
	}
	require.Equal(t, 20, held)
	t.Logf("two of seven: %d of 70 blocks held, %d in a row", held, longest)

	for _, size := range []int{4, 7, 40, 100} {
		var set []*cmttypes.Validator
		for i := range size {
			set = append(set, cmttypes.NewValidator(ed25519.GenPrivKeyFromSecret([]byte(fmt.Sprint(i))).PubKey(), 1000))
		}
		validators := cmttypes.NewValidatorSet(set)
		first := map[string]bool{}
		for _, v := range validators.Validators[:(size-1)/3] {
			first[string(v.Address)] = true
		}
		run, longest = 0, 0
		for range 20 * size {
			run++
			if !first[string(validators.GetProposer().Address)] {
				run = 0
			}
			longest = max(longest, run)
			validators.IncrementProposerPriority(1)
		}
		t.Logf("%d of %d equal validators can propose %d blocks in a row", (size-1)/3, size, longest)
		require.LessOrEqual(t, longest, (size-1)/3)
	}
}

// Nobody hides anything here: one of four validators is offline, and a second
// one's price reader fails for one block. The list and the price stay current,
// because the hidden votes could not have moved the price.
func TestEOneOfflineAndOneReaderFails(t *testing.T) {
	n := eOracles(t, []int64{10, 10, 10, 10}, eFeed(), eSource())
	n.Validators[0].Absent = true
	var states []string
	for h := int64(1); h <= 10; h++ {
		eCopies(n, 1, "old")
		for _, v := range n.Validators {
			v.Observed.Observations.Quotes = eQuote("100", voteexttest.Time(h).Unix())
		}
		if h == 6 {
			n.Validators[1].Observed.Observations.Quotes = nil
		}
		n.Next()
		a := n.Validators[0].App
		_, state, err := a.Prices.Price(a.Committed(t).WithBlockTime(voteexttest.Time(h)), "LUNA")
		require.NoError(t, err)
		states = append(states, strings.TrimPrefix(state.String(), "PRICE_STATE_"))
		require.True(t, h < 5 || eFind(t, n, "someone", 0).Fresh, "height %d", h)
		require.True(t, h < 2 || state == pricetypes.PriceState_PRICE_STATE_FRESH, "height %d", h)
	}
	t.Log(states)
}

// One of four proposers never brings a change, or only one chunk. A long list
// still arrives, and a list that is current stays so. Without the votes nobody
// can tell whether it is, so then payments wait, in that proposer's own blocks
// and in no other.
func TestEOneProposerCannotKeepTheListLoading(t *testing.T) {
	const size = 10_000
	names := eNames("w", size)
	took := map[string]int{}
	for _, kind := range []string{"honest", "brings nothing", "brings one chunk", "brings no votes"} {
		n := eOracles(t, []int64{10, 10, 10, 10}, eFeed(), eSource())
		eCopies(n, 1, "old")
		for range 4 {
			n.Next()
		}
		bad := n.Validators[1]
		ePayload(t, n, func(proposer *voteexttest.Validator, p *listtypes.Payload) *listtypes.Payload {
			if p == nil || proposer != bad || kind == "honest" {
				return p
			}
			if kind == "brings nothing" {
				return nil
			}
			p.Sources[0].Chunks = p.Sources[0].Chunks[:1]
			return p
		})
		if kind == "brings no votes" {
			n.Tamper = func(proposer *voteexttest.Validator, txs [][]byte) [][]byte {
				if proposer == bad && len(txs) > 0 {
					return txs[1:]
				}
				return txs
			}
		}
		eCopies(n, 2, names...)
		n.Next()
		for blocks := 1; ; blocks++ {
			n.Next()
			if eFind(t, n, "someone", 0).Fresh && blocks > 2 {
				took[kind] = blocks
				break
			}
			require.Less(t, blocks, 60, kind)
		}
		// With nothing new to say, the liar cannot start another load.
		for i := range 40 {
			if i%4 == 0 {
				eCopies(n, 2, names...)
			}
			n.Next()
			hidden := kind == "brings no votes" && bytes.Equal(n.Blocks[len(n.Blocks)-1].ProposerAddress, bad.Address())
			require.Equal(t, !hidden, eFind(t, n, "someone", 0).Fresh, "%s: height %d", kind, n.Height)
		}
	}
	t.Logf("%d wallets were current after %v blocks", size, took)
}

// Everyone agreed on a publication and lost it, before or while it was stored,
// and the publisher goes back to the one before. Listed wallets stay blocked.
// The next publication ends the wait in any case.
func TestEAgreedAndThenLost(t *testing.T) {
	for _, stored := range []int{0, 1} {
		n := eOracles(t, []int64{10, 10, 10, 10}, eFeed(), eSource())
		eCopies(n, 1, "old")
		for range 4 {
			n.Next()
		}
		load := func() (l listtypes.Load) {
			g, err := n.Validators[0].App.Lists.ExportGenesis(n.Validators[0].App.Committed(t))
			require.NoError(t, err)
			if len(g.Loads) > 0 {
				l = g.Loads[0]
			}
			return l
		}
		eCopies(n, 2, append(eNames("w", 5_000), "old")...)
		for load().Remaining == 0 {
			n.Next()
		}
		for range stored {
			n.Next()
		}
		left := load().Remaining
		require.Positive(t, left)
		eCopies(n, 1, "old")
		blocks := 0
		for ; blocks < 30 && !eFind(t, n, "someone", 0).Fresh; blocks++ {
			n.Next()
			require.Equal(t, policy.Verdict_VERDICT_BLOCK, eFind(t, n, "old", 0).Verdict)
		}
		t.Logf("%d of 5000 changes were left. Back at the old publication, current: %t, after %d blocks", left, eFind(t, n, "someone", 0).Fresh, blocks)
		eCopies(n, 3, "old", "third")
		n.Next()
		n.Next()
		require.False(t, eFree(t, n, "third"))
		for blocks = 2; !eFind(t, n, "someone", 0).Fresh; blocks++ {
			require.Less(t, blocks, 30, "the next publication does not end it")
			n.Next()
		}
		t.Logf("the next publication is current after %d blocks", blocks)
		require.Equal(t, policy.Verdict_VERDICT_BLOCK, eFind(t, n, "third", 0).Verdict)
		require.NotEqual(t, policy.Verdict_VERDICT_BLOCK, eFind(t, n, "w7", 0).Verdict)
	}
}

// The longest list that governance can allow, with the longest names, comes,
// and is replaced by another one. It measures one validator.
func TestELargestListBlockTimeAndSize(t *testing.T) {
	s := eSource()
	n := eOracles(t, []int64{10}, eFeed(), s)
	a := n.Validators[0].App
	params := listtypes.DefaultParams()
	params.LocalNetwork, params.MaxListed = eLocal, 20_000
	n.Next()
	res := n.Next(a.Tx(t, &listtypes.MsgUpdateParams{Authority: voteexttest.Authority, Params: params}))
	require.Zero(t, res.TxResults[len(res.TxResults)-1].Code, res.TxResults[len(res.TxResults)-1].Log)
	pad := strings.Repeat("x", 50)
	lists := [][]string{eNames(pad+"a", 20_000), eNames(pad+"b", 20_000)}
	for i := range 2 {
		publication := uint64(i + 1)
		eCopies(n, publication, lists[i%2]...)
		var slowest, sum time.Duration
		largest, blocks := 0, 0
		for {
			// The time of the reading is the only part that changes.
			n.Validators[0].Observed.Observations.Lists[0].ReadAt = voteexttest.Time(n.Height + 1).Unix()
			began := time.Now()
			n.Next()
			spent := time.Since(began)
			slowest, sum, blocks = max(slowest, spent), sum+spent, blocks+1
			size := 0
			for _, tx := range n.Blocks[len(n.Blocks)-1].Txs {
				size += len(tx)
			}
			largest = max(largest, size)
			c, err := a.Lists.ExportGenesis(a.Committed(t))
			require.NoError(t, err)
			if last := c.Checkpoints; len(last) > 0 && last[len(last)-1].Publication == publication && !last[len(last)-1].Updating {
				break
			}
			require.Less(t, blocks, 100)
		}
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		t.Logf("publication %d: %d blocks, at most %d kB a block, at most %s and on average %s a block, heap %d MB",
			publication, blocks, largest>>10, slowest.Round(time.Millisecond), (sum / time.Duration(blocks)).Round(time.Millisecond), m.HeapAlloc>>20)
		require.LessOrEqual(t, largest, voteext.MaxPayloadBytes+8<<10)
	}
}
