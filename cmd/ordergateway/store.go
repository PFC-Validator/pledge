package main

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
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

// maxAside is how many requests of one signer can wait beside a queue, because
// the chain does not take them, before the signer has to stop.
const maxAside = 16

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
	// terms says what the receipts promise. Without them they promise nothing.
	terms *terms

	mu sync.Mutex
	// pending counts the unresolved requests of each queue, and signers those
	// of each signer in it. What stepped aside counts in aside and signers
	// only, so that it takes no room from others. The disk has the truth, and
	// this is rebuilt from it.
	pending map[entry.Queue]weight
	// waits has the settlements among them that can keep others waiting.
	waits map[entry.Queue][]entry.Waiting
	// claims counts the settlements that stepped aside. Each has its turn
	// before all others once the market takes it.
	claims  map[entry.Queue]int
	signers map[string]int
	aside   map[string]int
	// unrecorded counts what stepped aside and is not on the chain in any way.
	unrecorded map[entry.Queue]int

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
	// bucketPlaces has the batch and position of each sequenced request, by its
	// signed digest.
	bucketPlaces = []byte("places")
)

func bucketLog(q entry.Queue) []byte   { return []byte("log/" + queueNames[q]) }
func bucketDrain(q entry.Queue) []byte { return []byte("drain/" + queueNames[q]) }

// bucketAside has the requests that stepped aside, by their digests.
func bucketAside(q entry.Queue) []byte { return []byte("aside/" + queueNames[q]) }

func seqKey(n uint64) []byte { return binary.BigEndian.AppendUint64(nil, n) }

func seqOf(b []byte) uint64 {
	if len(b) != 8 {
		return 0
	}
	return binary.BigEndian.Uint64(b)
}

// storeFormat changes with the meaning of what the file has.
const storeFormat = "2"

