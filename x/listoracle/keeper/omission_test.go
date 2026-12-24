package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/voteext/types"
	"github.com/terra-money/core/v2/x/voteext/voteexttest"
)

// leaveOut makes the next proposer hide the votes of some validators, or all
// the extensions when it names none.
func leaveOut(t *testing.T, n *voteexttest.Network, hidden ...*voteexttest.Validator) {
	n.Tamper = func(_ *voteexttest.Validator, txs [][]byte) [][]byte {
		n.Tamper = nil
		if len(hidden) == 0 {
			return txs[1:]
		}
		c, err := types.DecodeCommitted(txs[0], len(n.Validators))
		require.NoError(t, err)
		order := n.LastVotes()
		for _, v := range hidden {
			c.Votes[order[string(v.Address())]] = types.CommittedExtension{}
		}
		tx, err := types.EncodeCommitted(c)
		require.NoError(t, err)
		return append([][]byte{tx}, txs[1:]...)
	}
}

// A proposer hides that validators reported a wallet. The list does not count
// in its block, and the next block has the report.
func TestProposerHidesReports(t *testing.T) {
	for name, hide := range map[string]func(n *voteexttest.Network) []*voteexttest.Validator{
		"all extensions":   func(*voteexttest.Network) []*voteexttest.Validator { return nil },
		"all votes":        func(n *voteexttest.Network) []*voteexttest.Validator { return n.Validators },
		"the one it takes": func(n *voteexttest.Network) []*voteexttest.Validator { return n.Validators[2:3] },
	} {
		n := network(t, 7, nil, source(ofac))
		see(n, n.Validators, ofac, 1, listed("v"))
		run(n, settle)
		require.True(t, finding(t, n, "last", 0).Fresh)
		// Five of seven are just enough.
		see(n, n.Validators[:5], ofac, 2, listed("v"), listed("last"))
		n.Next()
		require.True(t, finding(t, n, "last", 0).Fresh, "nobody could know of it yet")
		leaveOut(t, n, hide(n)...)
		n.Next()
		require.Nil(t, n.Tamper)
		require.False(t, finding(t, n, "last", 0).Fresh, name)
		require.False(t, status(t, n, ofac).LastComplete.Updating, name)
		n.Next()
		require.False(t, finding(t, n, "last", 0).Fresh, name)
		require.True(t, isListed(t, n, "last"), name)
		require.Zero(t, n.Refused)
		n.Replay()
	}
}

// With nothing new to report, a proposer that hides everything costs its own
// block. Votes that less than a third is missing from cost nothing.
func TestHidingCostsOneBlock(t *testing.T) {
	n := network(t, 7, nil, source(ofac))
	see(n, n.Validators, ofac, 1, listed("v"))
	run(n, settle)
	for range 3 {
		see(n, n.Validators, ofac, 1, listed("v"))
		leaveOut(t, n)
		n.Next()
		require.Equal(t, stale, status(t, n, ofac).Coverage)
		require.True(t, isListed(t, n, "v"), "a match counts all the same")
		n.Next()
		require.Equal(t, complete, status(t, n, ofac).Coverage)
		leaveOut(t, n, n.Validators[:2]...)
		n.Next()
		require.Equal(t, complete, status(t, n, ofac).Coverage)
	}
	// Two of seven are down, and one says that there is something new.
	n.Validators[5].Absent, n.Validators[6].Absent = true, true
	see(n, n.Validators[:1], ofac, 2, listed("v"), listed("last"))
	run(n, 4)
	require.Equal(t, complete, status(t, n, ofac).Coverage)
	n.Replay()
}
