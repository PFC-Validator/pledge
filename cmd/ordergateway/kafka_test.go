package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	"github.com/terra-money/core/v2/cmd/ordersequencer/replicatest"
	intents "github.com/terra-money/core/v2/x/intents/types"
)

// brokers is a cluster whose acknowledgements a test can hold back.
type brokers struct {
	testing.TB
	seeds         []string
	admin         *kadm.Client
	pause, resume func()
}

func newBrokers(t testing.TB, seeds []string, pause, resume func()) *brokers {
	c, err := kgo.NewClient(kgo.SeedBrokers(seeds...))
	require.NoError(t, err)
	t.Cleanup(c.Close)
	return &brokers{TB: t, seeds: seeds, admin: kadm.NewClient(c), pause: pause, resume: resume}
}

// simulatedKafka is a fake cluster inside the test. Its acknowledgements stop
// because it answers no append.
func simulatedKafka(t testing.TB) *brokers {
	c, err := kfake.NewCluster(kfake.NumBrokers(3), kfake.ClusterID("simulated-cluster"))
	require.NoError(t, err)
	t.Cleanup(c.Close)
	var paused atomic.Bool
	c.ControlKey(int16(kmsg.Produce), func(kmsg.Request) (kmsg.Response, error, bool) {
		c.KeepControl()
		if paused.Load() {
			return nil, fmt.Errorf("simulated: no answer"), true
		}
		return nil, nil, false
	})
	return newBrokers(t, c.ListenAddrs(), func() { paused.Store(true) }, func() { paused.Store(false) })
}

// realKafka runs three brokers of the Kafka release in KAFKA_HOME.
func realKafka(t testing.TB) *brokers {
	home := os.Getenv("KAFKA_HOME")
	if home == "" {
		t.Skip("KAFKA_HOME does not name a Kafka release")
	}
	var ports [6]string
	for i := range ports {
		_, port, err := net.SplitHostPort(replicatest.Address(t))
		require.NoError(t, err)
		ports[i] = port
	}
	var voters, seeds []string
	for i := range 3 {
		voters = append(voters, fmt.Sprintf("%d@127.0.0.1:%s", i+1, ports[3+i]))
		seeds = append(seeds, "127.0.0.1:"+ports[i])
	}
	env := append(os.Environ(), "KAFKA_HEAP_OPTS=-Xms128m -Xmx256m")
	var commands []*exec.Cmd
	for i := range 3 {
		dir := t.TempDir()
		config := filepath.Join(dir, "server.properties")
		require.NoError(t, os.WriteFile(config, []byte(strings.Join([]string{
			"process.roles=broker,controller", fmt.Sprintf("node.id=%d", i+1), "controller.quorum.voters=" + strings.Join(voters, ","),
			fmt.Sprintf("listeners=PLAINTEXT://127.0.0.1:%s,CONTROLLER://127.0.0.1:%s", ports[i], ports[3+i]), "advertised.listeners=PLAINTEXT://127.0.0.1:" + ports[i],
			"controller.listener.names=CONTROLLER", "listener.security.protocol.map=PLAINTEXT:PLAINTEXT,CONTROLLER:PLAINTEXT", "log.dirs=" + filepath.Join(dir, "log"),
			// A stopped follower has to stay in the ISR for a while, so that
			// the leader waits for it.
			"replica.lag.time.max.ms=60000", "broker.session.timeout.ms=60000", "controller.quorum.fetch.timeout.ms=60000", "controller.quorum.election.timeout.ms=5000",
			"auto.create.topics.enable=false",
		}, "\n")), 0o600))
		format := exec.Command(filepath.Join(home, "bin", "kafka-storage.sh"), "format", "-t", "MkU3OEVBNTcwNTJENDM2Qk", "-c", config)
		format.Env = env
		out, err := format.CombinedOutput()
		require.NoError(t, err, string(out))
		run := exec.Command(filepath.Join(home, "bin", "kafka-server-start.sh"), config)
		run.Env = append(env, "LOG_DIR="+dir)
		require.NoError(t, run.Start())
		t.Cleanup(func() {
			_ = run.Process.Signal(syscall.SIGCONT)
			_ = run.Process.Kill()
			_ = run.Wait()
		})
		commands = append(commands, run)
	}
	var leader func() int32
	var stopped []*exec.Cmd
	b := newBrokers(t, seeds, func() {
		// The leader appends and cannot acknowledge without the others.
		for i, c := range commands {
			if int32(i+1) != leader() {
				stopped = append(stopped, c)
			}
		}
		for _, c := range stopped {
			require.NoError(t, c.Process.Signal(syscall.SIGSTOP))
		}
	}, func() {
		for _, c := range stopped {
			require.NoError(t, c.Process.Signal(syscall.SIGCONT))
		}
		stopped = nil
	})
	leader = func() int32 {
		m, err := b.admin.Metadata(context.Background(), "regular")
		require.NoError(t, err)
		return m.Topics["regular"].Partitions[0].Leader
	}
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		m, err := b.admin.BrokerMetadata(ctx)
		return err == nil && len(m.Brokers) == 3
	}, 4*time.Minute, time.Second)
	return b
}

