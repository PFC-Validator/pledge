package observe

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"cosmossdk.io/log/v2"
	"github.com/prometheus/client_golang/prometheus"
)

// Source is what the vote extension slots read. It returns at once, and the
// result must not be changed.
type Source interface {
	Latest() *Observations
}

// Collector runs each reader in its own background loop, so that one that
// hangs or fails holds up no other, and keeps each one's last good result.
// Nothing expires here. What is used carries its own time, and the block time
// decides whether it is too old.
type Collector struct {
	logger   log.Logger
	interval time.Duration
	timeout  time.Duration
	readers  []Reader

	latest atomic.Pointer[Observations]
	mu     sync.Mutex
	state  []readerState

	stop context.CancelFunc
	done sync.WaitGroup
}

type readerState struct {
	result      Observations
	reads       uint64
	failures    uint64
	lastSuccess int64
}

// NewCollector reads every interval and gives up on a read after timeout.
func NewCollector(logger log.Logger, interval, timeout time.Duration, readers ...Reader) (*Collector, error) {
	if interval <= 0 || timeout <= 0 {
		return nil, fmt.Errorf("the interval and timeout must be positive")
	}
	for i, r := range readers {
		if slices.ContainsFunc(readers[:i], func(other Reader) bool { return other.Name() == r.Name() }) {
			return nil, fmt.Errorf("reader %s is repeated", r.Name())
		}
	}
	c := &Collector{logger: logger, interval: interval, timeout: timeout, readers: readers, state: make([]readerState, len(readers))}
	c.latest.Store(&Observations{})
	return c, nil
}

// Latest returns the last good results.
func (c *Collector) Latest() *Observations { return c.latest.Load() }

// Start begins reading. Close ends it.
func (c *Collector) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	c.stop = cancel
	for i := range c.readers {
		c.done.Add(1)
		go func() {
			defer c.done.Done()
			ticker := time.NewTicker(c.interval)
			defer ticker.Stop()
			for {
				c.read(ctx, i)
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
}

// Close stops the readers and waits for them.
func (c *Collector) Close() {
	if c.stop != nil {
		c.stop()
		c.done.Wait()
	}
}

// ReadOnce runs every reader once, in turn.
func (c *Collector) ReadOnce(ctx context.Context) {
	for i := range c.readers {
		c.read(ctx, i)
	}
}

func (c *Collector) read(ctx context.Context, i int) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	now := time.Now().Unix()
	result, err := readRecovered(ctx, c.readers[i])
	for j := range result.Lists {
		if result.Lists[j].ReadAt == 0 {
			result.Lists[j].ReadAt = now
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	s := &c.state[i]
	s.reads++
	var merged Observations
	if err == nil {
		for j, other := range c.state {
			if j == i {
				other.result = result
			}
			merged.Quotes = append(merged.Quotes, other.result.Quotes...)
			merged.Lists = append(merged.Lists, other.result.Lists...)
		}
		// Two readers may contradict each other. The earlier result stays.
		err = merged.Validate()
	}
	if err != nil {
		s.failures++
		c.logger.Warn("an observation reader failed", "reader", c.readers[i].Name(), "err", err)
		return
	}
	s.result, s.lastSuccess = result, now
	c.latest.Store(&merged)
}

func readRecovered(ctx context.Context, r Reader) (o Observations, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return r.Read(ctx)
}

var (
	readsMetric    = prometheus.NewDesc("observation_reads_total", "Reads by result.", []string{"reader", "result"}, nil)
	successMetric  = prometheus.NewDesc("observation_last_success_seconds", "Unix time of the last good read.", []string{"reader"}, nil)
	quoteMetric    = prometheus.NewDesc("observation_quote_seconds", "Unix time of the provider's quote.", []string{"source", "base", "quote"}, nil)
	listReadMetric = prometheus.NewDesc("observation_list_read_seconds", "Unix time at which the list was last read completely.", []string{"source"}, nil)
	recordsMetric  = prometheus.NewDesc("observation_list_records", "Wallets in the list.", []string{"source"}, nil)
	skippedMetric  = prometheus.NewDesc("observation_list_skipped", "Wallets of a type without a network mapping.", []string{"source", "type"}, nil)
)

// Describe implements prometheus.Collector.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{readsMetric, successMetric, quoteMetric, listReadMetric, recordsMetric, skippedMetric} {
		ch <- d
	}
}

// Collect implements prometheus.Collector.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	for i, s := range c.state {
		name := c.readers[i].Name()
		ch <- prometheus.MustNewConstMetric(readsMetric, prometheus.CounterValue, float64(s.reads-s.failures), name, "ok")
		ch <- prometheus.MustNewConstMetric(readsMetric, prometheus.CounterValue, float64(s.failures), name, "failed")
		ch <- prometheus.MustNewConstMetric(successMetric, prometheus.GaugeValue, float64(s.lastSuccess), name)
	}
	c.mu.Unlock()
	latest := c.Latest()
	for _, q := range latest.Quotes {
		ch <- prometheus.MustNewConstMetric(quoteMetric, prometheus.GaugeValue, float64(q.ObservedAt), q.Source, q.Base, q.Quote)
	}
	for _, l := range latest.Lists {
		ch <- prometheus.MustNewConstMetric(listReadMetric, prometheus.GaugeValue, float64(l.ReadAt), l.Source)
		ch <- prometheus.MustNewConstMetric(recordsMetric, prometheus.GaugeValue, float64(len(l.Records)), l.Source)
		for kind, n := range l.Skipped {
			ch <- prometheus.MustNewConstMetric(skippedMetric, prometheus.GaugeValue, float64(n), l.Source, kind)
		}
	}
}
