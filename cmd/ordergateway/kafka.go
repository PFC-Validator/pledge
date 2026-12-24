package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
)

// routing assigns each queue of the market to one partition. All gateways of
// a market use the same version of it. Offsets mean nothing under another
// one, so a gateway keeps to the version it started with.
type routing struct {
	Version uint32           `json:"version"`
	Cluster string           `json:"cluster"`
	Queues  map[string]route `json:"queues"`
}

type route struct {
	Topic     string `json:"topic"`
	TopicID   string `json:"topic_id"`
	Partition int32  `json:"partition"`
}

func loadRouting(path string) (routing, error) {
	var r routing
	b, err := os.ReadFile(path)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, fmt.Errorf("%s: %w", path, err)
	}
	used := map[string]bool{}
	for _, q := range queues {
		at, ok := r.Queues[queueNames[q]]
		key := fmt.Sprintf("%s/%d", at.Topic, at.Partition)
		if !ok || at.Topic == "" || at.TopicID == "" || used[key] {
			return r, fmt.Errorf("%s: the %s queue needs a partition of its own", path, queueNames[q])
		}
		used[key] = true
	}
	if r.Version == 0 || r.Cluster == "" || len(r.Queues) != len(queues) {
		return r, fmt.Errorf("%s: a version, a cluster and %d queues are needed", path, len(queues))
	}
	return r, nil
}

// name identifies the assignment in the gateway's store.
func (r routing) name() string {
	return "kafka/" + r.Cluster + "/" + strconv.FormatUint(uint64(r.Version), 10)
}

// errUnsafe is a setup under which an acknowledged request could disappear. It
// does not mend itself.
type errUnsafe struct{ error }

func unsafe(format string, args ...any) error { return errUnsafe{fmt.Errorf(format, args...)} }

// checkCluster compares the brokers with the assignment. Any error but an
// errUnsafe can pass.
func checkCluster(ctx context.Context, admin *kadm.Client, r routing) error {
	for name, at := range r.Queues {
		m, err := admin.Metadata(ctx, at.Topic)
		if err != nil {
			return err
		}
		t := m.Topics[at.Topic]
		p, ok := t.Partitions[at.Partition]
		switch {
		case m.Cluster != r.Cluster:
			return unsafe("the brokers are cluster %s and not %s", m.Cluster, r.Cluster)
		case t.Err != nil:
			return fmt.Errorf("topic %s: %w", at.Topic, t.Err)
		case t.ID.String() != at.TopicID:
			return unsafe("topic %s has ID %s and not %s", at.Topic, t.ID, at.TopicID)
		case !ok || p.Err != nil:
			return fmt.Errorf("topic %s has no partition %d for the %s queue", at.Topic, at.Partition, name)
		}
		configs, err := admin.DescribeTopicConfigs(ctx, at.Topic)
		if err != nil {
			return err
		}
		if len(configs) != 1 || configs[0].Err != nil {
			return fmt.Errorf("the settings of topic %s cannot be read", at.Topic)
		}
		set := map[string]string{}
		for _, c := range configs[0].Configs {
			set[c.Key] = c.MaybeValue()
		}
		least, err := strconv.Atoi(set["min.insync.replicas"])
		switch {
		case err != nil || least < 2 || len(p.Replicas) < least:
			return unsafe("topic %s needs min.insync.replicas above one, and has %q with %d replicas", at.Topic, set["min.insync.replicas"], len(p.Replicas))
		case set["cleanup.policy"] != "delete":
			return unsafe("topic %s is compacted, which drops requests", at.Topic)
		case set["unclean.leader.election.enable"] == "true":
			return unsafe("topic %s can elect a leader that lacks acknowledged requests", at.Topic)
		}
		log.Printf("%s queue: topic %s partition %d, retention.ms %s", name, at.Topic, at.Partition, set["retention.ms"])
	}
	return nil
}

// gate holds back all that touches the brokers until they passed the check.
// Clients get receipts meanwhile, because those need only this gateway's disk.
type gate struct {
	mu    sync.Mutex
	open  bool
	check func(context.Context) error
}

