package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	"github.com/terra-money/core/v2/cmd/ordersequencer/replicatest"
	intents "github.com/terra-money/core/v2/x/intents/types"
	marketkeeper "github.com/terra-money/core/v2/x/marketexecution/keeper"
	market "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// serveEnv makes the test binary run as the gateway itself, so that a test can
// kill it.
const serveEnv = "ORDERGATEWAY_TEST_SERVE"

func TestMain(m *testing.M) {
	if os.Getenv(serveEnv) != "" {
		if err := serve(context.Background(), os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

// operated is a gateway's directory and command line.
type operated struct {
	testing.TB
	name          string
	dir           string
	listen, admin string
	keys          entry.KeySet
	args          []string
	stop          func()
	// excuses are those of the last audit.
	excuses []excuse
}

func writeJSON(t testing.TB, path string, v any) string {
	b, err := json.Marshal(v)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, b, 0o600))
	return path
}

func receiptKey(name string) ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed(pledgeway.Hash([]byte("receipts of " + name)))
}

func keySet(name string) entry.KeySet {
	public := receiptKey(name).Public().(ed25519.PublicKey)
	return entry.KeySet{Gateway: name, Keys: []entry.Key{{ID: entry.KeyID(public), PublicKey: hex.EncodeToString(public)}}}
}

// newOperated prepares a gateway that uses two relay accounts.
func newOperated(c *localChain, name string, relays []wallet, more ...string) *operated {
	g := &operated{TB: c, name: name, dir: c.TempDir(), listen: replicatest.Address(c), admin: replicatest.Address(c), keys: keySet(name)}
	seed, relay := filepath.Join(g.dir, "receipt"), filepath.Join(g.dir, "relay")
	require.NoError(c, os.WriteFile(seed, []byte(hex.EncodeToString(receiptKey(name).Seed())), 0o600))
	require.NoError(c, os.WriteFile(relay, []byte(hex.EncodeToString(relays[0].Key.Bytes())+"\n"+hex.EncodeToString(relays[1].Key.Bytes())), 0o600))
	g.args = append([]string{
		"-listen", g.listen, "-admin", g.admin, "-node", c.address, "-dir", filepath.Join(g.dir, "data"), "-receipt-key", seed, "-relay-keys", relay,
		"-keys", writeJSON(c, filepath.Join(g.dir, "keys.json"), g.keys), "-chain-id", chainID, "-market", venue, "-topic", topicID,
		"-orders", orderType, "-quotes", quoteType, "-accepts", takeType, "-matchers", matcher.Addr,
		"-poll", "20ms", "-resend", "150ms", "-index-wait", "1s", "-retry", "50ms", "-max-retry", "400ms",
	}, more...)
	if slices.Contains(more, unhurried) {
		g.args = append(g.args, "-max-promise", "100000")
	}
	return g
}

// unhurried is a promise for tests with blocks that come faster than the
// machine can be expected to follow.
const unhurried = "10000"

func (g *operated) rules() entry.Rules {
	o, err := parse(g.args)
	require.NoError(g, err)
	return o.rules
}

// start runs the gateway in this process.
func (g *operated) start() {
	g.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, g.args) }()
	g.stop = sync.OnceFunc(func() {
		cancel()
		require.NoError(g, <-done)
	})
	g.Cleanup(g.stop)
	g.wait()
}

// startProcess runs the gateway in a process of its own. stop kills it with no
// warning.
func (g *operated) startProcess() {
	g.Helper()
	cmd := exec.Command(os.Args[0], g.args...)
	cmd.Env = append(os.Environ(), serveEnv+"=1")
	var said bytes.Buffer
	cmd.Stderr = &said
	require.NoError(g, cmd.Start())
	g.stop = sync.OnceFunc(func() {
		_ = cmd.Process.Signal(syscall.SIGKILL)
		_ = cmd.Wait()
		if g.Failed() {
			g.Logf("%s said:\n%s", g.name, said.String())
		}
	})
	g.Cleanup(g.stop)
	g.wait()
}

func (g *operated) wait() {
	require.Eventually(g, func() bool {
		code, _, err := g.call(http.MethodGet, "/v1/keys", nil)
		return err == nil && code == http.StatusOK
	}, 60*time.Second, 20*time.Millisecond)
}

var client = &http.Client{Timeout: 20 * time.Second}

