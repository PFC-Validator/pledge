// Command ordergateway takes signed orders, cancels and settlements for one
// market, stores them, answers with a signed receipt, and brings them to the
// chain in order. It can delay a request. It cannot change one or make one
// up, because the chain checks the client's own signature, and it cannot drop
// one unnoticed, because the client has the receipt.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/twmb/franz-go/pkg/kadm"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/terra-money/core/v2/app/config"
	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	"github.com/terra-money/core/v2/cmd/ordergateway/admission"
	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
)

func main() {
	sdk.GetConfig().SetBech32PrefixForAccount(config.AccountAddressPrefix, config.AccountAddressPrefix+"pub")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	run := serve
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "audit" {
		run, args = func(ctx context.Context, args []string) error { return audit(ctx, args, os.Stdout) }, args[1:]
	}
	if err := run(ctx, args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// options are the command line.
type options struct {
	listen, admin, node, dir, receiptKey, relayKeys, keys string
	nodeTLS, committeeTLS                                 bool
	topic, gasPrice, brokers, routing, committee, peers   string
	rules                                                 entry.Rules
	limits                                                limits
	pace                                                  pace
	budget                                                budget
	// blocks and ahead are how far away a deadline can be.
	blocks int64
	ahead  time.Duration
	poll   time.Duration
	// far is the most blocks ahead that a receipt promises.
	far int64
}

type list struct{ to *[]string }

func (l list) String() string { return "" }
func (l list) Set(v string) error {
	*l.to = strings.Split(v, ",")
	return nil
}

func parse(args []string) (*options, error) {
	o := &options{limits: limits{backlog: map[entry.Queue]int{}}}
	f := flag.NewFlagSet("ordergateway", flag.ContinueOnError)
	f.StringVar(&o.listen, "listen", "127.0.0.1:8095", "address for clients")
	f.StringVar(&o.admin, "admin", "127.0.0.1:8096", "address for the operator, who can pause a queue there")
	f.StringVar(&o.node, "node", "127.0.0.1:9090", "gRPC address of a node you trust, which indexes transactions")
	f.BoolVar(&o.nodeTLS, "node-tls", false, "use TLS to the node")
	f.StringVar(&o.dir, "dir", "", "directory of the durable queue")
	f.StringVar(&o.receiptKey, "receipt-key", "", "file with the 32-byte ed25519 seed, in hex, that signs receipts")
	f.StringVar(&o.keys, "keys", "", "JSON file with the gateway's name and its past, present and next receipt keys, which it publishes")
	f.StringVar(&o.relayKeys, "relay-keys", "", "file with two secp256k1 keys in hex, one a line, that pay for the regular and the trade queue. They need no rights over client funds")
	f.StringVar(&o.rules.ChainID, "chain-id", "", "chain that requests are signed for")
	f.StringVar(&o.rules.Market, "market", "", "market that requests are signed for")
	f.Var(list{&o.rules.Orders}, "orders", "intent types of the market's orders, separated by commas")
	f.Var(list{&o.rules.Quotes}, "quotes", "intent types of quotes")
	f.Var(list{&o.rules.Accepts}, "accepts", "intent types of acceptances")
	f.Var(list{&o.rules.Matchers}, "matchers", "addresses that may ask for settlements. When empty everyone may, and no settlement keeps the queue waiting, so later orders can spoil it")
	f.IntVar(&o.rules.MaxBytes, "max-bytes", 32<<10, "largest request")
	f.StringVar(&o.topic, "topic", "", "topic that takes settlement commands, and that /v1/stream follows")
	regular := f.Int("max-regular", 10_000, "most unresolved requests of the regular queue")
	cancels := f.Int("max-cancels", 10_000, "most unresolved cancels")
	trades := f.Int("max-trades", 10_000, "most unresolved requests of the trade queue")
	f.IntVar(&o.limits.signer, "max-signer", 1_000, "most unresolved requests of one signer in each queue. A signer never gets more than what is left for all others")
	f.Int64Var(&o.blocks, "max-blocks-ahead", 2_000_000, "how many blocks away a deadline can be")
	f.DurationVar(&o.ahead, "max-time-ahead", 90*24*time.Hour, "how long away a deadline can be, when it is a time")
	f.IntVar(&o.budget.total, "txs-per-block", 10, "most transactions for each block. Gateways of one market share the chain's room, so divide it among them")
	f.IntVar(&o.budget.cancels, "cancel-reserve", 6, "how many of them only cancels can use")
	f.IntVar(&o.pace.batch, "batch", 50, "most orders in a transaction")
	f.Uint64Var(&o.pace.baseGas, "base-gas", 200_000, "gas of a transaction")
	f.Uint64Var(&o.pace.orderGas, "order-gas", 400_000, "gas of each request in it")
	f.Uint64Var(&o.pace.maxGas, "max-gas", 25_000_000, "most gas of a transaction")
	f.StringVar(&o.gasPrice, "gas-price", "0.015uluna", "gas price")
	f.Int64Var(&o.pace.timeout, "timeout-blocks", 20, "blocks after which an uncommitted transaction is dead")
	f.DurationVar(&o.pace.resend, "resend", 3*time.Second, "how often to offer what is not committed yet")
	f.DurationVar(&o.pace.index, "index-wait", time.Minute, "how long to wait for the node's transaction index")
	f.Int64Var(&o.pace.promise, "promise-blocks", 10, "within how many blocks a request with nothing ahead of it is on the chain. Every receipt promises it, and a broken promise is evidence against the gateway")
	f.Int64Var(&o.far, "max-promise", farPromise, "most blocks ahead that a receipt promises. The gateway refuses what it could only promise later")
	f.IntVar(&o.pace.window, "cancel-window", 100, "most cancels that are looked at in a round, shared among their signers")
	f.Int64Var(&o.pace.hold, "hold-blocks", 20, "most blocks for which a settlement that cannot end yet keeps the queue waiting. Those in which the market is paused or its batch is not due do not count, but after 50 blocks it steps aside whatever the reason")
	f.DurationVar(&o.pace.retry, "retry", time.Second, "first pause after the chain did not take something")
	f.DurationVar(&o.pace.maxRetry, "max-retry", 10*time.Second, "longest pause. It has to be well below -promise-blocks")
	f.DurationVar(&o.poll, "poll", 500*time.Millisecond, "how often to look at the node when nothing happens")
	f.StringVar(&o.brokers, "brokers", "", "Kafka brokers, separated by commas, when they order the queues")
	f.StringVar(&o.routing, "routing", "", "JSON file that assigns the queues to partitions")
	f.StringVar(&o.committee, "committee", "", "JSON file of the sequencing committee, when it orders the regular queue")
	f.StringVar(&o.peers, "replicas", "", "gRPC addresses of the committee's replicas, separated by commas")
	f.BoolVar(&o.committeeTLS, "replica-tls", false, "use TLS to the replicas")
	if err := f.Parse(args); err != nil {
		return nil, err
	}
	o.limits.backlog = map[entry.Queue]int{entry.Queue_QUEUE_REGULAR: *regular, entry.Queue_QUEUE_CANCEL: *cancels, entry.Queue_QUEUE_TRADE: *trades}
	o.rules.Certified = o.committee != ""
	switch {
	case o.rules.ChainID == "" || o.rules.Market == "" || len(o.rules.Orders) == 0 || o.dir == "" || o.topic == "":
		return nil, errors.New("-chain-id, -market, -orders, -topic and -dir are required")
	case o.receiptKey == "" || o.keys == "" || o.relayKeys == "":
		return nil, errors.New("-receipt-key, -keys and -relay-keys are required")
	case (o.brokers == "") != (o.routing == ""), (o.committee == "") != (o.peers == ""):
		return nil, errors.New("-brokers goes with -routing, and -committee with -replicas")
	case o.brokers != "" && o.committee != "":
		return nil, errors.New("only one of the brokers and the committee can order the regular queue")
	case o.budget.cancels < 1 || o.budget.total <= o.budget.cancels:
		return nil, errors.New("-cancel-reserve must be at least 1 and less than -txs-per-block")
	case o.pace.batch < 1 || o.pace.window < 1 || o.pace.timeout < 1 || o.pace.hold < 1 || o.pace.promise < 1 || o.pace.orderGas < 1 || o.blocks < 1 || o.ahead <= 0 || o.pace.maxGas < o.pace.baseGas+o.pace.orderGas || o.poll <= 0:
		return nil, errors.New("the pace needs positive numbers, and gas for at least one order")
	case o.far < o.pace.promise || o.far > 100_000:
		return nil, errors.New("-max-promise must be at least -promise-blocks and at most 100000")
	}
	return o, nil
}

// hexLines reads secrets, one a line.
func hexLines(path string, count int) ([][]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out [][]byte
	for _, line := range strings.Fields(string(b)) {
		k, err := hex.DecodeString(line)
		if err != nil || len(k) != 32 {
			return nil, fmt.Errorf("%s must hold keys of 32 bytes in hex", path)
		}
		out = append(out, k)
	}
	if len(out) != count {
		return nil, fmt.Errorf("%s must hold %d keys", path, count)
	}
	return out, nil
}

// identity loads the receipt key and checks that it is a published one whose
// window is open.
func (o *options) identity(now time.Time) (entry.Signer, entry.KeySet, error) {
	var keys entry.KeySet
	b, err := os.ReadFile(o.keys)
	if err != nil {
		return entry.Signer{}, keys, err
	}
	if err := errors.Join(json.Unmarshal(b, &keys), keys.Validate()); err != nil {
		return entry.Signer{}, keys, fmt.Errorf("%s: %w", o.keys, err)
	}
	seed, err := hexLines(o.receiptKey, 1)
	if err != nil {
		return entry.Signer{}, keys, err
	}
	s := entry.Signer{Private: ed25519.NewKeyFromSeed(seed[0]), Gateway: keys.Gateway}
	probe, err := s.Head(entry.Head{UnixMs: now.UnixMilli()})
	if err == nil {
		err = keys.VerifyHead(probe)
	}
	return s, keys, err
}

func transport(secure bool) grpc.DialOption {
	if secure {
		return grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12}))
	}
	return grpc.WithTransportCredentials(insecure.NewCredentials())
}

