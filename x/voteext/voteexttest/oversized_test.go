package voteexttest_test

import (
	"bytes"
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/consensus"
	"github.com/cometbft/cometbft/p2p"
	cmtcons "github.com/cometbft/cometbft/proto/tendermint/consensus"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmttypes "github.com/cometbft/cometbft/types"
	servertypes "github.com/cosmos/cosmos-sdk/server/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/voteext/types"
)

// oversized signs extensions of any size. Its application also accepts them.
// CometBFT asks a node's own application about its own extension first, and
// with an honest answer the node would stop before it sends anything.
type oversized struct {
	servertypes.ABCI
	size, sent, wait atomic.Int64
}

func (o *oversized) ExtendVote(context.Context, *abci.RequestExtendVote) (*abci.ResponseExtendVote, error) {
	time.Sleep(time.Duration(o.wait.Load()))
	o.sent.Add(1)
	return &abci.ResponseExtendVote{VoteExtension: make([]byte, o.size.Load())}, nil
}

func (*oversized) VerifyVoteExtension(*abci.RequestVerifyVoteExtension) (*abci.ResponseVerifyVoteExtension, error) {
	return &abci.ResponseVerifyVoteExtension{Status: abci.ResponseVerifyVoteExtension_ACCEPT}, nil
}

// One of four CometBFT nodes signs extensions just below and far above the
// size of a consensus message. The other three go on without its votes.
func TestOversizedExtensions(t *testing.T) {
	nodes, genesis := cometNodes(t, "oversized", 1)
	honest, last := nodes[:3], nodes[3]
	bad := &oversized{}
	bad.size.Store(1_000_000)
	for _, n := range honest {
		// Leave time for precommits after the decision, as a real chain does.
		n.config.Consensus.SkipTimeoutCommit, n.config.Consensus.TimeoutCommit = false, 200*time.Millisecond
		n.start(t, genesis, nil)
	}
	last.startWith(t, genesis, nil, func(a servertypes.ABCI) servertypes.ABCI {
		bad.ABCI = a
		return bad
	})
	defer func() {
		for _, n := range nodes {
			n.stop(t)
		}
	}()
	height := func() int64 {
		return slices.Min([]int64{honest[0].app.LastBlockHeight(), honest[1].app.LastBlockHeight(), honest[2].app.LastBlockHeight()})
	}
	reach := func(want int64) {
		t.Helper()
		require.Eventually(t, func() bool { return height() >= want }, time.Minute, 5*time.Millisecond, "the chain stopped at %d", height())
	}
	reach(10)
	// Now it votes after the others decided. CometBFT then takes the precommit
	// into the last commit and does not ask the application.
	bad.wait.Store(int64(70 * time.Millisecond))
	reach(25)
	require.Greater(t, bad.sent.Load(), int64(5))

	// Its own log refuses a vote that is larger than a message, so its
	// consensus stops without sending it.
	bad.size.Store(3 << 20)
	sent := bad.sent.Load()
	reach(height() + 15)
	require.LessOrEqual(t, bad.sent.Load(), sent+2)

	// Another program could send it all the same. The honest nodes hang up
	// after the first megabyte.
	id := cmttypes.BlockID{Hash: bytes.Repeat([]byte{1}, 32), PartSetHeader: cmttypes.PartSetHeader{Total: 1, Hash: bytes.Repeat([]byte{1}, 32)}}
	vote := &cmtproto.Vote{
		Type: cmtproto.PrecommitType, Height: height() + 1, BlockID: id.ToProto(), Timestamp: time.Now(), ValidatorAddress: last.key.GetAddress(),
		Signature: make([]byte, 64), Extension: make([]byte, 3<<20), ExtensionSignature: make([]byte, 64),
	}
	require.Eventually(t, func() bool { return last.node.Switch().Peers().Size() > 0 }, time.Minute, 5*time.Millisecond)
	peers := last.node.Switch().Peers().Copy()
	for _, p := range peers {
		require.True(t, p.Send(p2p.Envelope{ChannelID: consensus.VoteChannel, Message: &cmtcons.Vote{Vote: vote}}))
	}
	require.Eventually(t, func() bool {
		return !slices.ContainsFunc(peers, func(p p2p.Peer) bool { return p.IsRunning() })
	}, time.Minute, 5*time.Millisecond, "a peer still listens")
	reach(height() + 15)

	carried, omitted, stored := 0, 0, 0
	for h := int64(2); h <= height(); h++ {
		block := honest[0].node.BlockStore().LoadBlock(h)
		for _, n := range honest[1:] {
			require.Equal(t, block.AppHash, n.node.BlockStore().LoadBlock(h).AppHash)
		}
		// Nothing oversized is stored or served to nodes that catch up.
		if commit := honest[0].node.BlockStore().LoadBlockExtendedCommit(h); commit != nil {
			stored++
			for _, v := range commit.ExtendedSignatures {
				require.LessOrEqual(t, len(v.Extension), types.MaxExtensionBytes)
			}
		}
		if len(block.Txs) == 0 || !types.IsCommitted(block.Txs[0]) {
			continue
		}
		carried++
		c, err := types.DecodeCommitted(block.Txs[0], 4)
		require.NoError(t, err)
		for i, v := range c.Votes {
			if block.LastCommit.Signatures[i].BlockIDFlag == cmttypes.BlockIDFlagCommit && len(v.Signature) == 0 {
				omitted++
			}
		}
	}
	t.Logf("%d blocks carried extensions, and proposers left out %d that came after the decision", carried, omitted)
	require.Greater(t, carried, 30)
	require.Positive(t, omitted)
	require.Greater(t, stored, 30)
}