func text(s string) *string { return &s }

// topics makes the partitions of a market and returns their assignment.
func (b *brokers) topics() routing {
	ctx := context.Background()
	for _, name := range []string{"regular", "cancel", "trade"} {
		_, err := b.admin.CreateTopic(ctx, 1, 3, map[string]*string{"min.insync.replicas": text("2"), "retention.ms": text("604800000")}, name)
		require.NoError(b, err)
	}
	r := routing{Version: 1, Queues: map[string]route{}}
	require.Eventually(b, func() bool {
		m, err := b.admin.Metadata(ctx, "regular", "cancel", "trade")
		if err != nil {
			return false
		}
		r.Cluster = m.Cluster
		for name, t := range m.Topics {
			p := t.Partitions[0]
			if t.Err != nil || p.Err != nil || len(p.ISR) != 3 {
				return false
			}
			r.Queues[name] = route{Topic: name, TopicID: t.ID.String()}
		}
		return len(r.Queues) == 3
	}, time.Minute, 100*time.Millisecond)
	return r
}

func onBrokers(t *testing.T, test func(*testing.T, *brokers)) {
	t.Run("simulated", func(t *testing.T) { test(t, simulatedKafka(t)) })
	t.Run("real", func(t *testing.T) { test(t, realKafka(t)) })
}

func queuedOf(t testing.TB, a answer) *entry.Queued {
	require.GreaterOrEqual(t, len(a.Receipts), 2)
	return decodeReceipt(t, a.Receipts[1].Bytes).Receipt.Queued
}

// TestTwoGatewaysOverKafka is TP5.
func TestTwoGatewaysOverKafka(t *testing.T) {
	onBrokers(t, func(t *testing.T, b *brokers) {
		c := newChain(t)
		assigned := b.topics()
		file := writeJSON(t, filepath.Join(t.TempDir(), "routing.json"), assigned)
		transportArgs := []string{"-brokers", strings.Join(b.seeds, ","), "-routing", file, "-promise-blocks", unhurried}
		one, two := newOperated(c, "gateway-a", relays[:2], transportArgs...), newOperated(c, "gateway-b", relays[2:], transportArgs...)
		orders := c.orders(buys(14, func(i int) uint64 { return uint64(10 + i%3) })...)
		one.startProcess()
		two.start()
		defer c.run(60 * time.Millisecond)()

		// Some orders go through both, some through one.
		for i, raw := range orders[:10] {
			if i%3 != 1 {
				one.accept(raw)
			}
			if i%3 != 0 {
				two.accept(raw)
			}
		}
		for i, raw := range orders[:10] {
			if i%3 != 1 {
				one.until("accepted", raw)
			}
			if i%3 != 0 {
				two.until("accepted", raw)
			}
		}
		// The receipt names the very offset at which the order is.
		q := queuedOf(t, one.status(orders[2]))
		require.Equal(t, entry.Queued{Cluster: assigned.Cluster, Topic: "regular", TopicId: assigned.Queues["regular"].TopicID, RoutingVersion: 1, Offset: q.Offset, Promise: q.Promise}, *q)
		// Only the position in the shared queue says how long it can take.
		require.Greater(t, q.Promise.ByHeight, q.Promise.Height)
		require.Nil(t, decodeReceipt(t, one.status(orders[2]).Receipts[0].Bytes).Receipt.Received.Promise)
		require.Equal(t, orders[2], b.at("regular", q.Offset))
		require.NotEqual(t, q.Offset, queuedOf(t, two.status(orders[2])).Offset, "each gateway has an append of its own")

		// A request that the queue brought here already takes no room.
		require.Equal(t, "accepted", two.accept(orders[0]).Status)
		require.Zero(t, two.load().Queues[0].Depth)

		// Without acknowledgements there is a local receipt and no more. The
		// gateway is killed while the append is uncertain.
		b.pause()
		for _, raw := range orders[10:13] {
			require.Equal(t, "received", one.accept(raw).Status)
		}
		time.Sleep(500 * time.Millisecond)
		require.Equal(t, "received", one.status(orders[10]).Status)
		one.stop()
		b.resume()
		one.startProcess()
		one.until("accepted", orders[10:13]...)
		for _, raw := range orders[10:13] {
			require.Equal(t, raw, b.at("regular", queuedOf(t, one.status(raw)).Offset))
		}

		// Two bodies under one ID, each through another gateway.
		var twin entry.Request
		require.NoError(t, twin.Unmarshal(orders[13]))
		twin.Place.Doc.Deadline.Height++
		other := signOrder(t, bob, twin.Place.Doc)
		one.accept(orders[13])
		two.accept(other)
		require.Eventually(t, func() bool {
			states := map[string]bool{one.status(orders[13]).Status: true, two.status(other).Status: true}
			return states["accepted"] && states["refused"]
		}, time.Minute, 50*time.Millisecond)

		// The chain has every order once, in the partition's order.
		seen := map[string]bool{}
		var got []string
		messages, _ := sent[*intents.MsgSubmitIntent](c)
		for _, m := range messages {
			if id := intentID(t, m.Doc); !seen[id] {
				seen[id] = true
				got = append(got, id)
			}
		}
		var want []string
		listed := map[string]bool{}
		for _, raw := range b.all("regular") {
			s, err := one.rules().Check(raw)
			require.NoError(t, err)
			if !listed[s.Key()] {
				listed[s.Key()] = true
				want = append(want, s.DigestHex())
			}
		}
		require.Len(t, got, 14)
		require.Equal(t, want, got)
		require.Empty(t, one.audit(orders[10:13]...))
		require.Zero(t, one.load().Queues[0].Depth)
		require.Zero(t, two.load().Queues[0].Depth)
	})
}