func (g *operated) call(method, path string, body []byte) (int, []byte, error) {
	r, err := http.NewRequest(method, "http://"+g.listen+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	res, err := client.Do(r)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return res.StatusCode, b, err
}

func (g *operated) admins(action string) {
	g.Helper()
	res, err := client.Post("http://"+g.admin+"/v1/"+action, "", nil)
	require.NoError(g, err)
	require.NoError(g, res.Body.Close())
	require.Equal(g, http.StatusNoContent, res.StatusCode)
}

// submit sends a request and checks every receipt of the answer.
func (g *operated) submit(raw []byte) (int, answer, error) {
	code, b, err := g.call(http.MethodPost, "/v1/requests", raw)
	if err != nil {
		return 0, answer{}, err
	}
	var a answer
	if code >= 300 {
		var why map[string]string
		require.NoError(g, json.Unmarshal(b, &why))
		a.Note = why["error"]
		return code, a, nil
	}
	require.NoError(g, json.Unmarshal(b, &a))
	g.verify(raw, a)
	return code, a, nil
}

func (g *operated) verify(raw []byte, a answer) []entry.Receipt {
	g.Helper()
	q, err := g.rules().Check(raw)
	require.NoError(g, err)
	require.NotEmpty(g, a.Receipts)
	var out []entry.Receipt
	for _, r := range a.Receipts {
		var s entry.SignedReceipt
		require.NoError(g, pledgeway.DecodeCanonical(r.Bytes, &s))
		require.NoError(g, g.keys.VerifyReceipt(s))
		require.NoError(g, q.Matches(s.Receipt))
		require.Equal(g, a.Sequence, s.Receipt.Sequence)
		out = append(out, s.Receipt)
	}
	require.NotNil(g, out[0].Received)
	return out
}

func (g *operated) accept(raw []byte) answer {
	g.Helper()
	code, a, err := g.submit(raw)
	require.NoError(g, err)
	require.Equal(g, http.StatusAccepted, code, a.Note)
	return a
}

func (g *operated) status(raw []byte) answer {
	g.Helper()
	q, err := g.rules().Check(raw)
	require.NoError(g, err)
	code, b, err := g.call(http.MethodGet, "/v1/requests/"+q.Key(), nil)
	require.NoError(g, err)
	require.Equal(g, http.StatusOK, code, string(b))
	var a answer
	require.NoError(g, json.Unmarshal(b, &a))
	g.verify(raw, a)
	return a
}

// until waits for requests to end in a state.
func (g *operated) until(state string, requests ...[]byte) {
	g.Helper()
	for _, raw := range requests {
		var a answer
		deadline := time.Now().Add(90 * time.Second)
		for a = g.status(raw); a.Status != state; a = g.status(raw) {
			if time.Now().After(deadline) {
				require.Equal(g, state, a.Status, a.Note)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

type load struct {
	Queues   []report           `json:"queues"`
	Receipt  map[string]float64 `json:"receipt_ms"`
	Commit   map[string]float64 `json:"commit_ms"`
	PerOwner int                `json:"signer_limit"`
	Height   int64              `json:"height,string"`
}

func (g *operated) load() (l load) {
	g.Helper()
	code, b, err := g.call(http.MethodGet, "/v1/queues", nil)
	require.NoError(g, err)
	require.Equal(g, http.StatusOK, code)
	require.NoError(g, json.Unmarshal(b, &l))
	return l
}

// audit runs a client's own check over what it kept.
func (g *operated) audit(requests ...[]byte) []finding {
	g.Helper()
	var cases []kept
	for _, raw := range requests {
		k, a := kept{Request: raw}, g.status(raw)
		for _, r := range a.Receipts {
			k.Receipts = append(k.Receipts, r.Bytes)
		}
		if a.Proof != nil {
			k.Proof = a.Proof.Bytes
		}
		cases = append(cases, k)
	}
	return g.auditOf(cases, logOf("http://"+g.listen))
}

func (g *operated) auditOf(cases []kept, log func(context.Context, entry.Queue, uint64) (entry.SignedHead, []entry.LogEntry, error)) []finding {
	g.Helper()
	o, err := parse(g.args)
	require.NoError(g, err)
	conn, err := dial(o.node, transport(false))
	require.NoError(g, err)
	defer conn.Close()
	a := auditor{keys: g.keys, rules: o.rules, topic: o.topic, node: newNode(conn, chainID), log: log, ask: receiptsOf("http://" + g.listen), far: o.far, note: func(e excuse) { g.excuses = append(g.excuses, e) }}
	g.excuses = nil
	if o.committee != "" {
		a.committee, err = loadCommittee(o.committee)
		require.NoError(g, err)
	}
	found, err := a.run(context.Background(), cases)
	require.NoError(g, err)
	return found
}

func digestOf(t testing.TB, r entry.Rules, raw []byte) string {
	q, err := r.Check(raw)
	require.NoError(t, err)
	return q.DigestHex()
}

func buys(n int, price func(int) uint64) (out []order) {
	for i := range n {
		out = append(out, order{who: []wallet{alice, bob}[i%2], side: market.Side_SIDE_BUY, lots: 1, price: price(i)})
	}
	return out
}

// TestBurstCatchesUpInOrder is TP4. Clients reach only the gateway.
func TestBurstCatchesUpInOrder(t *testing.T) {
	c := newChain(t)
	const burst = 60
	g := newOperated(c, "gateway-a", relays, "-max-regular", fmt.Sprint(3*burst/2), "-txs-per-block", "3", "-cancel-reserve", "2", "-batch", "7", "-promise-blocks", unhurried)
	resting := c.orders(order{who: alice, side: market.Side_SIDE_BUY, lots: 1, price: 50})
	g.start()
	stopBlocks := c.run(60 * time.Millisecond)
	defer func() { stopBlocks() }()
	g.accept(resting[0])
	g.until("accepted", resting[0])

	stopBlocks()
	orders := c.orders(buys(burst+1, func(i int) uint64 { return uint64(10 + i%5) })...)
	stopBlocks = c.run(60 * time.Millisecond)
	g.admins("pause/regular")
	var first []answer
	for i, raw := range orders[:burst] {
		a := g.accept(raw)
		require.EqualValues(t, i+2, a.Sequence)
		require.Equal(t, "received", a.Status)
		first = append(first, a)
	}
	// The queue is full, and says so before it stores anything.
	code, a, err := g.submit(orders[burst])
	require.NoError(t, err)
	require.Equal(t, http.StatusTooManyRequests, code)
	require.Contains(t, a.Note, "full")
	// A retry still has its place, and another body under its ID has none.
	code, again, err := g.submit(orders[3])
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, first[3], again)
	var other entry.Request
	require.NoError(t, other.Unmarshal(orders[3]))
	other.Place.Doc.Deadline.Height++
	code, _, err = g.submit(signOrder(t, bob, other.Place.Doc))
	require.NoError(t, err)
	require.Equal(t, http.StatusConflict, code)

	l := g.load()
	require.Equal(t, burst, l.Queues[0].Depth)
	require.True(t, l.Queues[0].Paused)
	require.NotEmpty(t, l.Receipt)
	placed, _ := sent[*intents.MsgSubmitIntent](c)
	require.Len(t, placed, 1, "a paused queue sends nothing")

	// The cancel has room of its own.
	cancel := c.cancel(alice, digestOf(t, g.rules(), resting[0]), 0, 1_000_000)
	g.accept(cancel)
	g.until("cancelled", cancel)

	// Restart in the middle of the backlog.
	g.admins("resume/regular")
	require.Eventually(t, func() bool { return g.load().Queues[0].Depth < burst-10 }, 60*time.Second, 5*time.Millisecond)
	g.stop()
	c.with(func() { c.unanswered = 0.3 })
	g.start()
	require.NotZero(t, g.load().Queues[0].Depth, "the restart was meant to be in the middle")
	require.Equal(t, first[burst-1].Receipts[0], g.status(orders[burst-1]).Receipts[0])
	g.until("accepted", orders[:burst]...)
	require.NotEmpty(t, g.load().Commit)
	require.Zero(t, g.load().Queues[0].Depth)

	// The chain has every order once, in the order of the queue.
	messages, heights := sent[*intents.MsgSubmitIntent](c)
	seen := map[string]bool{}
	var got []string
	for _, m := range messages {
		id := intentID(t, m.Doc)
		if !seen[id] {
			seen[id] = true
			got = append(got, id)
		}
	}
	want := []string{digestOf(t, g.rules(), resting[0])}
	for _, raw := range orders[:burst] {
		want = append(want, digestOf(t, g.rules(), raw))
	}
	require.Equal(t, want, got)
	require.IsNonDecreasing(t, heights)
	// It kept to its budget: three transactions, one of them not a cancel.
	c.with(func() {
		for _, b := range c.blocks {
			require.LessOrEqual(t, len(b.txs), 3, "height %d", b.height)
		}
	})
	require.Empty(t, g.audit(append(orders[:burst:burst], resting[0], cancel)...))
}

// TestSettlementAndStream settles a batch through the topic and follows the
// committed entries over a restart.
func TestSettlementAndStream(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays, "-promise-blocks", unhurried)
	orders := c.orders(order{who: alice, side: market.Side_SIDE_BUY, lots: 5, price: 20}, order{who: bob, side: market.Side_SIDE_SELL, lots: 5, price: 20})
	g.start()
	defer c.run(60 * time.Millisecond)()
	g.accept(orders[0])
	g.accept(orders[1])
	g.until("accepted", orders...)

	code, a, err := g.submit(c.settle(alice, "s-0", 1_000_000))
	require.NoError(t, err)
	require.Equal(t, http.StatusUnprocessableEntity, code, "alice is not a matcher")
	require.Contains(t, a.Note, "matcher")
	settle := c.settle(matcher, "s-1", 1_000_000)
	g.accept(settle)
	g.until("settled", settle)
	c.read(func(ctx sdk.Context) {
		o, err := marketkeeper.NewQueryServerImpl(c.market).Order(ctx, &market.QueryOrderRequest{Id: digestOf(t, g.rules(), orders[0])})
		require.NoError(t, err)
		require.EqualValues(t, 5, o.Order.Filled)
	})

	lines := g.stream(0, 2)
	require.Contains(t, lines[0], digestOf(t, g.rules(), settle))
	g.stop()
	g.start()
	require.Equal(t, lines[1:], g.stream(1, 1), "a cursor goes on where it was")
	require.Equal(t, "settled", g.status(settle).Status)
	for _, path := range []string{"/v1/market", "/v1/orders/" + digestOf(t, g.rules(), orders[0])} {
		code, b, err := g.call(http.MethodGet, path, nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, code, string(b))
	}
	require.Empty(t, g.audit(orders[0], orders[1], settle))
}

func (g *operated) stream(after, lines int) (out []string) {
	g.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://%s/v1/stream?after=%d", g.listen, after), nil)
	require.NoError(g, err)
	res, err := http.DefaultClient.Do(r)
	require.NoError(g, err)
	defer res.Body.Close()
	for s := bufio.NewScanner(res.Body); len(out) < lines && s.Scan(); {
		require.False(g, strings.Contains(s.Text(), `"error"`), s.Text())
		out = append(out, s.Text())
	}
	require.Len(g, out, lines)
	return out
}

// TestQuoteSettles brings a quote, its acceptance and the trade to the chain
// through the trade queue.
func TestQuoteSettles(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays, "-promise-blocks", unhurried)
	quote, accept := c.quote()
	g.start()
	defer c.run(60 * time.Millisecond)()
	settle := signSettle(t, matcher, entry.SettleTerms{
		Version: entry.SettleVersion, ChainId: chainID, Market: venue, Signer: matcher.Addr, Id: "t-1", Deadline: pledgeway.Deadline{Height: 1_000_000},
		QuoteId: digestOf(t, g.rules(), quote), AcceptId: digestOf(t, g.rules(), accept),
	})
	for _, raw := range [][]byte{quote, accept, settle} {
		require.Equal(t, "trade", g.accept(raw).Queue)
	}
	g.until("accepted", quote, accept)
	g.until("settled", settle)
	require.Empty(t, g.audit(quote, accept, settle))
}

// refusals counts the failed transactions of the chain.
func (c *localChain) refusals() (n int) {
	c.with(func() {
		for _, b := range c.blocks {
			for _, code := range b.codes {
				if code != 0 {
					n++
				}
			}
		}
	})
	return n
}

// TestOneBadRequestDoesNotStopTheOthers has a request in the middle of a
// batch that the chain refuses for ever.
func TestOneBadRequestDoesNotStopTheOthers(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays, "-promise-blocks", unhurried)
	orders := c.orders(buys(9, func(int) uint64 { return 10 })...)
	// This one uses the reservation of another order.
	bad := signedTwin(t, orders[1])
	orders = append(orders[:4:4], append([][]byte{bad}, orders[4:]...)...)
	g.start()
	g.admins("pause/regular")
	defer c.run(60 * time.Millisecond)()
	for _, raw := range orders {
		g.accept(raw)
	}
	g.admins("resume/regular")
	g.until("accepted", append(orders[:4:4], orders[5:]...)...)
	g.until("refused", bad)
	last := g.verify(bad, g.status(bad))
	outcome := last[len(last)-1].Outcome
	require.NotEmpty(t, outcome.TxHash)
	require.NotZero(t, outcome.Code)
	require.Equal(t, 1, c.refusals(), "it did not spoil the others' transaction")
	require.Empty(t, g.audit(orders...))
}

// TestRefusalThatCanPass has a market that is closed to small orders for a
// while. An order that the chain takes later is not given up before.
func TestRefusalThatCanPass(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays, "-promise-blocks", unhurried)
	atLeast := func(lots uint64) {
		c.inBlock(func(ctx sdk.Context) {
			require.NoError(t, c.market.SetMinLots(ctx, &market.MsgSetMinLots{Owner: desk.Addr, Market: venue, MinLots: lots}))
		})
	}
	orders := c.orders(order{who: alice, side: 1, lots: 1, price: 10}, order{who: bob, side: 1, lots: 5, price: 10}, order{who: alice, side: 1, lots: 1, price: 10, until: 60})
	g.start()
	g.admins("pause/regular")
	for _, raw := range orders {
		g.accept(raw)
	}
	atLeast(5)
	stop := c.run(60 * time.Millisecond)
	defer func() { stop() }()
	g.admins("resume/regular")
	g.until("accepted", orders[1])
	require.Eventually(t, func() bool { return c.refusals() == 2 }, 20*time.Second, 20*time.Millisecond, "the refusals are put on record")
	require.Contains(t, g.status(orders[0]).Note, "at least 5 lots")
	l := g.load().Queues[0]
	require.Equal(t, []int{0, 2}, []int{l.Depth, l.Aside})
	require.Equal(t, "received", g.status(orders[0]).Status, "the chain can still take it")

	g.stop()
	g.start()
	require.Equal(t, 2, g.load().Queues[0].Aside)
	g.until("expired", orders[2])
	require.Equal(t, 2, c.refusals(), "trying again costs nothing")
	stop()
	atLeast(1)
	stop = c.run(60 * time.Millisecond)
	g.until("accepted", orders[0])
	require.Zero(t, g.load().Queues[0].Aside)
	last := g.verify(orders[0], g.status(orders[0]))
	require.NotEmpty(t, last[len(last)-1].Outcome.RefusedTxHash)
	require.Empty(t, g.audit(orders[:2]...))
	require.Equal(t, []string{foundGivenUp}, kinds(g.audit(orders[2])))
}

