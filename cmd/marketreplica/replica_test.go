package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

type subject struct {
	*require.Assertions
	o    options
	stop func()
}

// replicaOn runs a whole replica until the test or stop ends it.
func replicaOn(t *testing.T, dsn string, nodes []string, change func(*options)) *subject {
	o := options{database: dsn, listen: fmt.Sprintf("127.0.0.1:%d", freePort()), market: market{chainID, marketID, topicID}, nodes: nodes, poll: 5 * time.Millisecond, silence: time.Minute}
	if change != nil {
		change(&o)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, o, nil) }()
	s := &subject{Assertions: require.New(t), o: o}
	stopped := false
	s.stop = func() {
		cancel()
		if !stopped {
			stopped = true
			s.NoError(<-done)
		}
	}
	t.Cleanup(s.stop)
	s.Eventually(func() bool {
		select {
		case err := <-done:
			stopped = true
			s.FailNow("the replica ended", "%v", err)
		default:
		}
		res, err := http.Get("http://" + o.listen + "/status")
		if err != nil {
			return false
		}
		res.Body.Close()
		return res.StatusCode == http.StatusOK
	}, 60*time.Second, 10*time.Millisecond)
	return s
}

func (s *subject) get(path string, into any) {
	res, err := http.Get("http://" + s.o.listen + path)
	s.NoError(err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	s.NoError(err)
	s.Equal(http.StatusOK, res.StatusCode, "%s: %s", path, b)
	s.NoError(json.Unmarshal(b, into))
}

func (s *subject) status() (out sources) {
	s.get("/status", &out)
	return out
}

func (s *subject) reach(sequence uint64) {
	s.Eventually(func() bool { return s.status().Committed.Cursor >= sequence }, 90*time.Second, 10*time.Millisecond)
}

func (s *subject) stopped(of func(sources) cursorState, reason string) {
	s.Eventually(func() bool { return strings.Contains(of(s.status()).Stopped, reason) }, 30*time.Second, 10*time.Millisecond, "%+v", s.status())
}

func results(s sources) cursorState  { return s.Committed }
func sequence(s sources) cursorState { return s.Certified }

type bookAnswer struct {
	Sources sources
	Bids    []orderView
	Asks    []orderView
}

type orderAnswer struct {
	Sources   sources
	State     string
	Order     *orderView
	Fills     []fillView
	Sequenced []sequencedView
}

func (s *subject) order(id string) (out orderAnswer) {
	s.get("/order?id="+id, &out)
	return out
}

// agrees compares everything with the venue, at the venue's last position.
func (s *subject) agrees(v *simulatedVenue) {
	s.reach(v.head())
	v.mu.Lock()
	defer v.mu.Unlock()
	db, err := openStore(context.Background(), s.o.database, s.o.market)
	s.NoError(err)
	defer db.db.Close()
	book, err := db.book(context.Background(), db.db)
	s.NoError(err)
	s.Equal(v.book(), book)
	s.Equal(v.fills, s.fills(db))
	var seen bookAnswer
	s.get("/book?depth=500", &seen)
	s.Equal(len(v.open), len(seen.Bids)+len(seen.Asks))
	s.EqualValues(len(v.all), seen.Sources.Committed.Cursor)
	for i := 1; i < len(seen.Bids); i++ {
		a, b := seen.Bids[i-1], seen.Bids[i]
		s.True(a.Price > b.Price || a.Price == b.Price && a.Priority < b.Priority)
	}
}

func (s *subject) fills(db *store) (out []feed.Traded) {
	rows, err := db.db.Query(`SELECT fill_id, price, quantity, buy_order_id, sell_order_id FROM fills ORDER BY sequence`)
	s.NoError(err)
	defer rows.Close()
	for rows.Next() {
		var t feed.Traded
		s.NoError(rows.Scan(&t.FillId, &t.Price, &t.Quantity, &t.BuyOrderId, &t.SellOrderId))
		out = append(out, t)
	}
	s.NoError(rows.Err())
	// The remainders are in the order rows.
	full := map[string]feed.Traded{}
	for _, e := range s.entries(db) {
		if t := e.GetTraded(); t != nil {
			full[t.FillId] = *t
		}
	}
	for i, t := range out {
		f := full[t.FillId]
		out[i].BuyRemaining, out[i].SellRemaining = f.BuyRemaining, f.SellRemaining
	}
	return out
}

func (s *subject) entries(db *store) (out []feed.Event) {
	rows, err := db.db.Query(`SELECT payload FROM entries ORDER BY sequence`)
	s.NoError(err)
	defer rows.Close()
	for rows.Next() {
		var b []byte
		var e feed.Event
		s.NoError(rows.Scan(&b))
		s.NoError(e.Unmarshal(b))
		out = append(out, e)
	}
	return out
}

// traffic makes the venue do something at random. It leaves orders over 105
// alone.
func traffic(v *simulatedVenue, r *rand.Rand, events int) {
	for range events {
		v.mu.Lock()
		open := append([]feed.Order(nil), v.open...)
		v.mu.Unlock()
		var buy, sell *feed.Order
		for i, o := range open {
			if o.Side == feed.Side_SIDE_BUY && (buy == nil || o.Price > buy.Price) {
				buy = &open[i]
			}
			if o.Side == feed.Side_SIDE_SELL && (sell == nil || o.Price < sell.Price) {
				sell = &open[i]
			}
		}
		switch {
		case buy != nil && sell != nil && buy.Price >= sell.Price:
			v.trade(buy.OrderId, sell.OrderId, sell.Price, 1+uint64(r.Int63n(int64(min(buy.Remaining, sell.Remaining)))))
		case len(open) > 5 && r.Intn(4) == 0:
			if o := open[r.Intn(len(open))]; o.Price <= 105 {
				v.cancel(o.OrderId)
			}
		default:
			v.place(feed.Side(1+r.Intn(2)), 95+uint64(r.Intn(11)), 1+uint64(r.Intn(50)))
		}
		if r.Intn(5) == 0 {
			v.block(int64(r.Intn(8)))
		}
		if r.Intn(200) == 0 {
			v.anchor()
		}
	}
}

// MR1: one of two replicas misses a burst and catches up while it goes on.
func TestMR1PeakAndCatchUp(t *testing.T) {
	v := newVenue(t)
	nodeA, nodeB := v.node(t), v.node(t)
	a, b := replicaOn(t, database(t), []string{nodeA.address}, nil), replicaOn(t, database(t), []string{nodeB.address}, func(o *options) { o.silence = 50 * time.Millisecond })
	r := rand.New(rand.NewSource(1))
	traffic(v, r, 100)
	partial := v.place(feed.Side_SIDE_SELL, 200, 10)
	a.agrees(v)
	b.agrees(v)

	nodeB.down.Store(true)
	taker := v.place(feed.Side_SIDE_BUY, 200, 4)
	start := time.Now()
	v.trade(taker, partial, 200, 4)
	v.cancel(partial)
	traffic(v, r, 1500)
	rate := 1503 / time.Since(start).Seconds()
	a.reach(v.head())
	behind := v.head() - b.status().Committed.Cursor
	a.Greater(behind, uint64(1000))
	a.Equal("filled", a.order(taker).State)
	a.Equal("unknown", b.order(taker).State, "the venue has not been heard for too long")

	nodeB.down.Store(false)
	reconnected := time.Now()
	var finished atomic.Bool
	go func() { traffic(v, r, 500); finished.Store(true) }()
	reads, slowest := 0, time.Duration(0)
	b.Eventually(func() bool {
		at := time.Now()
		var seen bookAnswer
		b.get("/book", &seen)
		reads, slowest = reads+1, max(slowest, time.Since(at))
		return finished.Load() && seen.Sources.Committed.Cursor == v.head()
	}, 90*time.Second, 5*time.Millisecond)
	caught := time.Since(reconnected)
	a.agrees(v)
	b.agrees(v)
	o := b.order(partial)
	b.Equal("cancelled", o.State)
	b.EqualValues(6, o.Order.Remaining)
	b.Len(o.Fills, 1)
	t.Logf("%.0f events/s in the burst, %d entries behind, caught up in %s with 500 more, %d book reads, slowest %s", rate, behind, caught.Round(time.Millisecond), reads, slowest.Round(time.Microsecond))
}

// MR2: the process dies right before or right after a commit, and goes on with
// another provider.
func TestMR2CrashAndReplay(t *testing.T) {
	for _, when := range []string{"before:2", "after:2", "before:5", "after:5"} {
		t.Run(when, func(t *testing.T) {
			v := newVenue(t)
			first, second := v.node(t), v.node(t)
			sell := v.place(feed.Side_SIDE_SELL, 100, 10)
			buy := v.place(feed.Side_SIDE_BUY, 100, 10)
			v.trade(buy, sell, 100, 3)
			traffic(v, rand.New(rand.NewSource(2)), 900)
			dsn := database(t)
			cmd := exec.Command(os.Args[0], "-database", dsn, "-chain-id", chainID, "-market", marketID, "-topic", topicID,
				"-nodes", first.address, "-listen", "127.0.0.1:0", "-poll", "5ms")
			cmd.Env = append(os.Environ(), "MARKETREPLICA_TEST_CRASH="+when)
			err := cmd.Run()
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit)
			require.Equal(t, 3, exit.ExitCode())

			s, err := openStore(context.Background(), dsn, market{chainID, marketID, topicID})
			require.NoError(t, err)
			defer s.db.Close()
			cursor, _, err := s.cursor(context.Background(), committed)
			require.NoError(t, err)
			// The hook is set after the first transaction, which makes the
			// tables, and a page has 100 entries.
			want := map[string]uint64{"before:2": 100, "after:2": 200, "before:5": 400, "after:5": 500}[when]
			require.Equal(t, want, cursor)

			r := replicaOn(t, dsn, []string{second.address}, nil)
			traffic(v, rand.New(rand.NewSource(3)), 100)
			r.agrees(v)
			fills := r.order(sell).Fills
			r.Equal("fill-1", fills[len(fills)-1].FillID)
			total := uint64(0)
			for _, f := range v.fills {
				total += f.Quantity
			}
			var volume uint64
			r.NoError(s.db.QueryRow(`SELECT sum(quantity) FROM fills`).Scan(&volume))
			r.Equal(total, volume)
		})
	}
}

