package replica

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	bolt "go.etcd.io/bbolt"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	"github.com/terra-money/core/v2/x/pledgeway"
)

var (
	bucketMeta    = []byte("meta")
	bucketBatches = []byte("batches")
	// bucketPlaces has the position of every sequenced request, by its signed
	// digest. By the order's ID anybody could take a principal's place with a
	// mandate that does not exist.
	bucketPlaces = []byte("places")

	keyHeight = []byte("height")
	keyFormat = []byte("format")
	// keyGenesis binds the file to one network.
	keyGenesis = []byte("genesis")
	// keyCertified is the last batch with a certificate, and all before it.
	keyCertified = []byte("certified")
)

func number(n uint64) []byte { return binary.BigEndian.AppendUint64(nil, n) }

func toNumber(b []byte) uint64 {
	if len(b) != 8 {
		return 0
	}
	return binary.BigEndian.Uint64(b)
}

// ledger is the application that CometBFT runs. Every block with requests is
// one batch.
type ledger struct {
	abci.BaseApplication
	network Network
	rules   entry.Rules
	// until is the last batch of the epoch, or zero while no next epoch is
	// registered.
	until uint64
	key   ed25519.PrivateKey
	db    *bolt.DB

	mu sync.Mutex
	// at is the last stored checkpoint, and pending what the current block
	// adds to it at Commit.
	at      feed.Position
	height  int64
	pending *feed.Batch
	next    feed.Position
	digests [][]byte
	stored  chan struct{}
	// waiting counts the orders of each signer that this member's mempool
	// took since the last block, and room is how many it can hold.
	waiting map[string]int
	room    int
}

// ledgerFormat changes with the meaning of what the file has.
const ledgerFormat = "2"

func openLedger(path string, n Network, c feed.Committee, key ed25519.PrivateKey, room int) (*ledger, error) {
	doc, err := n.genesis()
	if err != nil {
		return nil, err
	}
	digest, err := hex.DecodeString(n.Digest)
	if err != nil {
		return nil, err
	}
	l := &ledger{network: n, rules: n.rules(), key: key, at: feed.Position{Batch: n.Batch, Last: n.Position, Digest: digest}, stored: make(chan struct{}, 1), waiting: map[string]int{}, room: room}
	for _, e := range c {
		if e.Epoch > n.Epoch {
			l.until = e.FirstBatch - 1
			break
		}
	}
	if l.db, err = bolt.Open(path, 0o600, &bolt.Options{Timeout: time.Second}); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	err = l.db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bucketMeta, bucketBatches, bucketPlaces} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		meta := tx.Bucket(bucketMeta)
		if was := meta.Get(keyFormat); meta.Get(keyGenesis) != nil && string(was) != ledgerFormat {
			// Members that know other orders would not agree on a proposal.
			return fmt.Errorf("%s was written by another version of this program: its format is %q and not %q. End the epoch with the version that wrote it, and begin the next one with empty ledgers", path, was, ledgerFormat)
		}
		if was := meta.Get(keyGenesis); was == nil {
			if err := errors.Join(meta.Put(keyFormat, []byte(ledgerFormat)), meta.Put(keyGenesis, []byte(doc.ChainID)), meta.Put(keyCertified, number(n.Batch))); err != nil {
				return err
			}
		} else if string(was) != doc.ChainID {
			return fmt.Errorf("%s belongs to another network", path)
		}
		l.height = int64(toNumber(meta.Get(keyHeight)))
		if k, v := tx.Bucket(bucketBatches).Cursor().Last(); k != nil {
			var b feed.Batch
			if err := b.Unmarshal(v); err != nil {
				return err
			}
			if l.at, err = position(b.Checkpoint); err != nil {
				return err
			}
		}
		if l.closed(l.at.Batch) {
			return fmt.Errorf("batch %d was agreed on in epoch %d, and the next epoch is registered from batch %d on", l.at.Batch, n.Epoch, l.until+1)
		}
		return nil
	})
	if err != nil {
		return nil, errors.Join(err, l.db.Close())
	}
	return l, nil
}

func position(c feed.Checkpoint) (feed.Position, error) {
	d, err := c.Digest()
	return feed.Position{Batch: c.Batch, Last: c.Last, Digest: d}, err
}

func (l *ledger) closed(batch uint64) bool { return l.until != 0 && batch > l.until }

