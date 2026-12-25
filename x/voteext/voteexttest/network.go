package voteexttest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/crypto/ed25519"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmttypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/stretchr/testify/require"

	listtypes "github.com/terra-money/core/v2/x/listoracle/types"
	pricetypes "github.com/terra-money/core/v2/x/priceoracle/types"
	"github.com/terra-money/core/v2/x/voteext/observe"
	"github.com/terra-money/core/v2/x/voteext/types"
)

// Start is the time of block 1. Blocks are Interval apart.
var Start = time.Unix(1_800_000_000, 0).UTC()

const Interval = 5 * time.Second

// Observed is a validator's local source, set by the test.
type Observed struct{ observe.Observations }

func (o *Observed) Latest() *observe.Observations { return &o.Observations }

// Validator is one node with its consensus key.
type Validator struct {
	Key      ed25519.PrivKey
	Power    int64
	App      *App
	Observed *Observed
	// Absent keeps the validator from voting.
	Absent bool
	// Forge replaces the extension the validator signs. It has the honest one.
	Forge func(height int64, honest []byte) []byte
	// Late sends the precommit after the block was decided, when CometBFT does
	// not ask the application about it.
	Late bool
	// BadSignature is what a proposer finds when the signature is wrong.
	BadSignature bool
}

// Address is the consensus address.
func (v *Validator) Address() []byte { return v.Key.PubKey().Address() }

// Network drives the validators through ABCI in the order CometBFT does. The
// consensus rounds themselves are left out: a proposal passes when more than
// two thirds of the power accepts it.
type Network struct {
	t          testing.TB
	Validators []*Validator
	Height     int64
	// Tamper changes a proposal after the proposer's application made it.
	Tamper func(proposer *Validator, txs [][]byte) [][]byte
	// MaxTxBytes is the room for transactions in a block.
	MaxTxBytes int64
	// Blocks holds every decided block.
	Blocks []*abci.RequestFinalizeBlock
	// Refused counts the proposals that did not pass.
	Refused int

	slots []types.Slot
	init  *abci.RequestInitChain
	last  abci.ExtendedCommitInfo
}

// Config describes a network.
type Config struct {
	Powers []int64
	// EnableHeight is the first height with vote extensions.
	EnableHeight int64
	// InitialHeight is the first block's height. Zero means 1.
	InitialHeight int64
	Prices        *pricetypes.GenesisState
	Lists         *listtypes.GenesisState
	// Slots returns one validator's additional slots.
	Slots func(validator int) []types.Slot
}

// NewNetwork starts the validators at height zero.
func NewNetwork(t testing.TB, c Config) *Network {
	n := &Network{t: t, MaxTxBytes: 1 << 20, Height: max(c.InitialHeight, 1) - 1}
	var set []*cmttypes.Validator
	for i, power := range c.Powers {
		v := &Validator{Key: ed25519.GenPrivKeyFromSecret([]byte(fmt.Sprint("validator", i))), Power: power, Observed: &Observed{}}
		n.Validators = append(n.Validators, v)
		set = append(set, cmttypes.NewValidator(v.Key.PubKey(), power))
	}
	params := cmttypes.DefaultConsensusParams()
	params.ABCI.VoteExtensionsEnableHeight = c.EnableHeight
	proto := params.ToProto()
	for i, v := range n.Validators {
		var slots []types.Slot
		if c.Slots != nil {
			slots = c.Slots(i)
			n.slots = slots
		}
		v.App = NewApp(t, dbm.NewMemDB(), set, slots...)
		v.App.Prices.SetObservations(v.Observed)
		v.App.Lists.SetObservations(v.Observed)
	}
	var g Genesis
	if c.Prices != nil {
		g.Prices = n.Validators[0].App.Codec.MustMarshalJSON(c.Prices)
	}
	if c.Lists != nil {
		g.Lists = n.Validators[0].App.Codec.MustMarshalJSON(c.Lists)
	}
	state, err := json.Marshal(g)
	require.NoError(t, err)
	n.init = &abci.RequestInitChain{ChainId: ChainID, Time: Time(n.Height + 1), InitialHeight: n.Height + 1, ConsensusParams: &proto, AppStateBytes: state}
	for _, v := range n.Validators {
		_, err := v.App.InitChain(n.init)
		require.NoError(t, err)
	}
	return n
}