// openStore opens a gateway's file. ordering names how requests get their
// order. It cannot change later, because positions would change their meaning.
func openStore(path string, signer entry.Signer, chainID, market, ordering string) (*store, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// Concurrent requests share a sync.
	db.MaxBatchDelay = 2 * time.Millisecond
	s := &store{db: db, signer: signer, scope: chainID, market: market, now: time.Now, pending: map[entry.Queue]weight{}, waits: map[entry.Queue][]entry.Waiting{}, signers: map[string]int{}, aside: map[string]int{}, claims: map[entry.Queue]int{}, unrecorded: map[entry.Queue]int{}}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bucketMeta, bucketIndex, bucketOutcomes, bucketDrained, bucketBatches, bucketPlaces} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		for _, q := range queues {
			for _, b := range [][]byte{bucketLog(q), bucketDrain(q), bucketAside(q)} {
				if _, err := tx.CreateBucketIfNotExists(b); err != nil {
					return err
				}
			}
		}
		meta := tx.Bucket(bucketMeta)
		// The first files had no format. A gateway that begins a new file under
		// its old name would give the old positions to other requests.
		if was := string(meta.Get([]byte("format"))); was != storeFormat {
			if meta.Get([]byte("gateway")) != nil {
				return fmt.Errorf("%s was written by another version of this program: its format is %q and not %q. Finish its requests with the program that wrote it, and keep it. Then start this one with an empty -dir and with a new gateway name in -keys", path, was, storeFormat)
			}
			if err := meta.Put([]byte("format"), []byte(storeFormat)); err != nil {
				return err
			}
		}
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
				if outcomes.Get(signedDigest(r)) != nil {
					return nil
				}
				s.signers[signerKey(q, r.Signer)]++
				var body entry.Request
				if err := body.Unmarshal(r.Request); err != nil {
					return err
				}
				signed := entry.Signed{Request: body, Queue: q, Signer: r.Signer, Digest: r.Entry.Digest}
				if tx.Bucket(bucketAside(q)).Get(signedDigest(r)) != nil {
					s.asideOf(signed, 1)
					return nil
				}
				s.enter(signed)
				return nil
			}); err != nil {
				return err
			}
			if err := tx.Bucket(bucketAside(q)).ForEach(func(_, v []byte) error {
				var a entry.Aside
				err := a.Unmarshal(v)
				if !a.OnRecord {
					s.unrecorded[q]++
				}
				return err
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
			if !bytes.Equal(signedDigest(r), q.SignedDigest) {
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
			Previous: previous,
		}}
		// The receipt is stored with the request, so that a retry gets the
		// same one even after a change of keys.
		promise, err := s.promise(q)
		if err != nil {
			return err
		}
		r.Entry.UnixMs = s.stamp()
		hash, err := r.Entry.Hash()
		if err != nil {
			return err
		}
		receipt := s.receipt(r)
		receipt.SignedDigest = q.SignedDigest
		receipt.UnixMs, receipt.Received = r.Entry.UnixMs, &entry.Received{Entry: hash, Promise: promise}
		if r.Received, err = s.signer.Receipt(receipt); err != nil {
			return err
		}
		if err := put(log, seqKey(n), &r); err != nil {
			return err
		}
		// The queue may have brought it here from another gateway before.
		if v := tx.Bucket(bucketOutcomes).Get(q.SignedDigest); v != nil {
			var o entry.Resolution
			if err := o.Unmarshal(v); err != nil {
				return err
			}
			if err := s.resolution(tx, r, o.Outcome, nil); err != nil {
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
	full = s.full(q, l)
	s.enter(q)
	s.signers[signerKey(q.Queue, q.Signer)]++
	return func() { s.settled(q, false) }, full
}

// enter and leave count a request that waits in a queue. The caller has the
// lock.
func (s *store) enter(q entry.Signed) {
	s.pending[q.Queue] = s.pending[q.Queue].plus(weigh(q.Request), 1)
	if command(q) {
		s.waits[q.Queue] = append(s.waits[q.Queue], entry.Waiting{Matcher: q.Signer, Digest: q.Digest})
	}
}

func (s *store) leave(q entry.Signed) {
	s.pending[q.Queue] = s.pending[q.Queue].plus(weigh(q.Request), -1)
	if command(q) {
		// A repeated request is counted twice for a moment, and its first copy
		// has the place.
		has := s.waits[q.Queue]
		for i := len(has) - 1; i >= 0; i-- {
			if bytes.Equal(has[i].Digest, q.Digest) {
				s.waits[q.Queue] = slices.Delete(has, i, i+1)
				return
			}
		}
	}
}

// asideOf counts one that stepped aside, or no longer waits there.
func (s *store) asideOf(q entry.Signed, n int) {
	who := signerKey(q.Queue, q.Signer)
	if s.aside[who] += n; s.aside[who] <= 0 {
		delete(s.aside, who)
	}
	if command(q) {
		s.claims[q.Queue] += n
	}
}

// ahead lists the settlements that wait in a queue, but not the request's own.
func (s *store) ahead(q entry.Queue, digest []byte) []entry.Waiting {
	return slices.DeleteFunc(slices.Clone(s.waits[q]), func(w entry.Waiting) bool { return bytes.Equal(w.Digest, digest) })
}

// promise says by when a request that take has counted is on the chain, or why
// the gateway does not take it.
func (s *store) promise(q entry.Signed) (*entry.Promise, error) {
	s.mu.Lock()
	ahead, waiting := s.pending[q.Queue].plus(weigh(q.Request), -1).plus(weight{requests: 1, alone: 1}, s.claims[q.Queue]), s.ahead(q.Queue, q.Digest)
	s.mu.Unlock()
	return s.terms.accept(q, ahead, waiting)
}

// room says why there is no room for a request, or nothing.
func (s *store) room(q entry.Signed, l limits) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.full(q, l)
}

// full lets a signer have no more than what is still free for all others. A
// queue then has room for another signer however much a few of them send.
func (s *store) full(q entry.Signed, l limits) error {
	who := signerKey(q.Queue, q.Signer)
	has, free := s.signers[who], l.backlog[q.Queue]-s.pending[q.Queue].requests
	switch {
	case s.aside[who] >= maxAside:
		return errFull{fmt.Sprintf("the chain does not take %d requests of %s in the %s queue. They wait until their deadlines", s.aside[who], q.Signer, queueNames[q.Queue])}
	case has >= l.signer:
		return errFull{fmt.Sprintf("%s has %d unresolved requests in the %s queue", q.Signer, has, queueNames[q.Queue])}
	case has >= free:
		return errFull{fmt.Sprintf("the %s queue is full for %s, who has %d of its %d requests", queueNames[q.Queue], q.Signer, has, s.pending[q.Queue].requests)}
	}
	return nil
}

func (s *store) settled(q entry.Signed, aside bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	who := signerKey(q.Queue, q.Signer)
	if aside {
		s.asideOf(q, -1)
	} else {
		s.leave(q)
	}
	less(s.signers, who)
}

func less(counts map[string]int, who string) {
	if counts[who]--; counts[who] <= 0 {
		delete(counts, who)
	}
}

// asides counts what stepped aside from a queue.
func (s *store) asides(q entry.Queue) (n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for who, has := range s.aside {
		if strings.HasPrefix(who, queueNames[q]+"/") {
			n += has
		}
	}
	return n
}

func (s *store) depth(q entry.Queue) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending[q].requests
}

