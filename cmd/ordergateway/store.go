package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// The queues, in the order in which reports list them.
var queues = []entry.Queue{entry.Queue_QUEUE_REGULAR, entry.Queue_QUEUE_CANCEL, entry.Queue_QUEUE_TRADE}

var queueNames = map[entry.Queue]string{
	entry.Queue_QUEUE_REGULAR: "regular", entry.Queue_QUEUE_CANCEL: "cancel", entry.Queue_QUEUE_TRADE: "trade",
}

func queueNamed(name string) (entry.Queue, error) {
	for q, n := range queueNames {
		if n == name {
			return q, nil
		}
	}
	return 0, fmt.Errorf("there is no queue %.80q", name)
}

// limits bound what is taken before it is acknowledged.
type limits struct {
	// backlog is the most unresolved requests of each queue, and signer the
	// most of one signer in a queue.
	backlog map[entry.Queue]int
	signer  int
}

var (
	errConflict = errors.New("the request ID was used for another request")
	errMissing  = errors.New("not found")
)

// errFull is a refusal before anything was stored.
type errFull struct{ why string }

func (e errFull) Error() string { return e.why }

// store is the gateway's disk. Everything it returns without an error was
// synced, so an acknowledgement never promises more than the disk has.
type store struct {
	db     *bolt.DB
	signer entry.Signer
	scope  string
	market string
	now    func() time.Time

	mu sync.Mutex
	// pending counts the unresolved requests of each queue, and of each
	// signer in it. The disk has the truth, and this is rebuilt from it.
	pending map[entry.Queue]int
	signers map[string]int

	// committed is how long requests waited for their outcomes.
	committed samples
}

var (
	bucketMeta     = []byte("meta")
	bucketIndex    = []byte("index")
	bucketOutcomes = []byte("outcomes")
	// bucketDrained has the first digest for every key, in the order in which
	// requests were drained.
	bucketDrained = []byte("drained")
	bucketBatches = []byte("batches")
	// bucketPlaces has the batch and position of each sequenced digest.
	bucketPlaces = []byte("places")
)

func bucketLog(q entry.Queue) []byte   { return []byte("log/" + queueNames[q]) }
func bucketDrain(q entry.Queue) []byte { return []byte("drain/" + queueNames[q]) }

func seqKey(n uint64) []byte { return binary.BigEndian.AppendUint64(nil, n) }

func seqOf(b []byte) uint64 {
	if len(b) != 8 {
		return 0
	}
	return binary.BigEndian.Uint64(b)
}

// openStore opens a gateway's file. ordering names how requests get their
// order. It cannot change later, because positions would change their meaning.
func openStore(path string, signer entry.Signer, chainID, market, ordering string) (*store, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// Concurrent requests share a sync.
	db.MaxBatchDelay = 2 * time.Millisecond
	s := &store{db: db, signer: signer, scope: chainID, market: market, now: time.Now, pending: map[entry.Queue]int{}, signers: map[string]int{}}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bucketMeta, bucketIndex, bucketOutcomes, bucketDrained, bucketBatches, bucketPlaces} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		for _, q := range queues {
			if _, err := tx.CreateBucketIfNotExists(bucketLog(q)); err != nil {
				return err
			}
			if _, err := tx.CreateBucketIfNotExists(bucketDrain(q)); err != nil {
				return err
			}
		}
		meta := tx.Bucket(bucketMeta)
		for k, v := range map[string]string{"gateway": signer.Gateway, "chain": chainID, "market": market, "ordering": ordering} {
			if was := meta.Get([]byte(k)); was == nil {
				if err := meta.Put([]byte(k), []byte(v)); err != nil {
					return err
				}
			} else if string(was) != v {
				return fmt.Errorf("%s belongs to %s %s and not %s", path, k, was, v)
			}
		}
		return nil
	})
	if err == nil {
		err = s.count()
	}
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return s, nil
}

func (s *store) close() error { return s.db.Close() }