// MR3: a cancel that is committed before its placement is certified, and a
// certificate that conflicts.
func TestMR3IndependentEvidence(t *testing.T) {
	v, q := newVenue(t), newSequencer(t)
	r := replicaOn(t, database(t), []string{v.node(t).address}, func(o *options) { o.sequencers, o.committee = []string{q.address}, q.file })
	v.mu.Lock()
	v.publish(feed.Closed{OrderId: "early", Outcome: feed.Outcome_OUTCOME_CANCELLED, Remaining: 5})
	v.mu.Unlock()
	r.reach(1)
	r.Equal("cancelled", r.order("early").State)
	r.Empty(r.order("early").Sequenced)

	q.certify(3, nil, feed.Request{Kind: feed.Request_KIND_PLACE, OrderId: "early"}, feed.Request{Kind: feed.Request_KIND_PLACE, OrderId: "waiting"})
	r.Eventually(func() bool { return r.status().Certified.Cursor == 2 }, 30*time.Second, 5*time.Millisecond)
	early, waiting := r.order("early"), r.order("waiting")
	r.Equal("cancelled", early.State)
	r.EqualValues(1, early.Sequenced[0].Position)
	r.Equal("place", early.Sequenced[0].Kind)
	r.Equal("none", waiting.State, "sequenced, and nothing committed")
	r.EqualValues(2, waiting.Sequenced[0].Position)
	var book bookAnswer
	r.get("/book", &book)
	r.Empty(book.Bids)
	r.Empty(book.Asks)

	q.certify(4, nil, feed.Request{Kind: feed.Request_KIND_CANCEL, OrderId: "waiting"})
	q.certify(4, func(c *feed.Checkpoint) { c.Previous = make([]byte, 32) }, feed.Request{Kind: feed.Request_KIND_PLACE, OrderId: "fork"})
	r.stopped(sequence, "does not extend")
	r.EqualValues(3, r.status().Certified.Cursor, "the good batch before it counts")
	r.Empty(r.order("fork").Sequenced)
	id := v.place(feed.Side_SIDE_BUY, 100, 1)
	r.reach(2)
	r.Equal("open", r.order(id).State)
	r.Empty(r.status().Committed.Stopped)
}

