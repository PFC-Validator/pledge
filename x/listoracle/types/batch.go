package types

import (
	"bytes"
	"crypto/sha256"

	errorsmod "cosmossdk.io/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// Chunks splits changes into a chain and returns the hash of its first chunk.
// What is left after some chunks were stored splits into the rest of the same
// chain, so a proposer needs nothing but its own copy of the list.
func Chunks(changes []Change) ([]Chunk, []byte, error) {
	chunks := make([]Chunk, (len(changes)+chunkChanges-1)/chunkChanges)
	var next []byte
	for i := len(chunks) - 1; i >= 0; i-- {
		chunks[i] = Chunk{Next: next, Changes: changes[i*chunkChanges : min(len(changes), (i+1)*chunkChanges)]}
		var err error
		if next, err = chunks[i].Hash(); err != nil {
			return nil, nil, err
		}
	}
	return chunks, next, nil
}

// Hash is the SHA-256 of the chunk's signing bytes.
func (c Chunk) Hash() ([]byte, error) {
	b, err := pledgeway.SigningBytes(pledgeway.WalletChunkDomain, &c)
	return pledgeway.Hash(b), err
}

// DecodePayload decodes what a proposer brings, without looking at the state.
func DecodePayload(b []byte) ([]SourceChunks, error) {
	var p Payload
	if err := pledgeway.DecodeCanonical(b, &p); err != nil {
		return nil, err
	}
	if len(p.Sources) == 0 || len(p.Sources) > MaxSources {
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "a payload has 1 to %d sources", MaxSources)
	}
	changes := 0
	for i, s := range p.Sources {
		if i > 0 && s.Source <= p.Sources[i-1].Source || len(s.Chunks) == 0 {
			return nil, invalid("source %.80q is repeated, out of order or without chunks", s.Source)
		}
		for _, c := range s.Chunks {
			if len(c.Changes) == 0 || len(c.Changes) > chunkChanges {
				return nil, invalid("a chunk has 1 to %d changes", chunkChanges)
			}
			if changes += len(c.Changes); changes > MaxPayloadChanges {
				return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "a payload has over %d changes", MaxPayloadChanges)
			}
		}
	}
	return p.Sources, nil
}

// Follow checks that the chunks are the next ones of the batch, and returns
// the load as it is after them. The agreed hash covers every byte of a chunk.
func (l Load) Follow(chunks []Chunk) (Load, error) {
	for _, c := range chunks {
		hash, err := c.Hash()
		if err != nil {
			return l, err
		}
		if len(l.Next) == 0 || !bytes.Equal(hash, l.Next) {
			return l, invalid("the chunk is not the next one of the batch for source %s", l.Source)
		}
		for _, change := range c.Changes {
			if err := change.Validate(); err != nil {
				return l, err
			}
		}
		n := uint32(len(c.Changes))
		if n > l.Remaining || (n == l.Remaining) != (len(c.Next) == 0) {
			return l, invalid("the chunk does not fit the %d changes that are left of the batch for source %s", l.Remaining, l.Source)
		}
		l.Next, l.Remaining = c.Next, l.Remaining-n
	}
	return l, nil
}

func (l Load) validate(sources map[string]Source) error {
	s, ok := sources[l.Source]
	if !ok || l.Version != s.Version || l.Publication == 0 || len(l.Evidence) != sha256.Size || len(l.Hash) != sha256.Size ||
		len(l.Next) != sha256.Size || l.Remaining == 0 || l.Remaining > maxBatch {
		return invalid("the load of source %.80q does not fit its source", l.Source)
	}
	if l.SignedHeight <= 0 || l.Power <= 0 || l.Power > l.TotalPower {
		return invalid("the load of source %s was not agreed on", l.Source)
	}
	return nil
}