func (b *brokers) all(topic string) (out [][]byte) {
	end, err := b.admin.ListEndOffsets(context.Background(), topic)
	require.NoError(b, err)
	o, _ := end.Lookup(topic, 0)
	reader, err := newConsumer(b.seeds)(route{Topic: topic}, 0)
	require.NoError(b, err)
	defer reader.Close()
	for int64(len(out)) < o.Offset {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		got := reader.PollFetches(ctx)
		cancel()
		require.NoError(b, got.Err())
		got.EachRecord(func(r *kgo.Record) { out = append(out, r.Value) })
	}
	return out
}

func (b *brokers) at(topic string, offset int64) []byte { return b.all(topic)[offset] }

// TestUncertainAppendIsNotRepeated has an append that arrived without an
// answer, and one that did not arrive.
func TestUncertainAppendIsNotRepeated(t *testing.T) {
	b := simulatedKafka(t)
	assigned := b.topics()
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays)
	orders := c.orders(buys(3, func(int) uint64 { return 10 })...)
	s, err := openStore(filepath.Join(t.TempDir(), "x.db"), entry.Signer{Private: receiptKey("gateway-a"), Gateway: "gateway-a"}, chainID, venue, assigned.name())
	require.NoError(t, err)
	defer s.close()
	const queue = entry.Queue_QUEUE_REGULAR
	for _, raw := range orders {
		q, err := g.rules().Check(raw)
		require.NoError(t, err)
		_, _, err = s.admit(raw, q, limits{backlog: map[entry.Queue]int{queue: 10}, signer: 10})
		require.NoError(t, err)
	}
	producer, err := newProducer(b.seeds)
	require.NoError(t, err)
	defer producer.Close()
	require.NoError(t, producer.ProduceSync(t.Context(), &kgo.Record{Topic: "regular", Value: []byte("older")}, &kgo.Record{Topic: "regular", Value: orders[0]}).FirstErr())
	require.NoError(t, s.setMark(queue, markScan, 1))
	require.NoError(t, s.setMark(queue, markAppending, 2))
	a := &appender{store: s, queue: queue, routing: assigned, producer: producer, admin: b.admin, gate: &gate{open: true}, consumer: newConsumer(b.seeds)}
	for {
		progress, err := a.step(t.Context())
		require.NoError(t, err)
		if !progress {
			break
		}
	}
	require.Equal(t, append([][]byte{[]byte("older")}, orders...), b.all("regular"))
	records, err := s.records(queue, 0, 10)
	require.NoError(t, err)
	for i, r := range records {
		require.EqualValues(t, i+1, r.Queued.Receipt.Queued.Offset)
	}
}