func serve(ctx context.Context, args []string) error {
	o, err := parse(args)
	if err != nil {
		return err
	}
	signer, keys, err := o.identity(time.Now())
	if err != nil {
		return err
	}
	conn, err := dial(o.node, transport(o.nodeTLS))
	if err != nil {
		return err
	}
	defer conn.Close()
	g, err := newGateway(ctx, o, signer, keys, newNode(conn, o.rules.ChainID), admission.New(conn, o.rules.Matchers))
	if err != nil {
		return err
	}
	defer g.close()
	return g.run(ctx)
}

// gateway is the whole service.
type gateway struct {
	options *options
	server  *server
	store   *store
	loops   []func(context.Context)
	closers []func()
}

func (g *gateway) close() {
	for _, c := range slices.Backward(g.closers) {
		c()
	}
}

func newGateway(ctx context.Context, o *options, signer entry.Signer, keys entry.KeySet, chain *node, checker *admission.Checker) (g *gateway, err error) {
	g = &gateway{options: o}
	defer func() {
		if err != nil {
			g.close()
		}
	}()
	price, err := sdk.ParseDecCoin(o.gasPrice)
	if err != nil {
		return nil, fmt.Errorf("-gas-price: %w", err)
	}
	o.pace.gasPrice, o.pace.room = price, new(atomic.Int64)
	if len(o.rules.Matchers) == 0 {
		log.Print("-matchers is empty: anyone may ask for settlements, and none keeps its place in the queue, so later orders can spoil it")
	}
	secrets, err := hexLines(o.relayKeys, 2)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(o.dir, 0o700); err != nil {
		return nil, err
	}
	ordering := "local"
	var assigned routing
	var committee feed.Committee
	switch {
	case o.routing != "":
		if assigned, err = loadRouting(o.routing); err != nil {
			return nil, err
		}
		ordering = assigned.name()
	case o.committee != "":
		if committee, err = loadCommittee(o.committee); err != nil {
			return nil, err
		}
		ordering = "committee"
	}
	if g.store, err = openStore(o.dir+"/gateway.db", signer, o.rules.ChainID, o.rules.Market, ordering); err != nil {
		return nil, err
	}
	g.closers = append(g.closers, func() { _ = g.store.close() })
	if err := g.store.friends(checker.Know); err != nil {
		return nil, err
	}
	drains := map[entry.Queue]*drain{}
	for _, q := range queues {
		d := &drain{
			queue: q, source: localLog{g.store, q}, read: o.rules.Check, store: g.store, node: chain, budget: &o.budget, pace: o.pace,
			topic: o.topic, matchers: o.rules.Matchers, now: time.Now, tries: map[string]*attempt{}, served: map[string]time.Time{}, notes: map[string]string{},
		}
		switch q {
		case entry.Queue_QUEUE_REGULAR:
			d.key = &secp256k1.PrivKey{Key: secrets[0]}
		case entry.Queue_QUEUE_TRADE:
			d.key = &secp256k1.PrivKey{Key: secrets[1]}
		}
		drains[q] = d
	}
	if o.brokers != "" {
		if err := g.useBrokers(ctx, strings.Split(o.brokers, ","), assigned, drains); err != nil {
			return nil, err
		}
	}
	if o.committee != "" {
		s := &sequencing{
			committee: committee, rules: o.rules, store: g.store, node: chain, pace: o.pace, now: time.Now,
		}
		for _, address := range strings.Split(o.peers, ",") {
			c, err := grpc.NewClient(address, transport(o.committeeTLS))
			if err != nil {
				return nil, err
			}
			g.closers = append(g.closers, func() { _ = c.Close() })
			s.replicas = append(s.replicas, replica{address, entry.NewSequencerClient(c), feed.NewSequencingClient(c)})
		}
		if err := s.resume(); err != nil {
			return nil, err
		}
		d := drains[entry.Queue_QUEUE_REGULAR]
		d.source, d.read = s, s.read
		g.loops = append(g.loops, func(ctx context.Context) { loop(ctx, "committee", o.poll, s.step) })
	}
	for _, d := range drains {
		g.loops = append(g.loops, func(ctx context.Context) { d.run(ctx, o.poll) })
	}
	g.server = &server{
		rules: o.rules, limits: o.limits, store: g.store, node: chain, keys: keys, drains: drains, topic: o.topic, poll: o.poll,
		checker: checker, blocks: o.blocks, ahead: o.ahead,
	}
	g.store.terms = &terms{
		clock: g.server.clock, pace: o.pace, cancels: o.budget.cancels, stuck: drains[entry.Queue_QUEUE_CANCEL].noted,
		ordered: map[entry.Queue]bool{
			entry.Queue_QUEUE_REGULAR: o.brokers != "" || o.committee != "", entry.Queue_QUEUE_CANCEL: o.brokers != "", entry.Queue_QUEUE_TRADE: o.brokers != "",
		},
		holds: len(o.rules.Matchers) > 0, far: o.far,
	}
	g.loops = append(g.loops, func(ctx context.Context) {
		loop(ctx, "node", o.poll, func(ctx context.Context) (bool, error) {
			before := g.server.clock()
			head, err := chain.head(ctx)
			if err != nil {
				return false, err
			}
			g.server.setClock(head)
			if head.height > before.height {
				most, err := chain.room(ctx, 0)
				if err != nil {
					return false, err
				}
				o.pace.room.Store(most.gas)
			}
			return false, nil
		})
	})
	return g, nil
}