func TestCertificates(t *testing.T) {
	for name, c := range map[string]struct {
		votes  int
		change func(*feed.Checkpoint)
	}{
		"quorum":   {2, nil},
		"root":     {4, func(c *feed.Checkpoint) { c.Root = make([]byte, 32) }},
		"position": {4, func(c *feed.Checkpoint) { c.First, c.Last = 2, 2 }},
		"count":    {4, func(c *feed.Checkpoint) { c.Last = 9 }},
		"market":   {4, func(c *feed.Checkpoint) { c.Market = "other" }},
		"chain":    {4, func(c *feed.Checkpoint) { c.ChainId = "other" }},
		"epoch":    {4, func(c *feed.Checkpoint) { c.Epoch = 2 }},
		"batch":    {4, func(c *feed.Checkpoint) { c.Batch = 2 }},
	} {
		q := newSequencer(t)
		q.certify(c.votes, c.change, feed.Request{Kind: feed.Request_KIND_PLACE, OrderId: "a"})
		var committee feed.Committee
		b, err := os.ReadFile(q.file)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(b, &committee))
		_, _, err = committee.Verify(chainID, marketID, feed.Position{}, q.batches[0])
		require.Error(t, err, name)
		if name == "quorum" {
			// One member that signs twice is one vote.
			twice := q.batches[0]
			twice.Signatures = append(twice.Signatures, twice.Signatures[0], twice.Signatures[0])
			_, _, err = committee.Verify(chainID, marketID, feed.Position{}, twice)
			require.Error(t, err)
		}
	}
}