// TestExpiryIsFound holds an order back until the chain cannot take it.
func TestExpiryIsFound(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays)
	orders := c.orders(order{who: alice, side: market.Side_SIDE_BUY, lots: 1, price: 10, until: 25}, order{who: bob, side: market.Side_SIDE_BUY, lots: 1, price: 10})
	g.start()
	g.admins("pause/regular")
	g.accept(orders[0])
	g.accept(orders[1])
	defer c.run(60 * time.Millisecond)()
	require.Eventually(t, func() bool { return c.committed() > 25 }, 20*time.Second, 10*time.Millisecond)
	g.admins("resume/regular")
	g.until("expired", orders[0])
	g.until("accepted", orders[1])
	_, has := c.intent(digestOf(t, g.rules(), orders[0]))
	require.False(t, has)
	// The client has the receipt, and the chain shows that it was dropped.
	found := g.audit(orders...)
	require.Equal(t, []string{foundDropped, foundLate}, kinds(found))
	require.False(t, found[0].Proof || found[1].Proof, "%v", found)
	require.Equal(t, 2, sum(g.name, 2, found, g.excuses).Unexplained)

	late := c.orders(order{who: alice, side: market.Side_SIDE_BUY, lots: 1, price: 10, until: 25})
	require.Eventually(t, func() bool {
		code, a, err := g.submit(late[0])
		return err == nil && code == http.StatusUnprocessableEntity && strings.Contains(a.Note, "deadline")
	}, 10*time.Second, 50*time.Millisecond)
}

