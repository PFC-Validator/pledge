package entry

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// ReceiptVersion is the version of receipts and heads.
const ReceiptVersion = 1

// Key is one of a gateway's receipt keys. A gateway publishes the next key
// before its window begins, and keeps old ones listed so that old receipts can
// be checked.
type Key struct {
	ID        string `json:"id"`
	PublicKey string `json:"public_key"`
	// FromMs and UntilMs are the window in which the key signs, with both ends.
	// An UntilMs of zero is open.
	FromMs  int64 `json:"from_ms"`
	UntilMs int64 `json:"until_ms,omitempty"`
}

// KeySet is what a gateway publishes. Get it from the operator by a way that
// you trust, and not from the gateway whose receipts you check.
type KeySet struct {
	Gateway string `json:"gateway"`
	Keys    []Key  `json:"keys"`
}

// KeyID names a public key by its hash.
func KeyID(public ed25519.PublicKey) string { return pledgeway.HashHex(public) }

// Validate checks that every key has its own ID.
func (s KeySet) Validate() error {
	seen := map[string]bool{}
	for _, k := range s.Keys {
		b, err := hex.DecodeString(k.PublicKey)
		if err != nil || len(b) != ed25519.PublicKeySize || k.ID != KeyID(b) || seen[k.ID] || k.UntilMs != 0 && k.UntilMs <= k.FromMs {
			return fmt.Errorf("key %.80q is wrong or repeated", k.ID)
		}
		seen[k.ID] = true
	}
	if s.Gateway == "" || len(s.Keys) == 0 {
		return errors.New("a key set names a gateway and its keys")
	}
	return nil
}

func (s KeySet) verify(gateway, id string, at int64, domain string, m pledgeway.Marshaler, signature []byte) error {
	if gateway != s.Gateway {
		return fmt.Errorf("the statement is by gateway %.80q and not %s", gateway, s.Gateway)
	}
	for _, k := range s.Keys {
		if k.ID != id {
			continue
		}
		public, err := hex.DecodeString(k.PublicKey)
		if err != nil {
			return err
		}
		signed, err := pledgeway.SigningBytes(domain, m)
		if err != nil {
			return err
		}
		if !pledgeway.VerifyEd25519(public, signed, signature) {
			return errors.New("the gateway's signature does not match")
		}
		if at < k.FromMs || k.UntilMs != 0 && at > k.UntilMs {
			return fmt.Errorf("key %s was not in use at %d", id, at)
		}
		return nil
	}
	return fmt.Errorf("gateway %s has no key %.80q", s.Gateway, id)
}

// Rotates reports whether a key's window begins or ends in this millisecond.
// Which key signs then is a matter of chance, so nothing is proved by it.
func (s KeySet) Rotates(ms int64) bool {
	return slices.ContainsFunc(s.Keys, func(k Key) bool { return k.FromMs == ms || k.UntilMs == ms })
}

// VerifyReceipt checks a receipt's form and signature. It proves who made the
// statement. An outcome is proved only by the chain.
func (s KeySet) VerifyReceipt(r SignedReceipt) error {
	set := 0
	for _, has := range []bool{r.Receipt.Received != nil, r.Receipt.Queued != nil, r.Receipt.Outcome != nil, r.Receipt.SteppedAside != nil} {
		if has {
			set++
		}
	}
	if r.Receipt.Version != ReceiptVersion || set != 1 || len(r.Receipt.Digest) != sha256.Size || len(r.Receipt.SignedDigest) != sha256.Size || r.Receipt.Sequence == 0 {
		return errors.New("the receipt has a wrong form")
	}
	return s.verify(r.Receipt.Gateway, r.Receipt.KeyId, r.Receipt.UnixMs, pledgeway.OrderReceiptDomain, &r.Receipt, r.Signature)
}