type candleAnswer struct{ Candles []candle }

// MR4: the entries after the cursor are gone. The book comes back from a
// snapshot, and the history from an archive.
func TestMR4RetentionGap(t *testing.T) {
	v := newVenue(t)
	n := v.node(t)
	a := replicaOn(t, database(t), []string{n.address}, nil)
	dsn := database(t)
	b := replicaOn(t, dsn, []string{n.address}, nil)
	r := rand.New(rand.NewSource(4))
	traffic(v, r, 200)
	survivor := v.place(feed.Side_SIDE_SELL, 300, 9)
	lost := v.place(feed.Side_SIDE_SELL, 301, 9)
	b.agrees(v)
	b.stop()
	saved := v.head()

	traffic(v, r, 400)
	taker := v.place(feed.Side_SIDE_BUY, 300, 2)
	v.trade(taker, survivor, 300, 2)
	v.cancel(lost)
	v.anchor()
	anchored := v.head()
	traffic(v, r, 20)
	a.agrees(v)
	v.mu.Lock()
	topic, err := v.query.Topic(v.ctx, &topics.QueryTopicRequest{Id: topicID})
	v.NoError(err)
	topic.Topic.RetainEntries = 60
	_, err = v.msg.UpdateTopic(v.ctx, &topics.MsgUpdateTopic{Owner: operator.String(), Topic: topic.Topic})
	v.NoError(err)
	v.mu.Unlock()
	for range 100 {
		v.block(1)
	}

	b = replicaOn(t, dsn, []string{n.address}, nil)
	b.stopped(results, "archive.example")
	b.Equal(saved, b.status().Committed.Cursor)
	b.Equal("unknown", b.order(taker).State)
	b.stop()

	// Any replica can serve the snapshot. The chain says whether it is right.
	forged := feed.Snapshot{Book: feed.Book{ChainId: chainID, Market: marketID}, Topic: topicID, Sequence: anchored}
	raw, err := forged.Marshal()
	b.NoError(err)
	file := t.TempDir() + "/snapshot"
	b.NoError(os.WriteFile(file, raw, 0o600))
	o := b.o
	o.snapshot = file
	b.ErrorContains(run(context.Background(), o, nil), "not the book that the venue committed to")

	fromA := func(o *options) { o.snapshot = "http://" + a.o.listen + "/snapshot" }
	b = replicaOn(t, dsn, []string{n.address}, fromA)
	b.reach(v.head())
	status := b.status()
	b.Len(status.Gaps, 1)
	b.Equal(saved+1, status.Gaps[0].First)
	b.Equal(anchored-1, status.Gaps[0].Last)
	b.Equal("unknown", b.order(lost).State)
	b.Equal("unknown", b.order(taker).State)
	b.EqualValues(7, b.order(survivor).Order.Remaining)
	path := fmt.Sprintf("/candles?seconds=20&from=%d&until=%d", startTime, startTime+6000)
	var before, after, reference candleAnswer
	b.get(path, &before)
	a.get(path, &reference)
	complete := func(c candleAnswer) (n int) {
		for _, x := range c.Candles {
			if x.Complete {
				n++
			}
		}
		return n
	}
	b.Less(complete(before), complete(reference))
	b.NotEqual(reference, before)
	b.stop()

	archive := v.node(t)
	archive.archive = true
	b = replicaOn(t, dsn, []string{n.address}, func(o *options) { fromA(o); o.archive = archive.address })
	b.Eventually(func() bool { return len(b.status().Gaps) == 0 }, 60*time.Second, 10*time.Millisecond)
	b.Equal("cancelled", b.order(lost).State)
	b.Equal("filled", b.order(taker).State)
	b.agrees(v)
	b.get(path, &after)
	b.Equal(reference, after)
	// The candles are the venue's fills.
	volume, want := 0, uint64(0)
	for _, c := range after.Candles {
		var n int
		fmt.Sscan(c.Volume, &n)
		volume += n
	}
	for i, f := range v.fills {
		if v.times[i] < startTime+6000 {
			want += f.Quantity
		}
	}
	b.EqualValues(want, volume)
}