func (g *gate) pass(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.open {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := g.check(ctx)
	g.open = err == nil
	return err
}

// appender puts a queue of this gateway's log on its partition, in order.
type appender struct {
	store    *store
	queue    entry.Queue
	routing  routing
	producer *kgo.Client
	admin    *kadm.Client
	gate     *gate
	// consumer opens a reader of the partition at an offset.
	consumer func(route, int64) (*kgo.Client, error)
}

// newProducer waits for all in-sync replicas. It never gives up on a record
// whose fate is unknown, so within one process each is appended once.
func newProducer(brokers []string) (*kgo.Client, error) {
	return kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.RequiredAcks(kgo.AllISRAcks()), kgo.RecordPartitioner(kgo.ManualPartitioner()), kgo.ProducerLinger(0))
}

func newConsumer(brokers []string) func(route, int64) (*kgo.Client, error) {
	return func(at route, offset int64) (*kgo.Client, error) {
		return kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.ConsumeResetOffset(kgo.NoResetOffset()), kgo.FetchMaxWait(250*time.Millisecond),
			kgo.ConsumePartitions(map[string]map[int32]kgo.Offset{at.Topic: {at.Partition: kgo.NewOffset().At(offset)}}))
	}
}

const (
	markForwarded = "forwarded"
	// markAppending is the last position that may be on the partition without
	// a record of it, and markScan the offset from which to look for it.
	markAppending = "appending"
	markScan      = "scan"
)

func (a *appender) at() route { return a.routing.Queues[queueNames[a.queue]] }

func (a *appender) end(ctx context.Context) (int64, error) {
	at := a.at()
	ends, err := a.admin.ListEndOffsets(ctx, at.Topic)
	if err != nil {
		return 0, err
	}
	o, ok := ends.Lookup(at.Topic, at.Partition)
	if !ok || o.Err != nil {
		return 0, errors.Join(errors.New("the partition's end is unknown"), o.Err)
	}
	return o.Offset, nil
}

func (a *appender) queued(offset int64) entry.Queued {
	at := a.at()
	return entry.Queued{Cluster: a.routing.Cluster, Topic: at.Topic, TopicId: at.TopicID, RoutingVersion: a.routing.Version, Partition: at.Partition, Offset: offset}
}

// step appends what is new, or first finds out what an earlier attempt did.
func (a *appender) step(ctx context.Context) (progress bool, err error) {
	if err := a.gate.pass(ctx); err != nil {
		return false, err
	}
	done, err := a.store.mark(a.queue, markForwarded)
	if err != nil {
		return false, err
	}
	records, err := a.store.records(a.queue, done, 200)
	if err != nil || len(records) == 0 {
		return false, err
	}
	tried, err := a.store.mark(a.queue, markAppending)
	if err != nil {
		return false, err
	}
	if tried > done {
		if err := a.reconcile(ctx, records[:min(uint64(len(records)), tried-done)]); err != nil {
			return false, err
		}
		return true, nil
	}
	end, err := a.end(ctx)
	if err != nil {
		return false, err
	}
	last := records[len(records)-1].Entry.Sequence
	if err := errors.Join(a.store.setMark(a.queue, markScan, uint64(end)), a.store.setMark(a.queue, markAppending, last)); err != nil {
		return false, err
	}
	return true, a.append(ctx, records)
}

func (a *appender) append(ctx context.Context, records []entry.Record) error {
	at := a.at()
	type ack struct {
		i      int
		offset int64
		err    error
	}
	acks := make(chan ack, len(records))
	for i, r := range records {
		a.producer.Produce(context.WithoutCancel(ctx), &kgo.Record{Topic: at.Topic, Partition: at.Partition, Key: r.Entry.Digest, Value: r.Request}, func(k *kgo.Record, err error) {
			acks <- ack{i, k.Offset, err}
		})
	}
	// The broker answers in order. Only an unbroken run from the front can be
	// recorded.
	for range records {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case k := <-acks:
			if k.err != nil {
				return fmt.Errorf("position %d: %w", records[k.i].Entry.Sequence, k.err)
			}
			if err := a.store.setQueued(a.queue, records[k.i].Entry.Sequence, a.queued(k.offset)); err != nil {
				return err
			}
		}
	}
	return nil
}