func signerKey(q entry.Queue, signer string) string { return queueNames[q] + "/" + signer }

func (s *store) count() error {
	return s.db.View(func(tx *bolt.Tx) error {
		outcomes := tx.Bucket(bucketOutcomes)
		for _, q := range queues {
			if err := tx.Bucket(bucketLog(q)).ForEach(func(_, v []byte) error {
				var r entry.Record
				if err := r.Unmarshal(v); err != nil {
					return err
				}
				if outcomes.Get(r.Entry.Digest) == nil {
					s.pending[q]++
					s.signers[signerKey(q, r.Signer)]++
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// admit appends a request to its queue, or finds it there. Only a refusal
// leaves nothing on the disk.
func (s *store) admit(raw []byte, q entry.Signed, l limits) (r entry.Record, existing bool, err error) {
	// The counters are taken first, so that requests in flight count as well.
	release, full := s.take(q, l)
	done := false
	defer func() {
		if err != nil || existing || done {
			release()
		}
	}()
	err = s.db.Batch(func(tx *bolt.Tx) error {
		r, existing, done = entry.Record{}, false, false
		if at := tx.Bucket(bucketIndex).Get([]byte(q.Key())); at != nil {
			if err := r.Unmarshal(tx.Bucket(bucketLog(entry.Queue(at[0]))).Get(at[1:])); err != nil {
				return err
			}
			if !bytes.Equal(r.Entry.Digest, q.Digest) {
				return errConflict
			}
			existing = true
			return nil
		}
		if full != nil {
			return full
		}
		log := tx.Bucket(bucketLog(q.Queue))
		n, err := log.NextSequence()
		if err != nil {
			return err
		}
		var previous []byte
		if n > 1 {
			var last entry.Record
			if err := last.Unmarshal(log.Get(seqKey(n - 1))); err != nil {
				return err
			}
			if previous, err = last.Entry.Hash(); err != nil {
				return err
			}
		}
		r = entry.Record{Request: raw, Signer: q.Signer, RequestId: q.ID, Entry: entry.LogEntry{
			Gateway: s.signer.Gateway, ChainId: s.scope, Market: s.market, Queue: q.Queue, Sequence: n, Digest: q.Digest,
			UnixMs: s.now().UnixMilli(), Previous: previous,
		}}
		hash, err := r.Entry.Hash()
		if err != nil {
			return err
		}
		// The receipt is stored with the request, so that a retry gets the
		// same one even after a change of keys.
		receipt := s.receipt(r)
		receipt.UnixMs, receipt.Received = r.Entry.UnixMs, &entry.Received{Entry: hash}
		if r.Received, err = s.signer.Receipt(receipt); err != nil {
			return err
		}
		if err := put(log, seqKey(n), &r); err != nil {
			return err
		}
		// The queue may have brought it here from another gateway before.
		if v := tx.Bucket(bucketOutcomes).Get(q.Digest); v != nil {
			var o entry.Resolution
			if err := o.Unmarshal(v); err != nil {
				return err
			}
			if err := s.resolution(tx, r, o.Outcome); err != nil {
				return err
			}
			done = true
		}
		return tx.Bucket(bucketIndex).Put([]byte(q.Key()), append([]byte{byte(q.Queue)}, seqKey(n)...))
	})
	return r, existing, err
}

// take counts a request before it is stored. full says why there is no room.
func (s *store) take(q entry.Signed, l limits) (release func(), full error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	who := signerKey(q.Queue, q.Signer)
	switch {
	case s.pending[q.Queue] >= l.backlog[q.Queue]:
		full = errFull{fmt.Sprintf("the %s queue is full with %d requests", queueNames[q.Queue], s.pending[q.Queue])}
	case s.signers[who] >= l.signer:
		full = errFull{fmt.Sprintf("%s has %d unresolved requests in the %s queue", q.Signer, s.signers[who], queueNames[q.Queue])}
	}
	s.pending[q.Queue]++
	s.signers[who]++
	return func() { s.settled(q.Queue, q.Signer) }, full
}

func (s *store) settled(q entry.Queue, signer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	who := signerKey(q, signer)
	s.pending[q]--
	if s.signers[who]--; s.signers[who] <= 0 {
		delete(s.signers, who)
	}
}

func (s *store) depth(q entry.Queue) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending[q]
}

func put(b *bolt.Bucket, key []byte, m pledgeway.Marshaler) error {
	v, err := m.Marshal()
	if err != nil {
		return err
	}
	return b.Put(key, v)
}

func (s *store) receipt(r entry.Record) entry.Receipt {
	return entry.Receipt{
		ChainId: s.scope, Market: s.market, Queue: r.Entry.Queue, Sequence: r.Entry.Sequence,
		Signer: r.Signer, RequestId: r.RequestId, Digest: r.Entry.Digest,
	}
}

// progress is all that is known about one request.
type progress struct {
	record   entry.Record
	receipts []entry.SignedReceipt
	outcome  *entry.Outcome
	proof    *entry.Inclusion
}

// find returns the status of a request by its key.
func (s *store) find(key string) (progress, error) {
	var st progress
	err := s.db.View(func(tx *bolt.Tx) error {
		at := tx.Bucket(bucketIndex).Get([]byte(key))
		if at == nil {
			return errMissing
		}
		if err := st.record.Unmarshal(tx.Bucket(bucketLog(entry.Queue(at[0]))).Get(at[1:])); err != nil {
			return err
		}
		r := st.record
		st.receipts = append(st.receipts, r.Received)
		if r.Queued != nil {
			st.receipts = append(st.receipts, *r.Queued)
		}
		if place := tx.Bucket(bucketPlaces).Get(r.Entry.Digest); place != nil {
			var b feed.Batch
			if err := b.Unmarshal(tx.Bucket(bucketBatches).Get(place[:8])); err != nil {
				return err
			}
			proof, err := entry.Prove(b, seqOf(place[8:]))
			if err != nil {
				return err
			}
			st.proof = &proof
		}
		if v := tx.Bucket(bucketOutcomes).Get(r.Entry.Digest); v != nil {
			var o entry.Resolution
			if err := o.Unmarshal(v); err != nil {
				return err
			}
			if o.Receipt == nil {
				return fmt.Errorf("the outcome of %s has no receipt", key)
			}
			st.outcome, st.receipts = &o.Outcome, append(st.receipts, *o.Receipt)
		}
		return nil
	})
	return st, err
}

// records returns the log after a position.
func (s *store) records(q entry.Queue, after uint64, limit int) (out []entry.Record, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bucketLog(q)).Cursor()
		for k, v := c.Seek(seqKey(after + 1)); k != nil && len(out) < limit; k, v = c.Next() {
			var r entry.Record
			if err := r.Unmarshal(v); err != nil {
				return err
			}
			out = append(out, r)
		}
		return nil
	})
	return out, err
}

// head signs the length of a queue.
func (s *store) head(q entry.Queue) (entry.SignedHead, error) {
	h := entry.Head{ChainId: s.scope, Market: s.market, Queue: q, UnixMs: s.now().UnixMilli()}
	if err := s.db.View(func(tx *bolt.Tx) error {
		k, v := tx.Bucket(bucketLog(q)).Cursor().Last()
		if k == nil {
			return nil
		}
		var r entry.Record
		if err := r.Unmarshal(v); err != nil {
			return err
		}
		h.Sequence = r.Entry.Sequence
		var err error
		h.Entry, err = r.Entry.Hash()
		return err
	}); err != nil {
		return entry.SignedHead{}, err
	}
	return s.signer.Head(h)
}

// setQueued records the broker position of a request.
func (s *store) setQueued(q entry.Queue, sequence uint64, at entry.Queued) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		log := tx.Bucket(bucketLog(q))
		var r entry.Record
		if err := r.Unmarshal(log.Get(seqKey(sequence))); err != nil {
			return err
		}
		if r.Queued == nil {
			receipt := s.receipt(r)
			receipt.UnixMs, receipt.Queued = s.now().UnixMilli(), &at
			signed, err := s.signer.Receipt(receipt)
			if err != nil {
				return err
			}
			r.Queued = &signed
			if err := put(log, seqKey(sequence), &r); err != nil {
				return err
			}
		}
		return tx.Bucket(bucketDrain(q)).Put([]byte(markForwarded), seqKey(sequence))
	})
}

