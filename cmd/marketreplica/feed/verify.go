// Package feed is the wire format of a public market: what the venue commits
// on its results topic, and what the sequencing committee certifies.
package feed

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"github.com/terra-money/core/v2/x/pledgeway"
)

const (
	// EventSchema is the schema of a topic entry that holds an Event.
	EventSchema = "marketfeed.event/1"

	bookDomain       = "pledge.marketfeed.v1.Book"
	checkpointDomain = "pledge.marketfeed.v1.Checkpoint"
)

func digest(domain string, m pledgeway.Marshaler) ([]byte, error) {
	b, err := pledgeway.SigningBytes(domain, m)
	if err != nil {
		return nil, err
	}
	return pledgeway.Hash(b), nil
}

// Digest is what an Anchor carries.
func (b Book) Digest() ([]byte, error) { return digest(bookDomain, &b) }

// Digest links a checkpoint to the next one.
func (c Checkpoint) Digest() ([]byte, error) { return digest(checkpointDomain, &c) }

// SigningBytes is what each member of the committee signs.
func (c Checkpoint) SigningBytes() ([]byte, error) {
	return pledgeway.SigningBytes(checkpointDomain, &c)
}

// Root is the Merkle root over requests from a position on. A leaf hashes a
// zero byte, the position and the request's SHA-256, and a node hashes a one
// byte and its children. A node without a sibling moves up unchanged.
func Root(first uint64, requests [][]byte) []byte {
	level := make([][]byte, len(requests))
	for i, r := range requests {
		request := sha256.Sum256(r)
		leaf := sha256.Sum256(append(binary.BigEndian.AppendUint64([]byte{0}, first+uint64(i)), request[:]...))
		level[i] = leaf[:]
	}
	for len(level) > 1 {
		var up [][]byte
		for i := 0; i < len(level); i += 2 {
			if i+1 == len(level) {
				up = append(up, level[i])
				break
			}
			node := sha256.Sum256(slices.Concat([]byte{1}, level[i], level[i+1]))
			up = append(up, node[:])
		}
		level = up
	}
	if len(level) == 0 {
		return nil
	}
	return level[0]
}

// Epoch is a registered committee. Its members have equal votes.
type Epoch struct {
	Epoch uint64 `json:"epoch"`
	// FirstBatch is where the epoch takes over.
	FirstBatch uint64   `json:"first_batch"`
	Quorum     int      `json:"quorum"`
	Keys       []string `json:"keys"`
}

// Committee is the registered membership, in the order of the epochs.
type Committee []Epoch

// Validate checks the registration. The quorum has to be over two thirds, so
// that two certificates always share an honest member.
func (c Committee) Validate() error {
	for i, e := range c {
		if i == 0 && e.FirstBatch != 1 || i > 0 && (e.Epoch <= c[i-1].Epoch || e.FirstBatch <= c[i-1].FirstBatch) {
			return errors.New("the epochs are out of order or do not start at batch 1")
		}
		if e.Quorum*3 <= len(e.Keys)*2 || e.Quorum > len(e.Keys) {
			return fmt.Errorf("epoch %d needs a quorum of over two thirds", e.Epoch)
		}
		seen := map[string]bool{}
		for _, k := range e.Keys {
			if b, err := hex.DecodeString(k); err != nil || len(b) != ed25519.PublicKeySize || hex.EncodeToString(b) != k || seen[k] {
				return fmt.Errorf("epoch %d has a wrong or repeated key", e.Epoch)
			}
			seen[k] = true
		}
	}
	if len(c) == 0 {
		return errors.New("the committee is empty")
	}
	return nil
}

// Position is how far a certified history was verified.
type Position struct {
	Batch  uint64
	Last   uint64
	Digest []byte
}

// Verify checks that a batch is certified and extends the history. It returns
// the new position and the requests.
func (c Committee) Verify(chainID, market string, at Position, b Batch) (Position, []Request, error) {
	p := b.Checkpoint
	i := len(c) - 1
	for i >= 0 && c[i].FirstBatch > p.Batch {
		i--
	}
	switch {
	case p.ChainId != chainID || p.Market != market:
		return at, nil, errors.New("the checkpoint is of another market")
	case p.Batch != at.Batch+1 || p.First != at.Last+1 || !bytes.Equal(p.Previous, at.Digest):
		return at, nil, fmt.Errorf("checkpoint %d does not extend checkpoint %d", p.Batch, at.Batch)
	case i < 0 || c[i].Epoch != p.Epoch:
		return at, nil, fmt.Errorf("epoch %d does not certify batch %d", p.Epoch, p.Batch)
	case len(b.Requests) == 0 || p.Last < p.First || p.Last-p.First != uint64(len(b.Requests))-1:
		return at, nil, errors.New("the batch does not have the requests of its positions")
	case !bytes.Equal(p.Root, Root(p.First, b.Requests)):
		return at, nil, errors.New("the requests are not the ones that were certified")
	}
	signed, err := p.SigningBytes()
	if err != nil {
		return at, nil, err
	}
	voted := map[string]bool{}
	for _, s := range b.Signatures {
		key := hex.EncodeToString(s.PublicKey)
		if slices.Contains(c[i].Keys, key) && ed25519.Verify(s.PublicKey, signed, s.Signature) {
			voted[key] = true
		}
	}
	if len(voted) < c[i].Quorum {
		return at, nil, fmt.Errorf("checkpoint %d has %d of %d signatures", p.Batch, len(voted), c[i].Quorum)
	}
	requests := make([]Request, len(b.Requests))
	for j, raw := range b.Requests {
		if err := pledgeway.DecodeCanonical(raw, &requests[j]); err != nil {
			return at, nil, fmt.Errorf("request %d: %w", p.First+uint64(j), err)
		}
	}
	d, err := p.Digest()
	return Position{Batch: p.Batch, Last: p.Last, Digest: d}, requests, err
}