// A subscription stops at the last good position and says why.
func TestBadEntriesStopTheSubscription(t *testing.T) {
	for name, c := range map[string]struct {
		do     func(*simulatedVenue)
		reason string
	}{
		"schema": {func(v *simulatedVenue) { v.commit("other/1", []byte("x")) }, "unknown schema"},
		"market": {func(v *simulatedVenue) {
			b, _ := (&feed.Event{ChainId: chainID, Market: "other"}).Marshal()
			v.commit(feed.EventSchema, b)
		}, "of market"},
		"change": {func(v *simulatedVenue) {
			b, _ := (&feed.Event{ChainId: chainID, Market: marketID}).Marshal()
			v.commit(feed.EventSchema, b)
		}, "unknown change"},
		"overfill": {func(v *simulatedVenue) {
			v.publish(feed.Traded{FillId: "x", BuyOrderId: "order-1", SellOrderId: "order-2", Price: 100, Quantity: 11})
		}, "remainder"},
		"reopened": {func(v *simulatedVenue) {
			v.publish(feed.Closed{OrderId: "z", Outcome: feed.Outcome_OUTCOME_CANCELLED})
			v.publish(feed.Placed{OrderId: "z", Side: 1, Price: 1, Quantity: 1})
		}, "again"},
		"anchor": {func(v *simulatedVenue) { v.publish(feed.Anchor{Digest: make([]byte, 32)}) }, "another book"},
	} {
		t.Run(name, func(t *testing.T) {
			v := newVenue(t)
			v.place(feed.Side_SIDE_BUY, 100, 10)
			v.place(feed.Side_SIDE_SELL, 100, 10)
			v.mu.Lock()
			good := v.events
			c.do(v)
			if name == "reopened" {
				good++
			}
			v.mu.Unlock()
			r := replicaOn(t, database(t), []string{v.node(t).address}, nil)
			r.stopped(results, c.reason)
			r.Equal(good, r.status().Committed.Cursor)
		})
	}
}

// A provider with another history is found out when the replica connects.
func TestConflictingProvider(t *testing.T) {
	v := newVenue(t)
	v.place(feed.Side_SIDE_BUY, 100, 10)
	honest, liar := v.node(t), v.node(t)
	liar.alter = func(e *topics.Entry) { e.Height++ }
	r := replicaOn(t, database(t), []string{honest.address, liar.address}, nil)
	r.reach(1)
	honest.down.Store(true)
	v.place(feed.Side_SIDE_BUY, 100, 10)
	r.stopped(results, "another content")
	r.EqualValues(1, r.status().Committed.Cursor)
}

func TestUpdatesAndLimits(t *testing.T) {
	v := newVenue(t)
	r := replicaOn(t, database(t), []string{v.node(t).address}, nil)
	traffic(v, rand.New(rand.NewSource(6)), 250)
	r.reach(250)
	type answer struct {
		Updates []updateView
		Cursor  uint64 `json:",string"`
		Gap     bool
	}
	cursor, n := uint64(0), 0
	for {
		var u answer
		r.get(fmt.Sprintf("/updates?after=%d&limit=70", cursor), &u)
		r.False(u.Gap)
		if len(u.Updates) == 0 {
			break
		}
		cursor, n = u.Cursor, n+len(u.Updates)
	}
	r.EqualValues(v.head(), n)
	for _, path := range []string{"/updates?limit=501", "/updates?after=-1", "/book?depth=0", "/order", "/candles?seconds=1&from=0&until=5000"} {
		res, err := http.Get("http://" + r.o.listen + path)
		r.NoError(err)
		res.Body.Close()
		r.Equal(http.StatusBadRequest, res.StatusCode, path)
	}
	_, err := openStore(context.Background(), r.o.database, market{chainID, "other", topicID})
	r.ErrorContains(err, "the database is")
	r.False(errors.Is(err, context.Canceled))
}