// mark reads one of a queue's numbers, such as its drain position.
func (s *store) mark(q entry.Queue, name string) (n uint64, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		n = seqOf(tx.Bucket(bucketDrain(q)).Get([]byte(name)))
		return nil
	})
	return n, err
}

func (s *store) setMark(q entry.Queue, name string, n uint64) error {
	return s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(bucketDrain(q)).Put([]byte(name), seqKey(n)) })
}

const (
	// markPosition is the last position with an outcome before it and at it.
	markPosition = "position"
	// markSingle is the last position to be sent in a transaction of its own.
	markSingle = "single"
	markPaused = "paused"
	keyFlight  = "flight"
)

// flight returns the transaction that may be on its way.
func (s *store) flight(q entry.Queue) (f *entry.Flight, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(bucketDrain(q)).Get([]byte(keyFlight))
		if v == nil {
			return nil
		}
		f = new(entry.Flight)
		return f.Unmarshal(v)
	})
	return f, err
}

// setFlight stores a transaction before it is sent, or forgets one that can
// never be committed any more.
func (s *store) setFlight(q entry.Queue, f *entry.Flight) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketDrain(q))
		if f == nil {
			return b.Delete([]byte(keyFlight))
		}
		return put(b, []byte(keyFlight), f)
	})
}