// Time is the block time of a height.
func Time(height int64) time.Time { return Start.Add(time.Duration(height-1) * Interval) }

func (n *Network) total() (total int64) {
	for _, v := range n.Validators {
		total += v.Power
	}
	return total
}

// Next decides one block and returns its result.
func (n *Network) Next(txs ...[]byte) *abci.ResponseFinalizeBlock {
	n.t.Helper()
	height := n.Height + 1
	last := abci.CommitInfo{Round: n.last.Round}
	for _, v := range n.last.Votes {
		last.Votes = append(last.Votes, abci.VoteInfo{Validator: v.Validator, BlockIdFlag: v.BlockIdFlag})
	}
	for round := range n.Validators {
		proposer := n.Validators[(int(height)+round)%len(n.Validators)]
		if proposer.Absent {
			continue
		}
		if block := n.propose(proposer, last, txs); block != nil {
			n.vote(block, int32(round))
			n.Height = height
			return n.finalize(block)
		}
		n.Refused++
	}
	n.t.Fatalf("no proposal passed at height %d", height)
	return nil
}

func (n *Network) propose(proposer *Validator, last abci.CommitInfo, txs [][]byte) *abci.RequestFinalizeBlock {
	height, at := n.Height+1, Time(n.Height+1)
	prepared, err := proposer.App.PrepareProposal(&abci.RequestPrepareProposal{
		Height: height, Time: at, Txs: txs, MaxTxBytes: n.MaxTxBytes, LocalLastCommit: n.last, ProposerAddress: proposer.Address(),
	})
	require.NoError(n.t, err)
	block := prepared.Txs
	if n.Tamper != nil {
		block = n.Tamper(proposer, block)
	}
	require.LessOrEqual(n.t, cmttypes.ComputeProtoSizeForTxs(cmttypes.ToTxs(block)), n.MaxTxBytes)
	hash := sha256.Sum256(bytes.Join(append(slices.Clone(block), proposer.Address(), []byte(fmt.Sprint(height))), []byte{0}))
	accepted := int64(0)
	for _, v := range n.Validators {
		if v.Absent {
			continue
		}
		res, err := v.App.ProcessProposal(&abci.RequestProcessProposal{
			Height: height, Time: at, Txs: block, ProposedLastCommit: last, ProposerAddress: proposer.Address(), Hash: hash[:],
		})
		require.NoError(n.t, err)
		if res.IsAccepted() {
			accepted += v.Power
		}
	}
	if accepted*3 <= n.total()*2 {
		return nil
	}
	return &abci.RequestFinalizeBlock{Height: height, Time: at, Txs: block, DecidedLastCommit: last, ProposerAddress: proposer.Address(), Hash: hash[:]}
}

// vote collects the precommits, with extensions from the enable height on.
func (n *Network) vote(block *abci.RequestFinalizeBlock, round int32) {
	enabled := n.init.ConsensusParams.Abci.VoteExtensionsEnableHeight
	extended := enabled > 0 && block.Height >= enabled
	commit := abci.ExtendedCommitInfo{Round: round}
	power := int64(0)
	for _, v := range n.Validators {
		vote := abci.ExtendedVoteInfo{Validator: abci.Validator{Address: v.Address(), Power: v.Power}, BlockIdFlag: cmtproto.BlockIDFlagAbsent}
		if !v.Absent {
			vote.BlockIdFlag = cmtproto.BlockIDFlagCommit
			if extended && !n.extend(v, block, round, &vote) {
				vote = abci.ExtendedVoteInfo{Validator: vote.Validator, BlockIdFlag: cmtproto.BlockIDFlagAbsent}
			}
		}
		if vote.BlockIdFlag == cmtproto.BlockIDFlagCommit && !v.Late {
			power += v.Power
		}
		commit.Votes = append(commit.Votes, vote)
	}
	require.Greater(n.t, power*3, n.total()*2, "the chain stopped at height %d", block.Height)
	slices.SortFunc(commit.Votes, func(a, b abci.ExtendedVoteInfo) int {
		if a.Validator.Power != b.Validator.Power {
			return int(b.Validator.Power - a.Validator.Power)
		}
		return bytes.Compare(a.Validator.Address, b.Validator.Address)
	})
	n.last = commit
}