func put(b *bolt.Bucket, key []byte, m pledgeway.Marshaler) error {
	v, err := m.Marshal()
	if err != nil {
		return err
	}
	return b.Put(key, v)
}

// stamp is the time that the gateway signs, in milliseconds. It is never before
// the last block that the gateway has seen, or a clock that is slow would make
// its promises start in the future. So it is read after the promise.
func (s *store) stamp() int64 {
	now := s.now().UnixMilli()
	if s.terms != nil {
		now = max(now, s.terms.clock().unix*1000)
	}
	return now
}

// signedDigest is what outcomes, places and what stepped aside are found by. By
// the intent's ID one order would get what became of another mandate's.
func signedDigest(r entry.Record) []byte { return r.Received.Receipt.SignedDigest }

func (s *store) receipt(r entry.Record) entry.Receipt {
	return entry.Receipt{
		ChainId: s.scope, Market: s.market, Queue: r.Entry.Queue, Sequence: r.Entry.Sequence,
		Signer: r.Signer, RequestId: r.RequestId, Digest: r.Entry.Digest, SignedDigest: signedDigest(r),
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
		if place := tx.Bucket(bucketPlaces).Get(signedDigest(r)); place != nil {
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
		if v := tx.Bucket(bucketOutcomes).Get(signedDigest(r)); v != nil {
			var o entry.Resolution
			if err := o.Unmarshal(v); err != nil {
				return err
			}
			if o.Receipt == nil {
				return fmt.Errorf("the outcome of %s has no receipt", key)
			}
			if o.SteppedAside != nil {
				st.receipts = append(st.receipts, *o.SteppedAside)
			}
			st.outcome, st.receipts = &o.Outcome, append(st.receipts, *o.Receipt)
		} else if v := tx.Bucket(bucketAside(r.Entry.Queue)).Get(signedDigest(r)); v != nil {
			var a entry.Aside
			if err := a.Unmarshal(v); err != nil {
				return err
			}
			if a.Receipt != nil {
				st.receipts = append(st.receipts, *a.Receipt)
			}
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
	h := entry.Head{ChainId: s.scope, Market: s.market, Queue: q, UnixMs: s.stamp()}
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
			if s.terms != nil {
				s.mu.Lock()
				waiting, claims := s.ahead(q, r.Entry.Digest), uint64(s.claims[q])
				s.mu.Unlock()
				at.Promise = s.terms.queued(q, claims+uint64(at.Offset)+1-min(uint64(at.Offset)+1, seqOf(tx.Bucket(bucketDrain(q)).Get([]byte(markPosition)))), waiting)
			}
			receipt := s.receipt(r)
			receipt.UnixMs, receipt.Queued = s.stamp(), &at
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
	return s.setMarks(q, map[string]uint64{name: n})
}

func (s *store) setMarks(q entry.Queue, marks map[string]uint64) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		for name, n := range marks {
			if err := tx.Bucket(bucketDrain(q)).Put([]byte(name), seqKey(n)); err != nil {
				return err
			}
		}
		return nil
	})
}