// check verifies a request as every other member does.
func (l *ledger) check(request []byte) (digest []byte, signer string, err error) {
	_, q, err := l.rules.FromSequence(request)
	if err != nil {
		return nil, "", err
	}
	known, err := l.known(q.SignedDigest)
	if err == nil && known {
		err = errKnown
	}
	return q.SignedDigest, q.Signer, err
}

var (
	errKnown  = errors.New("the request has a position already")
	errClosed = errors.New("the epoch is closed")
)

func (l *ledger) known(digest []byte) (has bool, err error) {
	err = l.db.View(func(tx *bolt.Tx) error {
		has = tx.Bucket(bucketPlaces).Get(digest) != nil
		return nil
	})
	return has, err
}

func (l *ledger) Info(context.Context, *abci.RequestInfo) (*abci.ResponseInfo, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return &abci.ResponseInfo{LastBlockHeight: l.height, LastBlockAppHash: l.hash(l.at)}, nil
}

// hash is what the members agree on after a block.
func (l *ledger) hash(at feed.Position) []byte {
	return pledgeway.Hash(slices.Concat(number(at.Batch), number(at.Last), at.Digest))
}

func (l *ledger) InitChain(context.Context, *abci.RequestInitChain) (*abci.ResponseInitChain, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return &abci.ResponseInitChain{AppHash: l.hash(l.at)}, nil
}

func (l *ledger) CheckTx(_ context.Context, r *abci.RequestCheckTx) (*abci.ResponseCheckTx, error) {
	l.mu.Lock()
	batch := l.at.Batch + 1
	l.mu.Unlock()
	if l.closed(batch) {
		return &abci.ResponseCheckTx{Code: 1, Log: errClosed.Error()}, nil
	}
	_, signer, err := l.check(r.Tx)
	if err == nil {
		err = l.share(signer)
	}
	if err != nil {
		return &abci.ResponseCheckTx{Code: 1, Log: err.Error()}, nil
	}
	return &abci.ResponseCheckTx{}, nil
}

// share gives a signer no more of the mempool than what is left for all
// others. After each block CometBFT checks again what is still there, and the
// count starts anew.
func (l *ledger) share(signer string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	free := l.room
	for _, n := range l.waiting {
		free -= n
	}
	if l.waiting[signer] >= free {
		return fmt.Errorf("%s has %d orders that wait for a position", signer, l.waiting[signer])
	}
	l.waiting[signer]++
	return nil
}

func (l *ledger) PrepareProposal(_ context.Context, r *abci.RequestPrepareProposal) (*abci.ResponsePrepareProposal, error) {
	l.mu.Lock()
	batch := l.at.Batch + 1
	l.mu.Unlock()
	out := &abci.ResponsePrepareProposal{}
	if l.closed(batch) {
		return out, nil
	}
	seen := map[string]bool{}
	for _, tx := range r.Txs {
		if digest, _, err := l.check(tx); err == nil && !seen[string(digest)] {
			seen[string(digest)] = true
			out.Txs = append(out.Txs, tx)
		}
	}
	return out, nil
}

// ProcessProposal refuses a proposal with anything that has no place in the
// history. A dishonest proposer can then only leave requests out, and the next
// proposer has them.
func (l *ledger) ProcessProposal(_ context.Context, r *abci.RequestProcessProposal) (*abci.ResponseProcessProposal, error) {
	l.mu.Lock()
	batch := l.at.Batch + 1
	l.mu.Unlock()
	if err := l.valid(batch, r.Txs); err != nil {
		log.Printf("the proposal of %X for height %d is refused: %v", r.ProposerAddress, r.Height, err)
		return &abci.ResponseProcessProposal{Status: abci.ResponseProcessProposal_REJECT}, nil
	}
	return &abci.ResponseProcessProposal{Status: abci.ResponseProcessProposal_ACCEPT}, nil
}

func (l *ledger) valid(batch uint64, txs [][]byte) error {
	if l.closed(batch) && len(txs) > 0 {
		return errClosed
	}
	seen := map[string]bool{}
	for _, tx := range txs {
		digest, _, err := l.check(tx)
		if err != nil {
			return err
		}
		if seen[string(digest)] {
			return errKnown
		}
		seen[string(digest)] = true
	}
	return nil
}