// VerifyHead checks a head's form and signature.
func (s KeySet) VerifyHead(h SignedHead) error {
	if h.Head.Version != ReceiptVersion || (h.Head.Sequence == 0) != (len(h.Head.Entry) == 0) {
		return errors.New("the head has a wrong form")
	}
	return s.verify(h.Head.Gateway, h.Head.KeyId, h.Head.UnixMs, pledgeway.OrderHeadDomain, &h.Head, h.Signature)
}

// Signer holds a receipt key.
type Signer struct {
	Private ed25519.PrivateKey
	Gateway string
}

func (s Signer) keyID() string { return KeyID(s.Private.Public().(ed25519.PublicKey)) }

func (s Signer) sign(domain string, m pledgeway.Marshaler) ([]byte, error) {
	b, err := pledgeway.SigningBytes(domain, m)
	if err != nil {
		return nil, err
	}
	return ed25519.Sign(s.Private, b), nil
}

// Receipt completes and signs a receipt.
func (s Signer) Receipt(r Receipt) (SignedReceipt, error) {
	r.Version, r.Gateway, r.KeyId = ReceiptVersion, s.Gateway, s.keyID()
	signature, err := s.sign(pledgeway.OrderReceiptDomain, &r)
	return SignedReceipt{Receipt: r, Signature: signature}, err
}

// Head completes and signs a head.
func (s Signer) Head(h Head) (SignedHead, error) {
	h.Version, h.Gateway, h.KeyId = ReceiptVersion, s.Gateway, s.keyID()
	signature, err := s.sign(pledgeway.OrderHeadDomain, &h)
	return SignedHead{Head: h, Signature: signature}, err
}

// Hash links an entry to the next one.
func (e LogEntry) Hash() ([]byte, error) {
	b, err := pledgeway.SigningBytes(pledgeway.OrderLogDomain, &e)
	return pledgeway.Hash(b), err
}

// ReadLog checks that entries follow a position of a queue without a hole, and
// returns the hash of the last one.
func ReadLog(after uint64, previous []byte, entries []LogEntry) ([]byte, error) {
	for i, e := range entries {
		if e.Sequence != after+uint64(i)+1 || !bytes.Equal(e.Previous, previous) {
			return nil, fmt.Errorf("position %d of the log does not follow %d", e.Sequence, after+uint64(i))
		}
		if i > 0 && (e.Gateway != entries[0].Gateway || e.ChainId != entries[0].ChainId || e.Market != entries[0].Market || e.Queue != entries[0].Queue) {
			return nil, fmt.Errorf("position %d is of another log", e.Sequence)
		}
		var err error
		if previous, err = e.Hash(); err != nil {
			return nil, err
		}
	}
	return previous, nil
}

// Promise is by when the gateway brings the request to the chain, or nil when
// this receipt does not say.
func (r Receipt) Promise() *Promise {
	switch {
	case r.Received != nil:
		return r.Received.Promise
	case r.Queued != nil:
		return r.Queued.Promise
	}
	return nil
}

// Matches checks a receipt against the request that a client signed. It
// compares all that a proof is about, so that the gateway signed each part.
func (s Signed) Matches(r Receipt) error {
	if r.ChainId != s.chain || r.Market != s.market || r.Queue != s.Queue || r.Signer != s.Signer || r.RequestId != s.ID || !bytes.Equal(r.Digest, s.Digest) || !bytes.Equal(r.SignedDigest, s.SignedDigest) {
		return errors.New("the receipt is for another request")
	}
	return nil
}

// Contradicts reports whether two genuine receipts cannot both be honest. The
// pair is then proof against the gateway, whoever shows it.
func Contradicts(a, b Receipt) bool {
	if a.Gateway != b.Gateway || a.ChainId != b.ChainId || a.Market != b.Market || a.Queue != b.Queue {
		return false
	}
	request := a.Signer == b.Signer && a.RequestId == b.RequestId && bytes.Equal(a.Digest, b.Digest) && bytes.Equal(a.SignedDigest, b.SignedDigest)
	switch {
	case a.Sequence != b.Sequence:
		return request
	case !request:
		return true
	case a.Received != nil && b.Received != nil:
		return differ(a.Received, b.Received)
	case a.Queued != nil && b.Queued != nil:
		return differ(a.Queued, b.Queued)
	case a.Outcome != nil && b.Outcome != nil:
		return differ(a.Outcome, b.Outcome)
	case a.SteppedAside != nil && b.SteppedAside != nil:
		return differ(a.SteppedAside, b.SteppedAside)
	}
	return false
}

