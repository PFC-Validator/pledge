package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

const (
	batchSize      = 200
	requestTimeout = 10 * time.Second
)

// replica follows both topics, each on its own.
type replica struct {
	store      *store
	nodes      []topics.QueryClient
	sequencers []feed.SequencingClient
	committee  feed.Committee
	poll       time.Duration
}

func dial(addresses []string, useTLS bool) ([]*grpc.ClientConn, error) {
	transport := insecure.NewCredentials()
	if useTLS {
		transport = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	}
	var out []*grpc.ClientConn
	for _, a := range addresses {
		conn, err := grpc.NewClient(a, grpc.WithTransportCredentials(transport))
		if err != nil {
			return nil, err
		}
		out = append(out, conn)
	}
	return out, nil
}

// follow calls step until the subscription stops. step returns whether there
// is more to read at once. After a fault it is called for the next provider,
// from the cursor in the database.
func (r *replica) follow(ctx context.Context, name string, providers int, step func(ctx context.Context, provider int, first bool) (more bool, err error)) {
	provider, first := 0, true
	for ctx.Err() == nil {
		more, err := step(ctx, provider, first)
		var stop *stopError
		switch {
		case errors.As(err, &stop):
			log.Printf("%s topic stopped: %s", name, stop.reason)
			if err := r.store.contact(ctx, name, 0, stop.reason); err != nil {
				// Without the record nobody would see why, so try again.
				log.Printf("%s topic: %v", name, err)
				break
			}
			return
		case err != nil && ctx.Err() == nil:
			log.Printf("%s topic, provider %d: %v", name, provider+1, err)
			provider, first = (provider+1)%providers, true
		case err == nil:
			first = false
			if more {
				continue
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(r.poll):
		}
	}
}

// overlap starts a new connection one position back, so that a provider with
// another history is found out before anything of it is applied.
func overlap(cursor uint64, first bool) uint64 {
	if first && cursor > 0 {
		return cursor - 1
	}
	return cursor
}

func (r *replica) followResults(ctx context.Context) {
	r.follow(ctx, committed, len(r.nodes), func(ctx context.Context, provider int, first bool) (bool, error) {
		ctx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		cursor, _, err := r.store.cursor(ctx, committed)
		if err != nil {
			return false, err
		}
		node := r.nodes[provider]
		topic, err := node.Topic(ctx, &topics.QueryTopicRequest{Id: r.store.market.topic})
		if err != nil {
			return false, err
		}
		head := topic.Topic.NextSequence - 1
		if head < cursor {
			return false, fmt.Errorf("the provider is at %d, behind %d", head, cursor)
		}
		res, err := node.Entries(ctx, &topics.QueryEntriesRequest{Topic: r.store.market.topic, After: overlap(cursor, first), Limit: batchSize})
		if err == nil && res.Gap && res.FirstAvailable <= cursor+1 {
			// Only the overlap was pruned.
			res, err = node.Entries(ctx, &topics.QueryEntriesRequest{Topic: r.store.market.topic, After: cursor, Limit: batchSize})
		}
		if err != nil {
			return false, err
		}
		if res.Gap {
			return false, stopf("the entries after %d were pruned: the first available is %d, and the archive is %q", cursor, res.FirstAvailable, res.Archive)
		}
		if err := r.store.contact(ctx, committed, head, ""); err != nil {
			return false, err
		}
		if len(res.Entries) == 0 {
			return false, nil
		}
		if err := r.store.applyEntries(ctx, res.Entries); err != nil {
			return false, err
		}
		return res.Entries[len(res.Entries)-1].Sequence < head, nil
	})
}

func (r *replica) followSequence(ctx context.Context) {
	r.follow(ctx, certified, len(r.sequencers), func(ctx context.Context, provider int, first bool) (bool, error) {
		ctx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		_, batch, err := r.store.cursor(ctx, certified)
		if err != nil {
			return false, err
		}
		res, err := r.sequencers[provider].Batches(ctx, &feed.BatchesRequest{Market: r.store.market.id, After: overlap(batch, first), Limit: batchSize})
		if err != nil {
			return false, err
		}
		if res.Latest < batch {
			return false, fmt.Errorf("the provider is at batch %d, behind %d", res.Latest, batch)
		}
		if len(res.Batches) == 0 {
			if res.Latest > batch {
				return false, fmt.Errorf("the provider does not have batch %d", batch+1)
			}
			return false, r.store.contact(ctx, certified, 0, "")
		}
		head := res.Batches[len(res.Batches)-1].Checkpoint
		if err := r.store.applyBatches(ctx, r.committee, res.Batches); err != nil {
			return false, err
		}
		return head.Batch < res.Latest, r.store.contact(ctx, certified, head.Last, "")
	})
}

// anchorOf reads the entry that commits to a snapshot from the first node that
// has it.
func (r *replica) anchorOf(ctx context.Context, sequence uint64) (topics.Entry, error) {
	if sequence == 0 {
		return topics.Entry{}, errors.New("the snapshot has no position")
	}
	var faults error
	for _, node := range r.nodes {
		res, err := node.Entries(ctx, &topics.QueryEntriesRequest{Topic: r.store.market.topic, After: sequence - 1, Limit: 1})
		if err == nil && (res.Gap || len(res.Entries) != 1) {
			err = fmt.Errorf("the node does not have entry %d", sequence)
		}
		if err == nil {
			return res.Entries[0], nil
		}
		faults = errors.Join(faults, err)
	}
	return topics.Entry{}, faults
}

// backfill fills every gap from an archive, which answers like a node.
func (r *replica) backfill(ctx context.Context, archive topics.QueryClient) error {
	for {
		gaps, err := selectGaps(ctx, r.store.db)
		if err != nil || len(gaps) == 0 {
			return err
		}
		g := gaps[0]
		// One entry before and one after the gap have to be the known ones.
		res, err := archive.Entries(ctx, &topics.QueryEntriesRequest{Topic: r.store.market.topic, After: max(g.First, 2) - 2, Limit: batchSize})
		if err != nil {
			return err
		}
		if res.Gap || len(res.Entries) == 0 {
			return fmt.Errorf("the archive does not have entry %d", g.First)
		}
		if last := res.Entries[len(res.Entries)-1].Sequence; last < g.First {
			return fmt.Errorf("the archive ends at %d, in a gap that starts at %d", last, g.First)
		} else if last == g.Last {
			tail, err := archive.Entries(ctx, &topics.QueryEntriesRequest{Topic: r.store.market.topic, After: last, Limit: 1})
			if err != nil {
				return err
			}
			res.Entries = append(res.Entries, tail.Entries...)
		}
		if err := r.store.backfill(ctx, g.Last, res.Entries); err != nil {
			return err
		}
	}
}