// extend signs a validator's extension and reports whether the others take the
// precommit.
func (n *Network) extend(v *Validator, block *abci.RequestFinalizeBlock, round int32, vote *abci.ExtendedVoteInfo) bool {
	res, err := v.App.ExtendVote(context.Background(), &abci.RequestExtendVote{
		Hash: block.Hash, Height: block.Height, Time: block.Time, Txs: block.Txs, ProposedLastCommit: block.DecidedLastCommit, ProposerAddress: block.ProposerAddress,
	})
	require.NoError(n.t, err)
	vote.VoteExtension = res.VoteExtension
	if v.Forge != nil {
		vote.VoteExtension = v.Forge(block.Height, res.VoteExtension)
	}
	signed := cmttypes.VoteExtensionSignBytes(ChainID, &cmtproto.Vote{
		Type: cmtproto.PrecommitType, Height: block.Height, Round: round, Extension: vote.VoteExtension,
	})
	if v.BadSignature {
		signed = append(signed, 0)
	}
	vote.ExtensionSignature, err = v.Key.Sign(signed)
	require.NoError(n.t, err)
	if v.Late {
		return true
	}
	accepted := -1
	for _, other := range n.Validators {
		res, err := other.App.VerifyVoteExtension(&abci.RequestVerifyVoteExtension{
			Hash: block.Hash, ValidatorAddress: v.Address(), Height: block.Height, VoteExtension: vote.VoteExtension,
		})
		require.NoError(n.t, err)
		answer := 0
		if res.IsAccepted() {
			answer = 1
		}
		if accepted >= 0 {
			require.Equal(n.t, accepted, answer, "validators disagree about an extension")
		}
		accepted = answer
	}
	return accepted == 1
}

// finalize runs the block on every node, absent ones included, and requires
// the same result.
func (n *Network) finalize(block *abci.RequestFinalizeBlock) *abci.ResponseFinalizeBlock {
	n.t.Helper()
	n.Blocks = append(n.Blocks, block)
	var first *abci.ResponseFinalizeBlock
	for _, v := range n.Validators {
		res, err := v.App.FinalizeBlock(block)
		require.NoError(n.t, err)
		_, err = v.App.Commit()
		require.NoError(n.t, err)
		if first == nil {
			first = res
		}
		require.Equal(n.t, first, res, "validators disagree at height %d", block.Height)
	}
	return first
}

// Replay runs every block on a new node that has no observations and never saw
// a proposal, and requires the same application hash.
func (n *Network) Replay() *App {
	n.t.Helper()
	var set []*cmttypes.Validator
	for _, v := range n.Validators {
		set = append(set, cmttypes.NewValidator(v.Key.PubKey(), v.Power))
	}
	a := NewApp(n.t, dbm.NewMemDB(), set, n.slots...)
	_, err := a.InitChain(n.init)
	require.NoError(n.t, err)
	for _, block := range n.Blocks {
		_, err := a.FinalizeBlock(block)
		require.NoError(n.t, err)
		_, err = a.Commit()
		require.NoError(n.t, err)
	}
	require.Equal(n.t, n.Validators[0].App.LastCommitID().Hash, a.LastCommitID().Hash)
	return a
}

// Tally returns the tally of the last block.
func (n *Network) Tally() types.Status {
	a := n.Validators[0].App
	s, err := a.VoteExt.Status.Get(a.Committed(n.t))
	require.NoError(n.t, err)
	return s
}

// LastVotes returns the place of each validator, by address, in the commit of
// the last block.
func (n *Network) LastVotes() map[string]int {
	places := map[string]int{}
	for i, v := range n.last.Votes {
		places[string(v.Validator.Address)] = i
	}
	return places
}