func differ(a, b pledgeway.Marshaler) bool {
	x, err := a.Marshal()
	y, bad := b.Marshal()
	return err != nil || bad != nil || !bytes.Equal(x, y)
}

// Prove shows that a request of a certified batch has its position.
func Prove(b feed.Batch, position uint64) (Inclusion, error) {
	p := b.Checkpoint
	if position < p.First || position > p.Last || p.Last-p.First+1 != uint64(len(b.Requests)) {
		return Inclusion{}, fmt.Errorf("batch %d does not have position %d", p.Batch, position)
	}
	out := Inclusion{Checkpoint: p, Signatures: b.Signatures, Position: position, RequestHash: pledgeway.Hash(b.Requests[position-p.First])}
	level := make([][]byte, len(b.Requests))
	for i, r := range b.Requests {
		level[i] = leaf(p.First+uint64(i), pledgeway.Hash(r))
	}
	for at := int(position - p.First); len(level) > 1; at /= 2 {
		if sibling := at ^ 1; sibling < len(level) {
			out.Path = append(out.Path, Node{Left: sibling < at, Hash: level[sibling]})
		}
		var up [][]byte
		for i := 0; i < len(level); i += 2 {
			if i+1 == len(level) {
				up = append(up, level[i])
			} else {
				up = append(up, node(level[i], level[i+1]))
			}
		}
		level = up
	}
	return out, nil
}

func leaf(position uint64, request []byte) []byte {
	return pledgeway.Hash(append(binary.BigEndian.AppendUint64([]byte{0}, position), request...))
}

func node(left, right []byte) []byte { return pledgeway.Hash(slices.Concat([]byte{1}, left, right)) }

// Verify checks an inclusion against the registered committee and the request
// in the committee's format.
func (i Inclusion) Verify(c feed.Committee, chainID, market string, sequenced []byte) error {
	p := i.Checkpoint
	if p.ChainId != chainID || p.Market != market {
		return errors.New("the checkpoint is of another market")
	}
	if !bytes.Equal(i.RequestHash, pledgeway.Hash(sequenced)) || i.Position < p.First || i.Position > p.Last {
		return errors.New("the proof is for another request")
	}
	if err := Certified(c, p, i.Signatures); err != nil {
		return err
	}
	at := leaf(i.Position, i.RequestHash)
	for _, n := range i.Path {
		if n.Left {
			at = node(n.Hash, at)
		} else {
			at = node(at, n.Hash)
		}
	}
	if !bytes.Equal(at, p.Root) {
		return errors.New("the path does not lead to the certified root")
	}
	return nil
}

// Certified checks that a quorum of the epoch's committee signed a checkpoint.
func Certified(c feed.Committee, p feed.Checkpoint, signatures []feed.Signature) error {
	i := len(c) - 1
	for i >= 0 && c[i].FirstBatch > p.Batch {
		i--
	}
	if i < 0 || c[i].Epoch != p.Epoch {
		return fmt.Errorf("epoch %d does not certify batch %d", p.Epoch, p.Batch)
	}
	signed, err := p.SigningBytes()
	if err != nil {
		return err
	}
	voted := map[string]bool{}
	for _, s := range signatures {
		if key := hex.EncodeToString(s.PublicKey); slices.Contains(c[i].Keys, key) && pledgeway.VerifyEd25519(s.PublicKey, signed, s.Signature) {
			voted[key] = true
		}
	}
	if len(voted) < c[i].Quorum {
		return fmt.Errorf("checkpoint %d has %d of %d signatures", p.Batch, len(voted), c[i].Quorum)
	}
	return nil
}