// resolved is one position of a queue that is done.
type resolved struct {
	position uint64
	// signed is nil when the position never had a usable request.
	signed  *entry.Signed
	outcome entry.Outcome
}

// resolve records outcomes together with the drain position and the end of the
// flight, so that a restart sees all of it or nothing.
func (s *store) resolve(q entry.Queue, done []resolved, position uint64, landed bool) error {
	var free []entry.Record
	err := s.db.Update(func(tx *bolt.Tx) error {
		free = nil
		outcomes := tx.Bucket(bucketOutcomes)
		for _, d := range done {
			if d.signed == nil || outcomes.Get(d.signed.Digest) != nil {
				continue
			}
			var r entry.Record
			if at := tx.Bucket(bucketIndex).Get([]byte(d.signed.Key())); at != nil {
				if err := r.Unmarshal(tx.Bucket(bucketLog(entry.Queue(at[0]))).Get(at[1:])); err != nil {
					return err
				}
			}
			if !bytes.Equal(r.Entry.Digest, d.signed.Digest) {
				// Another gateway's request is not in this one's log.
				if err := put(outcomes, d.signed.Digest, &entry.Resolution{Outcome: d.outcome}); err != nil {
					return err
				}
				continue
			}
			if err := s.resolution(tx, r, d.outcome); err != nil {
				return err
			}
			free = append(free, r)
		}
		b := tx.Bucket(bucketDrain(q))
		if landed {
			if err := b.Delete([]byte(keyFlight)); err != nil {
				return err
			}
		}
		if position <= seqOf(b.Get([]byte(markPosition))) {
			return nil
		}
		return b.Put([]byte(markPosition), seqKey(position))
	})
	if err != nil {
		return err
	}
	for _, r := range free {
		s.settled(r.Entry.Queue, r.Signer)
		s.committed.add(time.Duration(s.now().UnixMilli()-r.Entry.UnixMs) * time.Millisecond)
	}
	return nil
}