func (c *localChain) committed() (height int64) {
	c.with(func() { height = c.height })
	return height
}

// TestKilledGatewayLosesNothing kills the process again and again during a
// burst, on a chain that loses broadcasts and answers. Whatever a client has a
// receipt for has to arrive once and in order.
func TestKilledGatewayLosesNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("it starts processes")
	}
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays, "-batch", "4", "-promise-blocks", unhurried)
	orders := c.orders(buys(80, func(i int) uint64 { return uint64(10 + i%7) })...)
	resting := c.orders(buys(4, func(int) uint64 { return 5 })...)
	c.with(func() { c.lost, c.unanswered, c.lag = 0.15, 0.25, 2 })
	defer c.run(30 * time.Millisecond)()
	g.startProcess()
	for _, raw := range resting {
		g.accept(raw)
	}
	g.until("accepted", resting...)

	// One client sends all requests, and sends each again until it has its
	// receipt.
	receipts := make([]answer, len(orders))
	var cancels [][]byte
	sending := make(chan struct{})
	go func() {
		defer close(sending)
		for i, raw := range orders {
			time.Sleep(15 * time.Millisecond)
			for {
				code, a, err := g.submit(raw)
				if err == nil && (code == http.StatusAccepted || code == http.StatusOK) {
					receipts[i] = a
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	}()
	kills := 0
	for running := true; running; kills++ {
		select {
		case <-sending:
			running = false
		case <-time.After(time.Duration(50+c.pick(250)) * time.Millisecond):
		}
		g.stop()
		g.startProcess()
	}
	require.Greater(t, kills, 2)
	for i, raw := range resting {
		q := c.cancel([]wallet{alice, bob}[i%2], digestOf(t, g.rules(), raw), uint64(i/2), 1_000_000)
		g.accept(q)
		cancels = append(cancels, q)
		if i%2 == 1 {
			g.stop()
			g.startProcess()
		}
	}
	g.until("accepted", orders...)
	g.until("cancelled", cancels...)

	var want []string
	for i, raw := range orders {
		now := g.status(raw)
		require.Equal(t, receipts[i].Receipts[0], now.Receipts[0], "a receipt changed")
		want = append(want, digestOf(t, g.rules(), raw))
	}
	var got []string
	seen := map[string]bool{}
	messages, _ := sent[*intents.MsgSubmitIntent](c)
	for _, m := range messages {
		id := intentID(t, m.Doc)
		if !seen[id] {
			seen[id] = true
			got = append(got, id)
		}
	}
	require.Equal(t, want, got[len(resting):])
	require.Empty(t, g.audit(append(append(orders[:len(orders):len(orders)], resting...), cancels...)...))
	t.Logf("the gateway was killed %d times", kills+2)
}

func (c *localChain) pick(n int) (out int) {
	c.with(func() { out = c.random.Intn(n) })
	return out
}

// TestReceiptKeyRotation starts the gateway with its next key. What the old one
// signed stays as it was.
func TestReceiptKeyRotation(t *testing.T) {
	c := newChain(t)
	// Receipts are not dated before the last block, and keys have dates.
	c.with(func() { c.time = time.Now().Add(-time.Hour) })
	g := newOperated(c, "gateway-a", relays, "-promise-blocks", unhurried)
	orders := c.orders(buys(3, func(int) uint64 { return 10 })...)
	g.start()
	stop := c.run(40 * time.Millisecond)
	g.accept(orders[0])
	g.until("accepted", orders[0])
	stop()
	g.accept(orders[1])
	before := []answer{g.status(orders[0]), g.status(orders[1])}
	g.stop()

	next := receiptKey("the next key")
	public := next.Public().(ed25519.PublicKey)
	now := time.Now().UnixMilli()
	g.keys.Keys[0].UntilMs = now
	g.keys.Keys = append(g.keys.Keys, entry.Key{ID: entry.KeyID(public), PublicKey: hex.EncodeToString(public), FromMs: now})
	writeJSON(t, filepath.Join(g.dir, "keys.json"), g.keys)
	// Both keys are good in the millisecond of the change.
	time.Sleep(2 * time.Millisecond)
	require.ErrorContains(t, serve(t.Context(), g.args), "not in use", "the old key's window is over")
	require.NoError(t, os.WriteFile(filepath.Join(g.dir, "receipt"), []byte(hex.EncodeToString(next.Seed())), 0o600))
	g.start()
	defer c.run(40 * time.Millisecond)()
	require.Equal(t, before[0], g.status(orders[0]))
	g.accept(orders[2])
	g.until("accepted", orders...)
	require.Equal(t, before[1].Receipts[0], g.status(orders[1]).Receipts[0])
	require.Empty(t, g.audit(orders...))
}