const (
	// markPosition is the last position that is done, as are those before it.
	// What stepped aside is done as far as the queue goes.
	markPosition = "position"
	markPaused   = "paused"
	// markHeld is the settlement that keeps the queue waiting, markSince the
	// block from which on, and markFree the one before which none can do it
	// again. A restart must not begin a new count, because others were promised
	// a block.
	markHeld  = "held"
	markSince = "since"
	markFree  = "free"
	keyFlight = "flight"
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
	// signed is nil when there is nothing to record for the position.
	signed  *entry.Signed
	body    []byte
	outcome entry.Outcome
}

// own returns this gateway's record of a request, or nil when only another
// gateway has it.
func (s *store) own(tx *bolt.Tx, q entry.Signed) (*entry.Record, error) {
	at := tx.Bucket(bucketIndex).Get([]byte(q.Key()))
	if at == nil {
		return nil, nil
	}
	var r entry.Record
	if err := r.Unmarshal(tx.Bucket(bucketLog(entry.Queue(at[0]))).Get(at[1:])); err != nil || !bytes.Equal(signedDigest(r), q.SignedDigest) {
		return nil, err
	}
	return &r, nil
}

// passing is why a request steps aside.
type passing struct {
	why string
	// refused is a transaction in which the chain refused it, if there is one.
	refused string
	// recorded means that the chain has it already, and landed ends the flight.
	recorded, landed bool
}

// stepAside lets the queue go on without a request, and signs that it did.
func (s *store) stepAside(q entry.Queue, r resolved, p passing) error {
	recorded := p.recorded || p.refused != ""
	var added, own bool
	var unrecorded int
	err := s.db.Update(func(tx *bolt.Tx) error {
		added, own, unrecorded = false, false, 0
		b := tx.Bucket(bucketAside(q))
		a := entry.Aside{Position: r.position, Body: r.body, Digest: r.signed.SignedDigest}
		if was := b.Get(r.signed.SignedDigest); was != nil {
			if err := a.Unmarshal(was); err != nil {
				return err
			}
			if recorded && !a.OnRecord {
				unrecorded = -1
			}
		} else {
			added = true
			if !recorded {
				unrecorded = 1
			}
			mine, err := s.own(tx, *r.signed)
			if err != nil {
				return err
			}
			if own = mine != nil; own {
				if a.Receipt, err = s.asideReceipt(*mine, p.why, recorded); err != nil {
					return err
				}
			}
		}
		a.OnRecord = a.OnRecord || recorded
		a.RefusedTxHash = cmp.Or(p.refused, a.RefusedTxHash)
		if p.landed {
			if err := tx.Bucket(bucketDrain(q)).Delete([]byte(keyFlight)); err != nil {
				return err
			}
		}
		return put(b, r.signed.SignedDigest, &a)
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unrecorded[q] += unrecorded
	if added && own {
		s.leave(*r.signed)
		s.asideOf(*r.signed, 1)
	}
	return nil
}

func (s *store) asideReceipt(r entry.Record, why string, recorded bool) (*entry.SignedReceipt, error) {
	receipt := s.receipt(r)
	receipt.SteppedAside = &entry.SteppedAside{Reason: why}
	if s.terms != nil {
		s.mu.Lock()
		before := s.unrecorded[r.Entry.Queue] + s.claims[r.Entry.Queue]
		s.mu.Unlock()
		receipt.SteppedAside.Height, receipt.SteppedAside.ByHeight = s.terms.aside(before)
		if recorded {
			receipt.SteppedAside.ByHeight = 0
		}
	}
	receipt.UnixMs = s.stamp()
	signed, err := s.signer.Receipt(receipt)
	return &signed, err
}

// waiting lists what stepped aside from a queue, in its order.
func (s *store) waiting(q entry.Queue) (out []entry.Aside, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketAside(q)).ForEach(func(_, v []byte) error {
			var a entry.Aside
			err := a.Unmarshal(v)
			out = append(out, a)
			return err
		})
	})
	slices.SortFunc(out, func(a, b entry.Aside) int { return cmp.Compare(a.Position, b.Position) })
	return out, err
}