func TestUnsafeBrokersAreRefused(t *testing.T) {
	b := simulatedKafka(t)
	good := b.topics()
	ctx := context.Background()
	require.NoError(t, checkCluster(ctx, b.admin, good))
	for name, set := range map[string]map[string]*string{
		"one-copy": {"min.insync.replicas": text("1")}, "compacted": {"min.insync.replicas": text("2"), "cleanup.policy": text("compact")},
	} {
		_, err := b.admin.CreateTopic(ctx, 1, 3, set, name)
		require.NoError(t, err)
		m, err := b.admin.Metadata(ctx, name)
		require.NoError(t, err)
		require.ErrorAs(t, checkCluster(ctx, b.admin, routing{Version: 1, Cluster: good.Cluster, Queues: map[string]route{"regular": {Topic: name, TopicID: m.Topics[name].ID.String()}}}), new(errUnsafe), name)
	}
	other := good
	other.Cluster = "other"
	require.ErrorContains(t, checkCluster(ctx, b.admin, other), "cluster")
	other = routing{Version: 1, Cluster: good.Cluster, Queues: map[string]route{"regular": {Topic: "regular", TopicID: good.Queues["cancel"].TopicID}}}
	require.ErrorContains(t, checkCluster(ctx, b.admin, other), "ID")
	// Another assignment would give the stored positions another meaning.
	dir := t.TempDir()
	signer := entry.Signer{Private: receiptKey("g"), Gateway: "g"}
	s, err := openStore(filepath.Join(dir, "x.db"), signer, chainID, venue, good.name())
	require.NoError(t, err)
	require.NoError(t, s.close())
	good.Version = 2
	_, err = openStore(filepath.Join(dir, "x.db"), signer, chainID, venue, good.name())
	require.ErrorContains(t, err, "ordering")
}

// TestReceiptsWithoutBrokers starts while no broker answers.
func TestReceiptsWithoutBrokers(t *testing.T) {
	c := newChain(t)
	b := simulatedKafka(t)
	assigned := b.topics()
	proxy := replicatest.Address(t)
	g := newOperated(c, "gateway-a", relays, "-brokers", proxy, "-routing", writeJSON(t, filepath.Join(t.TempDir(), "routing.json"), assigned))
	orders := c.orders(buys(2, func(int) uint64 { return 10 })...)
	g.start()
	defer c.run(40 * time.Millisecond)()
	require.Equal(t, "received", g.accept(orders[0]).Status)
	require.Equal(t, "received", g.accept(orders[1]).Status)
	forward(t, proxy, b.seeds[0])
	g.until("accepted", orders...)
}

// forward opens an address that leads to a broker.
func forward(t testing.TB, from, to string) {
	l, err := net.Listen("tcp", from)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", to)
			if err != nil {
				_ = in.Close()
				continue
			}
			go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
			go func() { _, _ = io.Copy(in, out); _ = in.Close() }()
		}
	}()
}

// TestDeletedRequestsAreNotSkipped reads from an offset that the brokers no
// longer have.
func TestDeletedRequestsAreNotSkipped(t *testing.T) {
	b := simulatedKafka(t)
	b.topics()
	producer, err := newProducer(b.seeds)
	require.NoError(t, err)
	defer producer.Close()
	for i := range 5 {
		require.NoError(t, producer.ProduceSync(t.Context(), &kgo.Record{Topic: "regular", Value: []byte{byte(i)}}).FirstErr())
	}
	p := &partition{gate: &gate{open: true}, at: route{Topic: "regular"}, open: newConsumer(b.seeds)}
	defer p.close()
	read := func(after uint64) (items []item, err error) {
		for range 20 {
			if items, err = p.next(t.Context(), after, 10); err != nil || len(items) > 0 {
				break
			}
		}
		return items, err
	}
	items, err := read(1)
	require.NoError(t, err)
	require.Len(t, items, 4)
	require.EqualValues(t, 2, items[0].position)
	// Going back is possible as long as the brokers have it.
	items, err = read(0)
	require.NoError(t, err)
	require.EqualValues(t, 1, items[0].position)
	deleted, err := b.admin.DeleteRecords(t.Context(), kadm.Offsets{"regular": {0: {Topic: "regular", At: 3}}})
	require.NoError(t, err)
	require.NoError(t, deleted.Error())
	p.close()
	_, err = read(1)
	require.Error(t, err)
	items, err = read(3)
	require.NoError(t, err)
	require.EqualValues(t, 4, items[0].position)
}