func (l *ledger) FinalizeBlock(_ context.Context, r *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, m := range r.Misbehavior {
		log.Printf("member %X misbehaved at height %d: %s", m.Validator.Address, m.Height, m.Type)
	}
	l.pending, l.digests, l.next = nil, nil, l.at
	l.height = r.Height
	out := &abci.ResponseFinalizeBlock{TxResults: make([]*abci.ExecTxResult, len(r.Txs))}
	for i := range out.TxResults {
		out.TxResults[i] = &abci.ExecTxResult{}
	}
	if len(r.Txs) > 0 {
		b := feed.Batch{Requests: r.Txs, Checkpoint: feed.Checkpoint{
			ChainId: l.network.ChainID, Market: l.network.Market, Epoch: l.network.Epoch, Batch: l.at.Batch + 1,
			First: l.at.Last + 1, Last: l.at.Last + uint64(len(r.Txs)), Previous: l.at.Digest, Root: feed.Root(l.at.Last+1, r.Txs),
		}}
		for _, tx := range r.Txs {
			// The members refused every proposal with a request that fails.
			digest, _, err := l.check(tx)
			if err != nil {
				return nil, fmt.Errorf("the block of height %d: %w", r.Height, err)
			}
			l.digests = append(l.digests, digest)
		}
		var err error
		if l.next, err = position(b.Checkpoint); err != nil {
			return nil, err
		}
		l.pending = &b
	}
	out.AppHash = l.hash(l.next)
	return out, nil
}

// Commit puts the batch on the disk. Only then does this member sign it, so a
// certificate also shows that a quorum has the data.
func (l *ledger) Commit(context.Context, *abci.RequestCommit) (*abci.ResponseCommit, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	err := l.db.Update(func(tx *bolt.Tx) error {
		if err := tx.Bucket(bucketMeta).Put(keyHeight, number(uint64(l.height))); err != nil || l.pending == nil {
			return err
		}
		for i, d := range l.digests {
			if err := tx.Bucket(bucketPlaces).Put(d, number(l.pending.Checkpoint.First+uint64(i))); err != nil {
				return err
			}
		}
		return putBatch(tx, *l.pending)
	})
	if err != nil {
		return nil, err
	}
	l.at, l.pending, l.digests = l.next, nil, nil
	clear(l.waiting)
	select {
	case l.stored <- struct{}{}:
	default:
	}
	return &abci.ResponseCommit{}, nil
}

func putBatch(tx *bolt.Tx, b feed.Batch) error {
	v, err := b.Marshal()
	if err != nil {
		return err
	}
	return tx.Bucket(bucketBatches).Put(number(b.Checkpoint.Batch), v)
}

func (l *ledger) batch(n uint64) (b *feed.Batch, err error) {
	err = l.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(bucketBatches).Get(number(n))
		if v == nil {
			return nil
		}
		b = new(feed.Batch)
		return b.Unmarshal(v)
	})
	return b, err
}

func (l *ledger) certified() (n uint64, err error) {
	err = l.db.View(func(tx *bolt.Tx) error {
		n = toNumber(tx.Bucket(bucketMeta).Get(keyCertified))
		return nil
	})
	return n, err
}

// certify stores the certificate of the next batch.
func (l *ledger) certify(b feed.Batch) error {
	return l.db.Update(func(tx *bolt.Tx) error {
		return errors.Join(putBatch(tx, b), tx.Bucket(bucketMeta).Put(keyCertified, number(b.Checkpoint.Batch)))
	})
}

// sign is this member's signature for a stored checkpoint.
func (l *ledger) sign(c feed.Checkpoint) (feed.Signature, error) {
	b, err := c.SigningBytes()
	if err != nil {
		return feed.Signature{}, err
	}
	return feed.Signature{PublicKey: l.key.Public().(ed25519.PublicKey), Signature: ed25519.Sign(l.key, b)}, nil
}

// verify checks another member's vote for a batch that this one stored.
func verify(e feed.Epoch, own feed.Checkpoint, v entry.VoteResponse) error {
	signed, err := v.Checkpoint.SigningBytes()
	if err != nil {
		return err
	}
	if !slices.Contains(e.Keys, hex.EncodeToString(v.Signature.PublicKey)) || !pledgeway.VerifyEd25519(v.Signature.PublicKey, signed, v.Signature.Signature) {
		return errors.New("the vote is not signed by a member")
	}
	mine, err := own.SigningBytes()
	if err != nil {
		return err
	}
	if !bytes.Equal(mine, signed) {
		return fmt.Errorf("member %x signed another batch %d than the one that was agreed on", v.Signature.PublicKey, own.Batch)
	}
	return nil
}
