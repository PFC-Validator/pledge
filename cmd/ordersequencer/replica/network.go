// Package replica is one member of the committee that puts a market's orders
// in sequence. Four members with equal votes agree on every batch with
// CometBFT, and go on while three of them are honest and running. What they
// certify can be checked without trusting any of them.
package replica

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/cometbft/cometbft/crypto/ed25519"
	cmttypes "github.com/cometbft/cometbft/types"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// Member is what one operator tells the others.
type Member struct {
	Name string `json:"name"`
	// ConsensusKey votes in CometBFT, and CheckpointKey signs the batches.
	// Both are ed25519 keys in hex.
	ConsensusKey  string `json:"consensus_key"`
	CheckpointKey string `json:"checkpoint_key"`
	NodeID        string `json:"node_id"`
	// Peer is the host and port for consensus, and Service that for gRPC.
	Peer    string `json:"peer"`
	Service string `json:"service"`
}

// Network is all that the members of an epoch agree on before it starts. An
// epoch has a ledger of its own.
type Network struct {
	ChainID string `json:"chain_id"`
	Market  string `json:"market"`
	Epoch   uint64 `json:"epoch"`
	// Batch, Position and Digest are those of the last certified checkpoint
	// before the epoch. They are zero and empty for the first one.
	Batch    uint64 `json:"batch,string"`
	Position uint64 `json:"position,string"`
	Digest   string `json:"digest"`
	// Start is a Unix time in the past.
	Start int64 `json:"start,string"`
	// Orders are the intent types that count as orders of the market.
	Orders []string `json:"orders"`
	// MaxBytes limits a request.
	MaxBytes int      `json:"max_bytes"`
	Members  []Member `json:"members"`
}

// maxBlock leaves room for a batch in a gRPC message, which has at most 4 MiB.
const maxBlock = 1 << 20

func readJSON(path string, into any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// Load reads an epoch's network and the registered committee.
func Load(network, committee string) (n Network, c feed.Committee, err error) {
	if err := errors.Join(readJSON(network, &n), readJSON(committee, &c)); err != nil {
		return n, c, err
	}
	return n, c, n.Validate(c)
}

// Validate checks that the network is the registered epoch.
func (n Network) Validate(c feed.Committee) error {
	if err := c.Validate(); err != nil {
		return err
	}
	digest, err := hex.DecodeString(n.Digest)
	switch {
	case err != nil || (len(digest) == 0) != (n.Batch == 0) || (n.Position == 0) != (n.Batch == 0) || len(digest) != 0 && len(digest) != 32:
		return errors.New("the network needs the batch, position and digest of the last checkpoint, or none of them")
	case n.ChainID == "" || n.Market == "" || len(n.Orders) == 0 || n.Start <= 0:
		return errors.New("the network needs a chain, a market, its order types and a start")
	case n.MaxBytes < 1 || n.MaxBytes > maxBlock/4:
		return fmt.Errorf("max_bytes must be from 1 to %d", maxBlock/4)
	}
	i := slices.IndexFunc(c, func(e feed.Epoch) bool { return e.Epoch == n.Epoch })
	if i < 0 || c[i].FirstBatch != n.Batch+1 {
		return fmt.Errorf("epoch %d is not registered from batch %d on", n.Epoch, n.Batch+1)
	}
	var keys []string
	seen := map[string]bool{}
	for _, m := range n.Members {
		key, err := hex.DecodeString(m.ConsensusKey)
		_, _, peer := net.SplitHostPort(m.Peer)
		_, _, service := net.SplitHostPort(m.Service)
		if err != nil || len(key) != ed25519.PubKeySize || m.NodeID == "" || errors.Join(peer, service) != nil || seen[m.ConsensusKey] || seen[m.NodeID] {
			return fmt.Errorf("member %.80q has a wrong or repeated key or address", m.Name)
		}
		seen[m.ConsensusKey], seen[m.NodeID] = true, true
		keys = append(keys, m.CheckpointKey)
	}
	registered := slices.Sorted(slices.Values(c[i].Keys))
	slices.Sort(keys)
	if !slices.Equal(keys, registered) {
		return fmt.Errorf("the members' checkpoint keys are not the registered ones of epoch %d", n.Epoch)
	}
	return nil
}

func (n Network) rules() entry.Rules {
	return entry.Rules{ChainID: n.ChainID, Market: n.Market, Orders: n.Orders, Certified: true, MaxBytes: n.MaxBytes}
}

// genesis is the same document at every member. Its chain ID is a hash of the
// whole network, so members with different settings never vote together, and a
// vote for one chain, market or epoch is worth nothing in another.
func (n Network) genesis() (*cmttypes.GenesisDoc, error) {
	b, err := json.Marshal(n)
	if err != nil {
		return nil, err
	}
	doc := &cmttypes.GenesisDoc{
		ChainID: "seq-" + pledgeway.HashHex(b)[:40], GenesisTime: time.Unix(n.Start, 0).UTC(), InitialHeight: 1,
		ConsensusParams: cmttypes.DefaultConsensusParams(), AppState: b,
	}
	doc.ConsensusParams.Block.MaxBytes = maxBlock
	for _, m := range n.Members {
		key, err := hex.DecodeString(m.ConsensusKey)
		if err != nil {
			return nil, err
		}
		doc.Validators = append(doc.Validators, cmttypes.GenesisValidator{PubKey: ed25519.PubKey(key), Power: 1, Name: m.Name})
	}
	return doc, doc.ValidateAndComplete()
}

// peers are the other members in CometBFT's form.
func (n Network) peers(nodeID string) string {
	var out []string
	for _, m := range n.Members {
		if m.NodeID != nodeID {
			out = append(out, m.NodeID+"@"+m.Peer)
		}
	}
	return strings.Join(out, ",")
}