// reconcile looks for requests on the partition and appends those that are not
// there. A copy that turns up later is harmless, because everything after the
// broker counts a request once.
func (a *appender) reconcile(ctx context.Context, records []entry.Record) error {
	from, err := a.store.mark(a.queue, markScan)
	if err != nil {
		return err
	}
	end, err := a.end(ctx)
	if err != nil {
		return err
	}
	found := map[string]int64{}
	if int64(from) < end {
		reader, err := a.consumer(a.at(), int64(from))
		if err != nil {
			return err
		}
		defer reader.Close()
		for next := int64(from); next < end; {
			got := reader.PollRecords(ctx, 1000)
			if err := got.Err(); err != nil {
				return err
			}
			got.EachRecord(func(k *kgo.Record) {
				if _, ok := found[string(k.Value)]; !ok {
					found[string(k.Value)] = k.Offset
				}
				next = k.Offset + 1
			})
		}
	}
	for i, r := range records {
		offset, ok := found[string(r.Request)]
		if !ok {
			// The rest was not appended either, or not in order.
			return a.append(ctx, records[i:])
		}
		if err := a.store.setQueued(a.queue, r.Entry.Sequence, a.queued(offset)); err != nil {
			return err
		}
	}
	return nil
}

func (a *appender) run(ctx context.Context, poll time.Duration) {
	loop(ctx, queueNames[a.queue]+" queue to the brokers", poll, a.step)
}

// partition orders requests as the brokers did. The position of a request is
// its offset plus one.
type partition struct {
	gate *gate
	at   route
	open func(route, int64) (*kgo.Client, error)

	reader *kgo.Client
	// held has what was read after base, up to cursor.
	base, cursor uint64
	held         []item
}

// keep is how much is held for the next rounds, which start at or a little
// after the same position.
const keep = 5_000

func (p *partition) next(ctx context.Context, after uint64, limit int) ([]item, error) {
	if err := p.gate.pass(ctx); err != nil {
		return nil, err
	}
	if p.reader == nil || after < p.base || after > p.cursor {
		p.close()
		var err error
		if p.reader, err = p.open(p.at, int64(after)); err != nil {
			return nil, err
		}
		p.base, p.cursor, p.held = after, after, nil
	}
	from := p.after(after)
	if missing := limit - (len(p.held) - from); missing > 0 {
		wait, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		got := p.reader.PollRecords(wait, missing)
		var lost error
		got.EachError(func(_ string, _ int32, err error) {
			if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
				lost = errors.Join(lost, err)
			}
		})
		if lost != nil {
			// Never go on behind a hole: what is missing may be in it.
			p.close()
			return nil, fmt.Errorf("offset %d of topic %s: %w", p.cursor, p.at.Topic, lost)
		}
		got.EachRecord(func(k *kgo.Record) {
			p.cursor = uint64(k.Offset) + 1
			p.held = append(p.held, item{p.cursor, k.Value})
		})
		if extra := min(len(p.held)-keep, from); extra > 0 {
			p.base = p.held[extra-1].position
			p.held, from = slices.Clone(p.held[extra:]), from-extra
		}
	}
	return slices.Clone(p.held[from:min(from+limit, len(p.held))]), nil
}

// after returns the index of the first held item behind a position.
func (p *partition) after(position uint64) int {
	i, _ := slices.BinarySearchFunc(p.held, position+1, func(i item, at uint64) int { return cmp.Compare(i.position, at) })
	return i
}

func (p *partition) close() {
	if p.reader != nil {
		p.reader.Close()
		p.reader = nil
	}
}

// loop repeats a step, and waits when there is nothing to do or it failed. A
// failure that lasts is logged now and then.
func loop(ctx context.Context, name string, poll time.Duration, step func(context.Context) (bool, error)) {
	var said time.Time
	for ctx.Err() == nil {
		progress, err := step(ctx)
		if err != nil && ctx.Err() == nil && time.Since(said) > 10*time.Second {
			log.Printf("%s: %v", name, err)
			said = time.Now()
		}
		if progress && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(poll):
		}
	}
}