// resolution stores the outcome of a request of this gateway with its receipt.
func (s *store) resolution(tx *bolt.Tx, r entry.Record, o entry.Outcome) error {
	receipt := s.receipt(r)
	receipt.UnixMs, receipt.Outcome = s.now().UnixMilli(), &o
	signed, err := s.signer.Receipt(receipt)
	if err != nil {
		return err
	}
	return put(tx.Bucket(bucketOutcomes), r.Entry.Digest, &entry.Resolution{Outcome: o, Receipt: &signed})
}

// outcome returns what is recorded for a digest, or nil.
func (s *store) outcome(digest []byte) (o *entry.Outcome, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(bucketOutcomes).Get(digest)
		if v == nil {
			return nil
		}
		var r entry.Resolution
		err := r.Unmarshal(v)
		o = &r.Outcome
		return err
	})
	return o, err
}

// claim gives a key to the first digest that was drained for it.
func (s *store) claim(key string, digest []byte) (mine bool, err error) {
	err = s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketDrained)
		if was := b.Get([]byte(key)); was != nil {
			mine = bytes.Equal(was, digest)
			return nil
		}
		mine = true
		return b.Put([]byte(key), digest)
	})
	return mine, err
}

// oldest returns the first unresolved request of a queue after a position that
// is known to be resolved, or nil.
func (s *store) oldest(q entry.Queue) (first *entry.Record, err error) {
	err = s.db.Update(func(tx *bolt.Tx) error {
		drain, outcomes := tx.Bucket(bucketDrain(q)), tx.Bucket(bucketOutcomes)
		done := seqOf(drain.Get([]byte("oldest")))
		start := done
		c := tx.Bucket(bucketLog(q)).Cursor()
		for k, v := c.Seek(seqKey(done + 1)); k != nil; k, v = c.Next() {
			var r entry.Record
			if err := r.Unmarshal(v); err != nil {
				return err
			}
			if outcomes.Get(r.Entry.Digest) == nil {
				first = &r
				break
			}
			done = r.Entry.Sequence
		}
		if done == start {
			return nil
		}
		return drain.Put([]byte("oldest"), seqKey(done))
	})
	return first, err
}

// addBatch stores a certified batch and the positions it gives.
func (s *store) addBatch(b feed.Batch, digests [][]byte) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		if err := put(tx.Bucket(bucketBatches), seqKey(b.Checkpoint.Batch), &b); err != nil {
			return err
		}
		places := tx.Bucket(bucketPlaces)
		for i, d := range digests {
			// A digest keeps its first position.
			if d == nil || places.Get(d) != nil {
				continue
			}
			if err := places.Put(d, append(seqKey(b.Checkpoint.Batch), seqKey(b.Checkpoint.First+uint64(i))...)); err != nil {
				return err
			}
		}
		return nil
	})
}

// lastBatch returns the last certified batch, or nil.
func (s *store) lastBatch() (last *feed.Batch, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		k, v := tx.Bucket(bucketBatches).Cursor().Last()
		if k == nil {
			return nil
		}
		last = new(feed.Batch)
		return last.Unmarshal(v)
	})
	return last, err
}

// sequenced returns certified requests after a position.
func (s *store) sequenced(after uint64, limit int) (out []item, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bucketBatches).Cursor()
		// Go back from the end, because a relay is seldom far behind.
		k, v := c.Last()
		for ; k != nil; k, v = c.Prev() {
			var b feed.Batch
			if err := b.Unmarshal(v); err != nil {
				return err
			}
			if b.Checkpoint.First <= after+1 {
				break
			}
		}
		if k == nil {
			k, v = c.First()
		}
		for ; k != nil && len(out) < limit; k, v = c.Next() {
			var b feed.Batch
			if err := b.Unmarshal(v); err != nil {
				return err
			}
			for i, r := range b.Requests {
				if at := b.Checkpoint.First + uint64(i); at > after && len(out) < limit {
					out = append(out, item{at, r})
				}
			}
		}
		return nil
	})
	return out, err
}

// placed reports whether a digest has a certified position.
func (s *store) placed(digest []byte) (has bool, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		has = tx.Bucket(bucketPlaces).Get(digest) != nil
		return nil
	})
	return has, err
}
