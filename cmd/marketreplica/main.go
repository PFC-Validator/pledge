// Command marketreplica rebuilds a public market's order book and history in
// PostgreSQL from what the venue commits on its x/topics results topic, and
// serves reads from there. It also follows the certified order of requests,
// which it verifies and shows, and which never changes the book.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

const maxSnapshotBytes = 1 << 30

type options struct {
	database, listen  string
	market            market
	nodes, sequencers []string
	committee         string
	snapshot, archive string
	tls               bool
	poll, silence     time.Duration
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	o, err := parse(os.Args[1:])
	if err == nil {
		err = run(ctx, o, nil)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func parse(args []string) (options, error) {
	var o options
	f := flag.NewFlagSet("marketreplica", flag.ContinueOnError)
	f.StringVar(&o.database, "database", os.Getenv("MARKETREPLICA_DATABASE"), "PostgreSQL connection string (or MARKETREPLICA_DATABASE)")
	f.StringVar(&o.listen, "listen", "127.0.0.1:8092", "address to serve reads on")
	f.StringVar(&o.market.chainID, "chain-id", "", "chain of the market")
	f.StringVar(&o.market.id, "market", "", "market ID")
	f.StringVar(&o.market.topic, "topic", "", "the market's results topic")
	nodes := f.String("nodes", "127.0.0.1:9090", "gRPC addresses of nodes you run or trust, with commas")
	sequencers := f.String("sequencers", "", "gRPC addresses of sequencing replicas, with commas (empty leaves out the certified order)")
	f.StringVar(&o.committee, "committee", "", "JSON file with the registered sequencing committee")
	f.StringVar(&o.snapshot, "snapshot", "", "URL or file of a book to start from after a gap")
	f.StringVar(&o.archive, "archive", "", "gRPC address of a node that has the entries of the gaps")
	f.BoolVar(&o.tls, "tls", false, "use TLS to the gRPC addresses")
	f.DurationVar(&o.poll, "poll", time.Second, "time between two reads when nothing is new")
	f.DurationVar(&o.silence, "silence", 15*time.Second, "time without an answer from a node after which an unknown order is no longer reported as absent")
	if err := f.Parse(args); err != nil {
		return o, err
	}
	if o.database == "" || o.market.chainID == "" || o.market.id == "" || o.market.topic == "" || o.poll <= 0 {
		return o, errors.New("-database, -chain-id, -market and -topic are required, and -poll is positive")
	}
	o.nodes = strings.Split(*nodes, ",")
	if *sequencers != "" {
		o.sequencers = strings.Split(*sequencers, ",")
	}
	if (len(o.sequencers) > 0) != (o.committee != "") {
		return o, errors.New("-sequencers and -committee go together")
	}
	return o, nil
}

// run serves until ctx ends. prepare lets a test change the store.
func run(ctx context.Context, o options, prepare func(*store)) error {
	s, err := openStore(ctx, o.database, o.market)
	if err != nil {
		return err
	}
	defer s.db.Close()
	if prepare != nil {
		prepare(s)
	}
	r := &replica{store: s, poll: o.poll}
	if o.committee != "" {
		b, err := os.ReadFile(o.committee)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &r.committee); err != nil {
			return err
		}
		if err := r.committee.Validate(); err != nil {
			return err
		}
	}
	nodes, err := dial(o.nodes, o.tls)
	if err != nil {
		return err
	}
	for _, c := range nodes {
		defer c.Close()
		r.nodes = append(r.nodes, topics.NewQueryClient(c))
	}
	sequencers, err := dial(o.sequencers, o.tls)
	if err != nil {
		return err
	}
	for _, c := range sequencers {
		defer c.Close()
		r.sequencers = append(r.sequencers, feed.NewSequencingClient(c))
	}
	if o.snapshot != "" {
		if err := r.start(ctx, o.snapshot); err != nil {
			return fmt.Errorf("snapshot: %w", err)
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	var tasks sync.WaitGroup
	defer tasks.Wait()
	defer cancel()
	tasks.Go(func() { r.followResults(ctx) })
	if len(r.sequencers) > 0 {
		tasks.Go(func() { r.followSequence(ctx) })
	}
	if o.archive != "" {
		archive, err := dial([]string{o.archive}, o.tls)
		if err != nil {
			return err
		}
		defer archive[0].Close()
		tasks.Go(func() {
			if err := r.backfill(ctx, topics.NewQueryClient(archive[0])); err != nil {
				log.Printf("history stays incomplete: %v", err)
			}
		})
	}
	web := &http.Server{Addr: o.listen, Handler: (&server{s, o.silence}).handler(), ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second}
	tasks.Go(func() {
		<-ctx.Done()
		grace, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = web.Shutdown(grace)
	})
	log.Printf("serving %s on %s", o.market.id, o.listen)
	if err := web.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// start loads a snapshot, and checks it against the chain. One that this
// replica is past already is ignored, so the flag can stay set.
func (r *replica) start(ctx context.Context, from string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	b, err := readSnapshot(ctx, from)
	if err != nil {
		return err
	}
	var snapshot feed.Snapshot
	if err := snapshot.Unmarshal(b); err != nil {
		return err
	}
	cursor, _, err := r.store.cursor(ctx, committed)
	if err != nil {
		return err
	}
	if snapshot.Sequence <= cursor {
		log.Printf("the snapshot is at %d and this replica at %d: not used", snapshot.Sequence, cursor)
		return nil
	}
	anchor, err := r.anchorOf(ctx, snapshot.Sequence)
	if err != nil {
		return err
	}
	return r.store.restore(ctx, snapshot, anchor)
}

func readSnapshot(ctx context.Context, from string) ([]byte, error) {
	if !strings.HasPrefix(from, "http://") && !strings.HasPrefix(from, "https://") {
		return os.ReadFile(from)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, from, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %s", from, res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxSnapshotBytes+1))
	if err == nil && len(b) > maxSnapshotBytes {
		err = errors.New("the snapshot is too large")
	}
	return b, err
}