// useBrokers has a partition order each queue. Every gateway drains all of the
// market's requests. Whoever comes second finds the outcome on the chain.
func (g *gateway) useBrokers(ctx context.Context, brokers []string, assigned routing, drains map[entry.Queue]*drain) error {
	producer, err := newProducer(brokers)
	if err != nil {
		return err
	}
	g.closers = append(g.closers, producer.Close)
	admin := kadm.NewClient(producer)
	ready := &gate{check: func(ctx context.Context) error { return checkCluster(ctx, admin, assigned) }}
	if err := ready.pass(ctx); errors.As(err, new(errUnsafe)) {
		return err
	} else if err != nil {
		log.Printf("the brokers are not ready, so requests wait here: %v", err)
	}
	open := newConsumer(brokers)
	for q, d := range drains {
		a := &appender{store: g.store, queue: q, routing: assigned, producer: producer, admin: admin, gate: ready, consumer: open}
		p := &partition{gate: ready, at: a.at(), open: open}
		d.source = p
		g.closers = append(g.closers, p.close)
		g.loops = append(g.loops, func(ctx context.Context) { a.run(ctx, g.options.poll) })
	}
	return nil
}

// run serves until the context ends, and returns when nothing touches the
// store any more.
func (g *gateway) run(ctx context.Context) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var wait sync.WaitGroup
	defer wait.Wait()
	defer stop()
	for _, l := range g.loops {
		wait.Go(func() { l(ctx) })
	}
	failed := make(chan error, 2)
	for _, w := range []*http.Server{
		{Addr: g.options.listen, Handler: g.server.handler(), ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute},
		{Addr: g.options.admin, Handler: g.server.admin(), ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second},
	} {
		wait.Go(func() {
			if err := w.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				failed <- err
			}
		})
		wait.Go(func() {
			<-ctx.Done()
			grace, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if w.Shutdown(grace) != nil {
				_ = w.Close()
			}
		})
	}
	log.Printf("gateway %s serves market %s of %s on %s", g.server.keys.Gateway, g.options.rules.Market, g.options.rules.ChainID, g.options.listen)
	select {
	case <-ctx.Done():
		return nil
	case err := <-failed:
		return err
	}
}