func (s *store) isAside(q entry.Queue, digest []byte) (is bool, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		is = tx.Bucket(bucketAside(q)).Get(digest) != nil
		return nil
	})
	return is, err
}

// resolve records outcomes together with the drain position and the end of the
// flight, so that a restart sees all of it or nothing.
func (s *store) resolve(q entry.Queue, done []resolved, position uint64, landed bool) error {
	type freed struct {
		signed entry.Signed
		since  int64
		aside  bool
	}
	var free []freed
	var unrecorded int
	err := s.db.Update(func(tx *bolt.Tx) error {
		free, unrecorded = nil, 0
		outcomes, asides := tx.Bucket(bucketOutcomes), tx.Bucket(bucketAside(q))
		for _, d := range done {
			if d.signed == nil || outcomes.Get(d.signed.SignedDigest) != nil {
				continue
			}
			waited := asides.Get(d.signed.SignedDigest)
			var a entry.Aside
			if waited != nil {
				if err := a.Unmarshal(waited); err != nil {
					return err
				}
				if !a.OnRecord {
					unrecorded++
				}
				if d.outcome.State != entry.State_STATE_REFUSED && d.outcome.RefusedTxHash == "" {
					d.outcome.RefusedTxHash = a.RefusedTxHash
				}
				if err := asides.Delete(d.signed.SignedDigest); err != nil {
					return err
				}
			}
			r, err := s.own(tx, *d.signed)
			if err != nil {
				return err
			}
			if r == nil {
				if err := put(outcomes, d.signed.SignedDigest, &entry.Resolution{Outcome: d.outcome}); err != nil {
					return err
				}
				continue
			}
			if err := s.resolution(tx, *r, d.outcome, a.Receipt); err != nil {
				return err
			}
			free = append(free, freed{*d.signed, r.Entry.UnixMs, waited != nil})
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
	s.mu.Lock()
	s.unrecorded[q] -= unrecorded
	s.mu.Unlock()
	for _, f := range free {
		s.settled(f.signed, f.aside)
		s.committed.add(time.Duration(s.stamp()-f.since) * time.Millisecond)
	}
	return nil
}

// friends calls know for the signers that brought something to the chain.
func (s *store) friends(know func(string)) error {
	return s.db.View(func(tx *bolt.Tx) error {
		for _, q := range queues {
			if err := tx.Bucket(bucketLog(q)).ForEach(func(_, v []byte) error {
				var r entry.Record
				if err := r.Unmarshal(v); err != nil {
					return err
				}
				b := tx.Bucket(bucketOutcomes).Get(signedDigest(r))
				if b == nil {
					return nil
				}
				var o entry.Resolution
				if err := o.Unmarshal(b); err != nil {
					return err
				}
				switch o.Outcome.State {
				case entry.State_STATE_ACCEPTED, entry.State_STATE_SETTLED, entry.State_STATE_CANCELLED:
					know(r.Signer)
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// resolution stores the outcome of a request of this gateway with its receipt.
func (s *store) resolution(tx *bolt.Tx, r entry.Record, o entry.Outcome, aside *entry.SignedReceipt) error {
	receipt := s.receipt(r)
	receipt.UnixMs, receipt.Outcome = s.stamp(), &o
	signed, err := s.signer.Receipt(receipt)
	if err != nil {
		return err
	}
	return put(tx.Bucket(bucketOutcomes), signedDigest(r), &entry.Resolution{Outcome: o, Receipt: &signed, SteppedAside: aside})
}

// outcome returns what is recorded for a signed digest, or nil.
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
			if outcomes.Get(signedDigest(r)) == nil {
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

// placed reports whether a signed digest has a certified position.
func (s *store) placed(digest []byte) (has bool, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		has = tx.Bucket(bucketPlaces).Get(digest) != nil
		return nil
	})
	return has, err
}
