package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
)

// replica is one member of the sequencing committee. No single one is
// trusted: a batch counts only with its certificate.
type replica struct {
	name   string
	submit entry.SequencerClient
	feed   feed.SequencingClient
}

// sequencing gets the regular orders their positions from a committee. Any
// gateway or relay can do this for orders that others submitted.
type sequencing struct {
	replicas  []replica
	committee feed.Committee
	rules     entry.Rules
	store     *store
	node      *node
	resend    time.Duration
	now       func() time.Time

	at      feed.Position
	offered map[string]time.Time
}

func loadCommittee(path string) (feed.Committee, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c feed.Committee
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, c.Validate()
}

// resume starts after the last batch that was verified and stored.
func (s *sequencing) resume() error {
	last, err := s.store.lastBatch()
	if err != nil || last == nil {
		return err
	}
	d, err := last.Checkpoint.Digest()
	s.at = feed.Position{Batch: last.Checkpoint.Batch, Last: last.Checkpoint.Last, Digest: d}
	return err
}

// next is the certified order, from this gateway's own copy of it.
func (s *sequencing) next(_ context.Context, after uint64, limit int) ([]item, error) {
	return s.store.sequenced(after, limit)
}

func (s *sequencing) read(body []byte) (entry.Signed, error) {
	_, q, err := s.rules.FromSequence(body)
	return q, err
}

// step collects new batches and offers the orders that have no position yet.
func (s *sequencing) step(ctx context.Context) (progress bool, err error) {
	progress, err = s.collect(ctx)
	return progress, errors.Join(err, s.offer(ctx))
}

// collect takes certified batches from whichever replica has them. Withheld
// or forged data from one is made up for by any other.
func (s *sequencing) collect(ctx context.Context) (progress bool, trouble error) {
	for _, r := range s.replicas {
		ask, cancel := context.WithTimeout(ctx, 5*time.Second)
		res, err := r.feed.Batches(ask, &feed.BatchesRequest{Market: s.rules.Market, After: s.at.Batch, Limit: 50})
		cancel()
		if err != nil {
			trouble = errors.Join(trouble, fmt.Errorf("replica %s: %w", r.name, err))
			continue
		}
		for _, b := range res.Batches {
			if b.Checkpoint.Batch <= s.at.Batch {
				continue
			}
			at, requests, err := s.committee.Verify(s.rules.ChainID, s.rules.Market, s.at, b)
			if err != nil {
				trouble = errors.Join(trouble, fmt.Errorf("replica %s: %w", r.name, err))
				break
			}
			digests := make([][]byte, len(requests))
			for i := range requests {
				if q, err := s.read(b.Requests[i]); err != nil {
					log.Printf("the committee certified an invalid request at position %d: %v", b.Checkpoint.First+uint64(i), err)
				} else {
					digests[i] = q.Digest
				}
			}
			if err := s.store.addBatch(b, digests); err != nil {
				return progress, err
			}
			s.at, progress = at, true
		}
	}
	return progress, trouble
}

// offer hands orders without a position to every replica, and again after a
// while, because a replica can lose or withhold them.
func (s *sequencing) offer(ctx context.Context) error {
	const queue = entry.Queue_QUEUE_REGULAR
	done, err := s.store.mark(queue, markForwarded)
	if err != nil {
		return err
	}
	records, err := s.store.records(queue, done, 1000)
	if err != nil || len(records) == 0 {
		return err
	}
	head, err := s.node.head(ctx)
	if err != nil {
		return err
	}
	var trouble error
	front := done
	for _, r := range records {
		closed, err := s.closed(ctx, head, r)
		if err != nil {
			return err
		}
		if closed {
			delete(s.offered, string(r.Entry.Digest))
			if front == r.Entry.Sequence-1 {
				front = r.Entry.Sequence
			}
			continue
		}
		if s.now().Sub(s.offered[string(r.Entry.Digest)]) < s.resend {
			continue
		}
		taken := false
		for _, p := range s.replicas {
			ask, cancel := context.WithTimeout(ctx, 2*time.Second)
			_, err := p.submit.Submit(ask, &entry.SubmitRequest{Request: r.Request})
			cancel()
			if err != nil {
				trouble = fmt.Errorf("replica %s: %w", p.name, err)
			}
			taken = taken || err == nil
		}
		if !taken {
			break
		}
		s.offered[string(r.Entry.Digest)] = s.now()
	}
	if front > done {
		trouble = errors.Join(trouble, s.store.setMark(queue, markForwarded, front))
	}
	return trouble
}

// closed reports whether an order needs no position any more.
func (s *sequencing) closed(ctx context.Context, head clock, r entry.Record) (bool, error) {
	if has, err := s.store.placed(r.Entry.Digest); err != nil || has {
		return has, err
	}
	if o, err := s.store.outcome(r.Entry.Digest); err != nil || o != nil {
		return o != nil, err
	}
	q, err := s.rules.Check(r.Request)
	if err != nil || !head.passed(q.Deadline) {
		return false, err
	}
	opened, seen, err := s.node.opened(ctx, hex.EncodeToString(r.Entry.Digest))
	if err != nil {
		return false, err
	}
	o := entry.Outcome{State: entry.State_STATE_EXPIRED, Height: seen, Reason: "the deadline passed before the committee gave the order a position"}
	if opened > 0 {
		o = entry.Outcome{State: entry.State_STATE_ACCEPTED, Height: opened}
	} else if seen < head.height {
		return false, nil
	}
	return true, s.store.resolve(entry.Queue_QUEUE_REGULAR, []resolved{{signed: &q, outcome: o}}, 0, false)
}
