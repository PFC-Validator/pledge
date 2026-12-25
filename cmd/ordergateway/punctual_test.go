package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmtservice "github.com/cosmos/cosmos-sdk/client/grpc/cmtservice"
	sdk "github.com/cosmos/cosmos-sdk/types"
	consensustypes "github.com/cosmos/cosmos-sdk/x/consensus/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	market "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	topics "github.com/terra-money/core/v2/x/topics/types"
	"github.com/terra-money/core/v2/x/vaults/vaultstest"
)

const promised = 10

// blocksOf makes a number of blocks.
func (c *localChain) blocksOf(n int) {
	for range n {
		c.block()
	}
}

// now is the audit of a client that has the first receipts and nothing else.
func (l lying) now(more ...[]byte) []finding {
	return l.auditOf([]kept{{Request: l.raw, Receipts: append([][]byte{l.first}, more...)}}, logOf("http://"+l.listen))
}

// stepsAside is a receipt with which a gateway gives a reason to pass over a
// request.
func (g *operated) stepsAside(first []byte, s entry.SteppedAside) []byte {
	r := decodeReceipt(g, first).Receipt
	r.Received, r.SteppedAside, r.UnixMs = nil, &s, r.UnixMs+s.Height*1000
	signed, err := (entry.Signer{Private: receiptKey(g.name), Gateway: g.name}).Receipt(r)
	require.NoError(g, err)
	b, err := signed.Marshal()
	require.NoError(g, err)
	return b
}

func (c *localChain) pause(on bool) {
	c.inBlock(func(ctx sdk.Context) {
		require.NoError(c, c.market.PauseMarket(ctx, &market.MsgPauseMarket{Owner: desk.Addr, Market: venue, Paused: on}))
	})
}

func (c *localChain) atLeast(lots uint64) {
	c.inBlock(func(ctx sdk.Context) {
		require.NoError(c, c.market.SetMinLots(ctx, &market.MsgSetMinLots{Owner: desk.Addr, Market: venue, MinLots: lots}))
	})
}

func oneOrder(c *localChain) []byte {
	return c.orders(order{who: alice, side: 1, lots: 1, price: 10})[0]
}

// TestBrokenPromiseIsFound has a gateway that keeps each kind of request. The
// proposers could have done it, so each is listed with whose blocks these were.
func TestBrokenPromiseIsFound(t *testing.T) {
	for name, make := range map[string]func(*localChain) []byte{
		"order": oneOrder,
		"cancel": func(c *localChain) []byte {
			return c.cancel(alice, pledgeway.HashHex([]byte("an order")), 0, 1_000_000)
		},
		"batch": func(c *localChain) []byte { return c.settle(matcher, "s-1", 1_000_000) },
		"trade": func(c *localChain) []byte {
			rules := entry.Rules{ChainID: chainID, Market: venue, Quotes: []string{quoteType}, Accepts: []string{takeType}, MaxBytes: 1 << 20}
			quote, accept := c.quote()
			return signSettle(t, matcher, entry.SettleTerms{
				Version: entry.SettleVersion, ChainId: chainID, Market: venue, Signer: matcher.Addr, Id: "t-1", Deadline: pledgeway.Deadline{Height: 1_000_000},
				QuoteId: digestOf(t, rules, quote), AcceptId: digestOf(t, rules, accept),
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLying(t, make)
			p := decodeReceipt(t, l.first).Receipt.Promise()
			require.NotNil(t, p)
			require.Equal(t, l.c.committed(), p.Height)
			require.EqualValues(t, promised, p.ByHeight-p.Height)
			l.c.blocksOf(promised - 1)
			require.Empty(t, l.now())
			l.c.block()
			found := l.now()
			require.Equal(t, []string{foundLate}, kinds(found))
			l.open(found)
			require.Len(t, l.excuses, 1)
			e := l.excuses[0]
			require.Equal(t, excusedUnexplained, e.Kind)
			require.EqualValues(t, promised, e.Blocks)
			require.Len(t, e.Full, promised)
			require.Equal(t, full{Height: p.Height + 1, Proposer: fmt.Sprint("validator-", (p.Height+1)%3)}, e.Full[0])
			// Two requests in the same blocks.
			sums := sum(l.name, 2, found, []excuse{e, e})
			require.Equal(t, 2, sums.Unexplained)
			require.Equal(t, promised, sums.QuietBlocks)
			require.Len(t, sums.Proposers, 3)
			require.Equal(t, 4, sums.Proposers[0].Blocks)
			require.Zero(t, sums.Excused)
		})
	}
}

// excused requires that a delay is reported without proof, and returns its one
// excuse.
func excused(t *testing.T, l lying, kind string) excuse {
	t.Helper()
	found := l.now()
	require.Equal(t, []string{foundLate}, kinds(found))
	require.False(t, found[0].Proof, "%v", found)
	require.Len(t, l.excuses, 2)
	require.Equal(t, kind, l.excuses[0].Kind)
	require.Equal(t, excusedUnknown, l.excuses[1].Kind)
	require.Contains(t, found[0].Detail, l.excuses[0].String())
	return l.excuses[0]
}

// TestHonestDelayIsNotProved has gateways that could not be quicker. A reader
// sees why.
func TestHonestDelayIsNotProved(t *testing.T) {
	quiet := func(t *testing.T, l lying) {
		t.Helper()
		require.Empty(t, l.now())
	}
	t.Run("the chain is halted", func(t *testing.T) {
		l := newLying(t, oneOrder)
		l.c.with(func() { l.c.time = l.c.time.Add(48 * time.Hour) })
		l.c.blocksOf(promised - 1)
		quiet(t, l)
	})
	for name, change := range map[string]func(*localChain){
		"blocks are full of bytes": func(c *localChain) { c.limits.MaxBytes = 400 },
		"blocks are full of gas":   func(c *localChain) { c.limits.MaxGas = 4_000_000 },
	} {
		t.Run(name, func(t *testing.T) {
			l := newLying(t, oneOrder)
			l.c.with(func() { change(l.c) })
			for range 3 * promised {
				l.c.commit(relays[2], &topics.MsgExecute{Executor: relays[2].Addr, Topic: topicID, CommandId: "none"})
			}
			e := excused(t, l, excusedFull)
			require.EqualValues(t, 3*promised, e.Blocks)
			require.Len(t, e.Full, 3*promised)
			for _, f := range e.Full {
				require.Equal(t, []share{{Sender: relays[2].Addr, Txs: 1, Gas: 3_000_000, Bytes: f.Bytes}}, f.By)
			}
			// What a block can have now says nothing about those before.
			l.c.with(func() { l.c.limits = cmtproto.BlockParams{MaxBytes: 4 << 20, MaxGas: 200_000_000} })
			require.Equal(t, e, excused(t, l, excusedFull))
			// From here on there is room. The full blocks still speak for it.
			l.c.blocksOf(promised)
			l.open(l.now())
		})
	}
	t.Run("the account cannot send the cancel yet", func(t *testing.T) {
		l := newLying(t, func(c *localChain) []byte {
			return c.cancel(alice, pledgeway.HashHex([]byte("an order")), 1, 1_000_000)
		})
		l.c.blocksOf(3 * promised)
		require.Contains(t, excused(t, l, excusedAccount).Detail, "earlier transaction")
	})
	t.Run("the account cannot pay for the cancel", func(t *testing.T) {
		l := newLying(t, func(c *localChain) []byte {
			return c.cancel(alice, pledgeway.HashHex([]byte("an order")), 0, 1_000_000)
		})
		from, err := sdk.AccAddressFromBech32(alice.Addr)
		require.NoError(t, err)
		l.c.inBlock(func(ctx sdk.Context) {
			all := sdk.NewCoins(sdk.NewCoin(gasDenom, l.c.bank.Amount(ctx, alice.Addr, gasDenom)))
			require.NoError(t, l.c.bank.SendCoinsFromAccountToModule(ctx, from, vaultstest.CommunityPool, all))
		})
		l.c.blocksOf(3 * promised)
		require.Contains(t, excused(t, l, excusedAccount).Detail, "pay the fee")
		l.c.inBlock(func(ctx sdk.Context) { l.c.bank.Give(ctx, alice.Addr, sdk.NewInt64Coin(gasDenom, 1_000_000)) })
		l.c.blocksOf(promised)
		l.open(l.now())
	})
	t.Run("a settlement is ahead in a paused market", func(t *testing.T) {
		c := newChain(t)
		g := newOperated(c, "gateway-a", relays, "-hold-blocks", "4")
		orders := c.orders(order{who: alice, side: 1, lots: 5, price: 20}, order{who: bob, side: 2, lots: 5, price: 20}, order{who: alice, side: 1, lots: 5, price: 30})
		g.start()
		g.accept(orders[0])
		g.accept(orders[1])
		g.blocksTo(c, "accepted", 20, orders[:2]...)
		settle := c.settle(matcher, "s-1", 1_000_000)
		c.pause(true)
		g.accept(settle)
		g.accept(orders[2])
		for range 4 * promised {
			c.block()
			time.Sleep(30 * time.Millisecond)
		}
		// The later order would change the batch that the matcher signed.
		require.Equal(t, "received", g.status(orders[2]).Status)
		require.Empty(t, g.audit(settle, orders[2]))
		c.pause(false)
		g.blocksTo(c, "settled", 20, settle)
		g.blocksTo(c, "accepted", 20, orders[2])
		require.Empty(t, g.audit(settle, orders[2]))
	})
	t.Run("a gateway with much to do", func(t *testing.T) {
		c := newChain(t)
		g := newOperated(c, "gateway-a", relays, "-batch", "4", "-txs-per-block", "2", "-cancel-reserve", "1")
		orders := c.orders(buys(80, func(i int) uint64 { return uint64(1 + i%7) })...)
		g.start()
		for _, raw := range orders {
			g.accept(raw)
		}
		stop := c.run(200 * time.Millisecond)
		defer stop()
		g.until("accepted", orders...)
		require.Empty(t, g.audit(orders...))
	})
}

// TestPausedMarketHoldsForSoLong pauses a market for longer than a settlement
// can keep the queue. The orders behind it then go on. It has its turn before
// later ones when the market is open again.
func TestPausedMarketHoldsForSoLong(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays)
	orders := c.orders(append([]order{
		{who: alice, side: 1, lots: 5, price: 20}, {who: bob, side: 2, lots: 5, price: 20},
	}, buys(6, func(int) uint64 { return 10 })...)...)
	g.start()
	g.accept(orders[0])
	g.accept(orders[1])
	g.blocksTo(c, "accepted", 20, orders[:2]...)
	settle := c.settle(matcher, "s-1", 1_000_000)
	c.pause(true)
	g.accept(settle)
	p := decodeReceipt(t, g.accept(orders[2]).Receipts[0].Bytes).Receipt.Promise()
	require.EqualValues(t, promised+2*txBlocks+maxHold, p.ByHeight-p.Height)
	require.EqualValues(t, txBlocks+maxHold, p.HoldBlocks)
	require.Equal(t, []entry.Waiting{{Matcher: matcher.Addr, Digest: hashOfHex(t, digestOf(t, g.rules(), settle))}}, p.Settlements)
	for range maxHold / 2 {
		c.block()
		time.Sleep(30 * time.Millisecond)
	}
	// A restart does not begin again.
	g.stop()
	g.start()
	took := maxHold/2 + g.blocksTo(c, "accepted", maxHold, orders[2])
	require.Greater(t, took, int64(maxHold-5))
	require.Empty(t, g.audit(orders[2]))
	require.Len(t, g.excuses, 1)
	require.Equal(t, matcher.Addr, g.excuses[0].Matcher)
	require.Equal(t, "still open", g.excuses[0].Ended)
	require.Greater(t, g.excuses[0].Blocks, int64(maxHold-10))
	// Nothing waits for it any more, and the promises are short again.
	p = decodeReceipt(t, g.accept(orders[3]).Receipts[0].Bytes).Receipt.Promise()
	require.Zero(t, p.HoldBlocks)
	g.blocksTo(c, "accepted", int64(promised), orders[3])

	g.admins("pause/regular")
	c.pause(false)
	for _, raw := range orders[4:] {
		g.accept(raw)
	}
	g.admins("resume/regular")
	g.blocksTo(c, "settled", 10, settle)
	g.blocksTo(c, "accepted", 10, orders[4:]...)
	ended := g.verify(settle, g.status(settle))
	for _, raw := range orders[4:] {
		r := g.verify(raw, g.status(raw))
		require.Greater(t, r[len(r)-1].Outcome.Height, ended[len(ended)-1].Outcome.Height)
	}
	for _, f := range g.audit(append(orders, settle)...) {
		require.False(t, f.Proof, "%v", f)
	}
	sums := sum(g.name, len(orders)+1, nil, g.excuses)
	// The settlement stepped aside, and one order was behind it.
	require.Equal(t, 2, sums.Excused)
	require.Zero(t, sums.FalseExcuses)
	require.Equal(t, []keeper{{Matcher: matcher.Addr, Settlements: 1, Settled: 1, Blocks: g.excuses[0].Blocks}}, sums.Matchers)
}

func hashOfHex(t *testing.T, s string) []byte {
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

// TestPromiseCoversEveryBatch cuts random queues as the drain does.
func TestPromiseCoversEveryBatch(t *testing.T) {
	room := new(atomic.Int64)
	p := pace{batch: 20, baseGas: 200_000, orderGas: 400_000, maxGas: 25_000_000, promise: promised, room: room}
	terms := terms{clock: func() clock { return clock{height: 1} }, pace: p}
	random := rand.New(rand.NewSource(1))
	for range 2_000 {
		room.Store(random.Int63n(60_000_000))
		each := min(p.batch, int((p.most()-p.baseGas)/p.orderGas))
		require.LessOrEqual(t, int64(p.most()), max(room.Load()/2, int64(p.baseGas+p.orderGas)))
		var ahead weight
		txs, in, size := 0, 0, 0
		for range random.Intn(60) {
			w := weight{requests: 1, alone: 1}
			if random.Intn(5) > 0 {
				w = weight{requests: 1, bytes: 1 + random.Intn([]int{1_000, 300_000}[random.Intn(2)])}
			}
			ahead = ahead.plus(w, 1)
			if w.alone > 0 {
				txs, in, size = txs+1, 0, 0
				continue
			}
			if in == 0 || in == each || size+w.bytes > batchBytes {
				txs, in, size = txs+1, 0, 0
			}
			in, size = in+1, size+w.bytes
		}
		by := terms.after(entry.Queue_QUEUE_REGULAR, ahead, nil, false).ByHeight
		require.GreaterOrEqual(t, by, int64(1+promised+txBlocks*txs), "%+v", ahead)
	}
}

// limited adds the latest block that a signer takes to a request.
func limited(t *testing.T, r entry.Rules, who wallet, raw []byte, height int64) []byte {
	q, err := r.Check(raw)
	require.NoError(t, err)
	b, err := entry.LatestTerms{Version: entry.LatestVersion, ChainId: chainID, Market: venue, Digest: q.Digest, Height: height}.SigningBytes()
	require.NoError(t, err)
	q.Request.Latest = &entry.Latest{Height: height, Signature: sign(t, who, b)}
	return encodeRequest(t, q.Request)
}

// TestClientSetsTheLatestBlock has requests of each kind that the gateway can
// bring in time, and that it cannot.
func TestClientSetsTheLatestBlock(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays, "-max-promise", "20")
	orders := c.orders(buys(1, func(int) uint64 { return 10 })...)
	g.start()
	for _, q := range []string{"regular", "cancel"} {
		g.admins("pause/" + q)
	}
	now := c.committed()
	require.Eventually(t, func() bool { return g.load().Height == now }, 5*time.Second, 5*time.Millisecond)
	for _, r := range []struct {
		who wallet
		raw []byte
		by  int64
	}{
		{alice, orders[0], now + promised},
		{alice, c.cancel(alice, pledgeway.HashHex([]byte("an order")), 0, 1_000_000), now + promised},
		// The order is ahead of it.
		{matcher, c.settle(matcher, "s-1", 1_000_000), now + promised + txBlocks},
	} {
		early := limited(t, g.rules(), r.who, r.raw, r.by-1)
		code, a, err := g.submit(early)
		require.NoError(t, err)
		require.Equal(t, http.StatusServiceUnavailable, code)
		require.Contains(t, a.Note, fmt.Sprintf("can promise block %d", r.by))
		q, err := g.rules().Check(r.raw)
		require.NoError(t, err)
		code, _, err = g.call(http.MethodGet, "/v1/requests/"+q.Key(), nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusNotFound, code, "a refusal leaves nothing")
		p := decodeReceipt(t, g.accept(limited(t, g.rules(), r.who, r.raw, r.by)).Receipts[0].Bytes).Receipt.Promise()
		require.Equal(t, r.by, p.ByHeight)
		require.Equal(t, r.by, p.Latest)
	}
	// Behind the settlement it could take 50 blocks more, which is too far.
	code, a, err := g.submit(c.orders(buys(1, func(int) uint64 { return 11 })...)[0])
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, code)
	require.Contains(t, a.Note, "could only promise")
}

// TestBadPromisesAreNamed changes what a gateway promises.
func TestBadPromisesAreNamed(t *testing.T) {
	l := newLying(t, oneOrder)
	with := func(change func(*entry.Promise)) []byte {
		r := decodeReceipt(t, l.first).Receipt
		change(r.Received.Promise)
		signed, err := (entry.Signer{Private: receiptKey(l.name), Gateway: l.name}).Receipt(r)
		require.NoError(t, err)
		b, err := signed.Marshal()
		require.NoError(t, err)
		return b
	}
	now := l.c.committed()
	l.c.block()
	for name, r := range map[string]struct {
		raw   []byte
		first []byte
		kind  string
		proof bool
	}{
		"ends before it starts":          {l.raw, with(func(p *entry.Promise) { p.ByHeight = now - 1 }), foundMalformed, true},
		"starts later than it was made":  {l.raw, with(func(p *entry.Promise) { p.Height, p.ByHeight = now+5, now+5+promised }), foundMalformed, true},
		"far away":                       {l.raw, with(func(p *entry.Promise) { p.ByHeight = now + farPromise + 1 }), foundFar, false},
		"later than it says":             {l.raw, with(func(p *entry.Promise) { p.Latest = now + 1 }), foundMalformed, true},
		"the client's block is left out": {limited(t, l.rules(), alice, l.raw, now+promised), l.first, foundFar, false},
	} {
		found := l.auditOf([]kept{{Request: r.raw, Receipts: [][]byte{r.first}}}, logOf("http://"+l.listen))
		at := slices.IndexFunc(found, func(f finding) bool { return f.Kind == r.kind })
		require.GreaterOrEqual(t, at, 0, "%s: %v", name, found)
		require.Equal(t, r.proof, found[at].Proof, name)
	}
}

// stateless is a node that has no older state, or answers for another height.
type stateless struct {
	consensustypes.QueryClient
	latest bool
}

func (s stateless) Params(ctx context.Context, r *consensustypes.QueryParamsRequest, o ...grpc.CallOption) (*consensustypes.QueryParamsResponse, error) {
	if s.latest {
		return s.QueryClient.Params(context.Background(), r, o...)
	}
	return nil, errors.New("pruned")
}

// TestGapsProveNothing has a gateway that is guilty, and an auditor whose node
// cannot show it.
func TestGapsProveNothing(t *testing.T) {
	l := newLying(t, oneOrder)
	l.c.blocksOf(promised)
	l.open(l.now())
	l = newLying(t, oneOrder)
	l.c.commit(relays[2], &topics.MsgExecute{Executor: relays[2].Addr, Topic: topicID, CommandId: "none"})
	l.c.blocksOf(promised)
	l.open(l.now())
	for name, change := range map[string]func(*node){
		"no parameters":            func(n *node) { n.params = stateless{n.params, false} },
		"parameters of today only": func(n *node) { n.params = stateless{n.params, true} },
		"no blocks":                func(n *node) { n.blocks = bare{n.blocks} },
	} {
		found := l.seenBy(change)
		require.Equal(t, []string{foundUnknown}, kinds(found), name)
		require.False(t, found[0].Proof)
		require.Contains(t, found[0].Detail, "To settle it: ", name)
	}
}

// seenBy is the audit with a node that lacks something.
func (l lying) seenBy(change func(*node)) []finding {
	n := l.c.node()
	change(n)
	l.excuses = nil
	a := auditor{keys: l.keys, rules: l.rules(), topic: topicID, node: n, log: logOf("http://" + l.listen), ask: receiptsOf("http://" + l.listen), note: func(e excuse) { l.excuses = append(l.excuses, e) }}
	found, err := a.run(l.Context(), []kept{{Request: l.raw, Receipts: [][]byte{l.first}}})
	require.NoError(l, err)
	return found
}

// bare is a node that has no blocks but the last.
type bare struct{ cmtservice.ServiceClient }

func (bare) GetBlockByHeight(context.Context, *cmtservice.GetBlockByHeightRequest, ...grpc.CallOption) (*cmtservice.GetBlockByHeightResponse, error) {
	return nil, errors.New("pruned")
}

// behind is a node whose last block is some blocks old.
type behind struct {
	cmtservice.ServiceClient
	by int64
}

func (b behind) GetLatestBlock(ctx context.Context, r *cmtservice.GetLatestBlockRequest, o ...grpc.CallOption) (*cmtservice.GetLatestBlockResponse, error) {
	res, err := b.ServiceClient.GetLatestBlock(ctx, r, o...)
	if err == nil {
		res.SdkBlock.Header.Height -= b.by
	}
	return res, err
}

func TestAuditWithoutHistoryIsOpen(t *testing.T) {
	l := newLying(t, oneOrder)
	// The node is not even at the block in which the promise was made.
	early := l.c.node()
	early.blocks = behind{early.blocks, 1}
	found, err := auditor{keys: l.keys, rules: l.rules(), topic: topicID, node: early, log: logOf("http://" + l.listen)}.run(t.Context(), []kept{{Request: l.raw, Receipts: [][]byte{l.first}}})
	require.NoError(t, err)
	require.Equal(t, []string{foundUnknown}, kinds(found))

	l.c.blocksOf(2 * promised)
	n := l.c.node()
	n.blocks = bare{n.blocks}
	a := auditor{keys: l.keys, rules: l.rules(), topic: topicID, node: n, log: logOf("http://" + l.listen), ask: receiptsOf("http://" + l.listen)}
	k := []kept{{Request: l.raw, Receipts: [][]byte{l.first}}}
	found, err = a.run(t.Context(), k)
	require.NoError(t, err)
	require.Equal(t, []string{foundUnknown}, kinds(found))
	require.False(t, found[0].Proof)

	// A gateway that does not answer may have a reason that the client left out.
	a.node, a.ask = l.c.node(), receiptsOf("http://"+l.listen+"/nowhere")
	found, err = a.run(t.Context(), k)
	require.NoError(t, err)
	require.Equal(t, []string{foundLate}, kinds(found))
	require.False(t, found[0].Proof)
}

// TestAuditCommand runs the audit as a client does.
func TestAuditCommand(t *testing.T) {
	l := newLying(t, oneOrder)
	dir := t.TempDir()
	args := []string{
		"-gateway", "http://" + l.listen, "-node", l.c.address, "-chain-id", chainID, "-market", venue, "-topic", topicID, "-orders", orderType,
		"-keys", writeJSON(t, filepath.Join(dir, "keys.json"), l.keys),
		"-receipts", writeJSON(t, filepath.Join(dir, "receipts.json"), []kept{{Request: l.raw, Receipts: [][]byte{l.first}}}),
	}
	var said struct {
		Node struct {
			Height int64
			Time   time.Time
		}
		Findings []finding
		Excuses  []excuse
		Totals   totals
	}
	var out bytes.Buffer
	require.NoError(t, audit(t.Context(), args, &out))
	require.NoError(t, json.Unmarshal(out.Bytes(), &said))
	require.Equal(t, l.c.committed(), said.Node.Height)
	require.NotNil(t, said.Findings)
	require.Empty(t, said.Findings)

	l.c.blocksOf(promised)
	out.Reset()
	require.ErrorIs(t, audit(t.Context(), args, &out), errFindings)
	require.NoError(t, json.Unmarshal(out.Bytes(), &said))
	require.Equal(t, l.c.committed(), said.Node.Height)
	require.Equal(t, []string{foundLate}, kinds(said.Findings))
	require.Len(t, said.Excuses, 1)
	require.Equal(t, totals{Gateway: "gateway-a", Requests: 1, Findings: 1, Unexplained: 1, QuietBlocks: promised, Proposers: said.Totals.Proposers, Fillers: []filler{}, Matchers: []keeper{}}, said.Totals)
}

// TestExcusesAreListed fills blocks, and wants to see who did it.
func TestExcusesAreListed(t *testing.T) {
	l := newLying(t, oneOrder)
	l.c.with(func() { l.c.limits.MaxGas = 4_000_000 })
	for i := range 2 * promised {
		by := relays[2+i%2]
		l.c.commit(by, &topics.MsgExecute{Executor: by.Addr, Topic: topicID, CommandId: "none"})
	}
	excused(t, l, excusedFull)
	// Two requests that wait behind the same blocks.
	twice := []excuse{l.excuses[0], l.excuses[0]}
	twice[1].Request = "another"
	sums := sum("gateway-a", 2, nil, twice)
	require.Equal(t, 2, sums.Excused)
	require.Equal(t, 2*promised, sums.FullBlocks)
	require.Len(t, sums.Fillers, 2)
	for _, f := range sums.Fillers {
		require.Equal(t, promised, f.Blocks)
		require.EqualValues(t, promised*3_000_000, f.Gas)
	}
}

// TestOrderInsideABlockIsFound puts two orders in one block, in either order,
// in one transaction and in two.
func TestOrderInsideABlockIsFound(t *testing.T) {
	for name, reversed := range map[string]bool{"kept": false, "turned around": true} {
		for _, together := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, one transaction %v", name, together), func(t *testing.T) {
				c := newChain(t)
				g := newOperated(c, "gateway-a", relays)
				g.start()
				g.admins("pause/regular")
				pair := c.orders(buys(2, func(int) uint64 { return 10 })...)
				var cases []kept
				for _, raw := range pair {
					cases = append(cases, kept{Request: raw, Receipts: [][]byte{g.accept(raw).Receipts[0].Bytes}})
				}
				sent := [][]byte{pair[0], pair[1]}
				if reversed {
					sent[0], sent[1] = sent[1], sent[0]
				}
				var hashes []string
				if together {
					hash := c.relayed(relays[2], 0, 1_000_000, sent...)
					hashes = []string{hash, hash}
				} else {
					hashes = []string{c.relayed(relays[2], 0, 1_000_000, sent[0]), c.relayed(relays[3], 0, 1_000_000, sent[1])}
				}
				if reversed {
					hashes[0], hashes[1] = hashes[1], hashes[0]
				}
				c.block()
				for i := range cases {
					cases[i].Receipts = append(cases[i].Receipts, g.says(cases[i].Receipts[0], entry.Outcome{State: entry.State_STATE_ACCEPTED, Height: c.committed(), TxHash: hashes[i]}))
				}
				found := g.auditOf(cases, logOf("http://"+g.listen))
				if !reversed {
					require.Empty(t, found)
					return
				}
				require.Equal(t, []string{foundOvertaken}, kinds(found))
				require.False(t, found[0].Proof, "%v", found)
			})
		}
	}
}

// TestSteppingAsideIsSigned has an order that the chain refuses for a while. Its
// gateway says so, and has to show it on the chain.
func TestSteppingAsideIsSigned(t *testing.T) {
	aside := func(g *operated, raw []byte) (out []*entry.SteppedAside) {
		for _, r := range g.verify(raw, g.status(raw)) {
			if r.SteppedAside != nil {
				out = append(out, r.SteppedAside)
			}
		}
		return out
	}
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays)
	orders := c.orders(order{who: alice, side: 1, lots: 1, price: 10}, order{who: bob, side: 1, lots: 9, price: 10})
	g.start()
	g.admins("pause/regular")
	g.accept(orders[0])
	g.accept(orders[1])
	c.atLeast(9)
	g.admins("resume/regular")
	g.blocksTo(c, "accepted", 20, orders[1])
	said := aside(g, orders[0])
	require.Len(t, said, 1)
	require.Contains(t, said[0].Reason, "at least 9 lots")
	require.Greater(t, said[0].ByHeight, said[0].Height)
	for range 20 {
		c.block()
		time.Sleep(60 * time.Millisecond)
	}
	require.Equal(t, 1, c.refusals())
	require.Empty(t, g.audit(orders...))
	g.stop()
	g.start()
	require.Equal(t, said, aside(g, orders[0]))
	c.atLeast(1)
	g.blocksTo(c, "accepted", 40, orders[0])
	require.Equal(t, said, aside(g, orders[0]), "it stays with the outcome")

	// The same words without the refusal are good for as long as they say.
	l := newLying(t, oneOrder)
	l.c.blocksOf(5)
	s := l.stepsAside(l.first, entry.SteppedAside{Height: l.c.committed(), Reason: "no funds", ByHeight: l.c.committed() + 2*promised})
	l.c.blocksOf(2*promised - 1)
	for _, f := range l.now(s) {
		require.False(t, f.Proof, "%v", f)
	}
	require.Equal(t, excusedAside, l.excuses[0].Kind)
	l.c.block()
	l.open(l.now(s))
	require.Equal(t, excusedUnexplained, l.excuses[0].Kind)
	require.Equal(t, excusedFalsely, l.excuses[1].Kind)
	require.Equal(t, 1, sum(l.name, 1, nil, l.excuses).FalseExcuses)
}

// TestFalseReasonIsListed has a gateway that sends the second order first, and
// signs that the first one stepped aside.
func TestFalseReasonIsListed(t *testing.T) {
	for name, by := range map[string]int64{"recorded already": 0, "to be recorded": 5} {
		t.Run(name, func(t *testing.T) {
			c := newChain(t)
			g := newOperated(c, "gateway-a", relays)
			g.start()
			g.admins("pause/regular")
			pair := c.orders(buys(2, func(int) uint64 { return 10 })...)
			first, second := g.accept(pair[0]).Receipts[0].Bytes, g.accept(pair[1]).Receipts[0].Bytes
			s := entry.SteppedAside{Height: c.committed(), Reason: "no funds"}
			if by > 0 {
				s.ByHeight = s.Height + by
			}
			c.relayed(relays[2], 0, 1_000_000, pair[1])
			c.block()
			c.relayed(relays[3], 0, 1_000_000, pair[0])
			c.blocksOf(6)
			found := g.auditOf([]kept{{Request: pair[0], Receipts: [][]byte{first, g.stepsAside(first, s)}}, {Request: pair[1], Receipts: [][]byte{second}}}, logOf("http://"+g.listen))
			require.Equal(t, []string{foundOvertaken}, kinds(found))
			require.False(t, found[0].Proof)
			require.Equal(t, excusedFalsely, g.excuses[0].Kind)
			require.Contains(t, g.excuses[0].Detail, "no funds")
		})
	}
}

// TestLowerLimitProvesNothing lowers the gas of a block when a transaction with
// fifty orders is on its way, so that it can never be in one.
func TestLowerLimitProvesNothing(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays)
	orders := c.orders(buys(51, func(int) uint64 { return 10 })...)
	g.start()
	g.admins("pause/regular")
	for _, raw := range orders[:50] {
		g.accept(raw)
	}
	g.admins("resume/regular")
	size := func() (n int) {
		c.with(func() { n = len(c.pool) })
		return n
	}
	require.Eventually(t, func() bool { return size() == 1 }, 5*time.Second, 5*time.Millisecond)
	var stuck [][]byte
	c.with(func() { stuck, c.pool, c.limits.MaxGas = c.pool, nil, 15_000_000 })
	require.Greater(t, contents(stuck[0]).gas, uint64(15_000_000))
	next := func() {
		c.with(func() { c.pool = nil })
		c.block()
	}
	for range 3 * txBlocks {
		next()
	}
	// Taken when the lower limit already holds, behind what is still stuck.
	require.Eventually(t, func() bool { return g.load().Height == c.committed() }, 5*time.Second, 5*time.Millisecond)
	p := decodeReceipt(t, g.accept(orders[50]).Receipts[0].Bytes).Receipt.Promise()
	for c.committed() <= p.ByHeight {
		next()
	}
	found := g.audit(orders...)
	require.Len(t, found, 51)
	for _, f := range found {
		require.False(t, f.Proof, "%v", f)
	}
	require.Equal(t, 51, sum(g.name, 51, found, g.excuses).Unexplained)
}

// TestEveryHarmIsListed has a gateway that brings orders late, never or in
// another order, and signs whatever could hide it. The test knows the truth.
func TestEveryHarmIsListed(t *testing.T) {
	random := rand.New(rand.NewSource(1))
	harms := 0
	for range 25 {
		c := newChain(t)
		g := newOperated(c, "gateway-a", relays)
		g.start()
		g.admins("pause/regular")
		orders := c.orders(buys(5, func(int) uint64 { return 10 })...)
		cases, by, at, came := make([]kept, 5), make([]int64, 5), make([]int64, 5), make([]int64, 5)
		lies := make([]string, 5)
		now := c.committed()
		for i, raw := range orders {
			first := g.accept(raw).Receipts[0].Bytes
			by[i] = decodeReceipt(t, first).Receipt.Promise().ByHeight
			// In time, late or never.
			at[i] = []int64{now + 1 + random.Int63n(8), now + 1 + random.Int63n(8), by[i] + 1 + random.Int63n(5), 0}[random.Intn(4)]
			cases[i] = kept{Request: raw, Receipts: [][]byte{first}}
			var more []byte
			switch lies[i] = []string{"", "aside", "queued", "refused", "accepted", "nonsense"}[random.Intn(6)]; lies[i] {
			case "aside":
				more = g.stepsAside(first, entry.SteppedAside{Height: now, Reason: "no funds", ByHeight: []int64{0, now + 5, now + 500}[random.Intn(3)]})
			case "queued":
				more = g.queued(first, random.Int63n(100), &entry.Promise{Height: now, ByHeight: now + 500})
			case "refused":
				more = g.says(first, entry.Outcome{State: entry.State_STATE_REFUSED, Height: now, Reason: "no funds"})
			case "accepted":
				more = g.says(first, entry.Outcome{State: entry.State_STATE_ACCEPTED, Height: max(at[i], now)})
			case "nonsense":
				more = g.says(first, entry.Outcome{State: entry.State_STATE_CANCELLED, Height: now})
			}
			if more != nil {
				cases[i].Receipts = append(cases[i].Receipts, more)
			}
		}
		for end := by[4] + 7; c.committed() < end; {
			var send [][]byte
			for _, i := range random.Perm(5) {
				if at[i] == c.committed()+1 {
					send, came[i] = append(send, orders[i]), at[i]*10+int64(len(send))
				}
			}
			if len(send) > 0 {
				me, err := c.node().account(t.Context(), relays[2].Addr)
				require.NoError(t, err)
				c.relayed(relays[2], me.sequence, 3_000_000, send...)
			}
			c.block()
		}
		named := map[string]bool{}
		for _, f := range g.auditOf(cases, logOf("http://"+g.listen)) {
			named[f.Request] = true
		}
		for _, e := range g.excuses {
			named[e.Request] = true
		}
		is := func(i int) bool {
			q, err := g.rules().Check(orders[i])
			require.NoError(t, err)
			return named[q.Key()]
		}
		for i := range orders {
			if came[i] == 0 || came[i]/10 > by[i] {
				harms++
				require.True(t, is(i), "it came at %d of %d, and the gateway said %q", came[i], by[i], lies[i])
			}
			for j := range i {
				if came[i] > 0 && (came[j] == 0 || came[j] > came[i]) {
					harms++
					require.True(t, is(i) || is(j), "the wrong order, and the gateway said %q and %q", lies[j], lies[i])
				}
			}
		}
	}
	require.Greater(t, harms, 50)
}

// queued is a receipt that names a broker.
func (g *operated) queued(first []byte, offset int64, p *entry.Promise) []byte {
	r := decodeReceipt(g, first).Receipt
	r.Received, r.Queued = nil, &entry.Queued{Cluster: "c", Topic: "t", TopicId: "t", Offset: offset, Promise: p}
	signed, err := (entry.Signer{Private: receiptKey(g.name), Gateway: g.name}).Receipt(r)
	require.NoError(g, err)
	b, err := signed.Marshal()
	require.NoError(g, err)
	return b
}

// TestRefusedOnceAndForgottenIsListed has an order that the chain refused for a
// while. The gateway says nothing and brings a later one first.
func TestRefusedOnceAndForgottenIsListed(t *testing.T) {
	for name, again := range map[string]bool{"never sent again": false, "sent behind the other": true} {
		t.Run(name, func(t *testing.T) {
			c := newChain(t)
			g := newOperated(c, "gateway-a", relays)
			g.start()
			g.admins("pause/regular")
			pair := c.orders(order{who: alice, side: 1, lots: 1, price: 10}, order{who: bob, side: 1, lots: 9, price: 10})
			var cases []kept
			for _, raw := range pair {
				cases = append(cases, kept{Request: raw, Receipts: [][]byte{g.accept(raw).Receipts[0].Bytes}})
			}
			c.atLeast(9)
			c.relayed(relays[2], 0, 1_000_000, pair[0])
			c.block()
			require.Equal(t, 1, c.refusals())
			c.atLeast(1)
			c.relayed(relays[2], 1, 1_000_000, pair[1])
			c.block()
			if again {
				c.relayed(relays[2], 2, 1_000_000, pair[0])
			}
			c.blocksOf(3 * promised)
			found := g.auditOf(cases, logOf("http://"+g.listen))
			if again {
				require.Equal(t, []string{foundOvertaken}, kinds(found))
			} else {
				require.Empty(t, found)
			}
			require.Len(t, g.excuses, 1)
			require.Equal(t, excusedUnknown, g.excuses[0].Kind)
		})
	}
}

// TestSettlementThatNeverEndsLetsGo has a settlement that the state after each
// block would take, while the market is paused inside every block.
func TestSettlementThatNeverEndsLetsGo(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays)
	orders := c.orders(order{who: alice, side: 1, lots: 5, price: 20}, order{who: bob, side: 2, lots: 5, price: 20}, order{who: alice, side: 1, lots: 5, price: 10})
	g.start()
	g.accept(orders[0])
	g.accept(orders[1])
	g.blocksTo(c, "accepted", 20, orders[:2]...)
	settle := c.settle(matcher, "s-1", 1_000_000)
	c.with(func() { c.flickers = true })
	from := c.committed()
	g.accept(settle)
	p := decodeReceipt(t, g.accept(orders[2]).Receipts[0].Bytes).Receipt.Promise()
	g.blocksTo(c, "accepted", maxHold+3*txBlocks, orders[2])
	require.LessOrEqual(t, c.committed(), p.ByHeight)
	require.Greater(t, c.committed(), from+maxHold-txBlocks)
	for _, f := range g.audit(settle, orders[2]) {
		require.False(t, f.Proof, "%v", f)
	}
	c.with(func() { c.flickers = false })
	g.blocksTo(c, "settled", 10, settle)
}

// TestAnybodysSettlementsHoldNobody has no matchers, so that everybody can send
// settlements that never end.
func TestAnybodysSettlementsHoldNobody(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays)
	at := slices.Index(g.args, "-matchers")
	g.args = slices.Delete(g.args, at, at+2)
	orders := c.orders(buys(4, func(int) uint64 { return 10 })...)
	g.start()
	for i, raw := range orders {
		g.accept(signSettle(t, bob, entry.SettleTerms{
			Version: entry.SettleVersion, ChainId: chainID, Market: venue, Signer: bob.Addr, Id: fmt.Sprint("junk-", i), Deadline: pledgeway.Deadline{Height: 1_000_000}, Number: 1_000, Digest: pledgeway.Hash([]byte("no batch")),
		}))
		g.accept(raw)
	}
	g.blocksTo(c, "accepted", 30, orders...)
	require.Empty(t, g.audit(orders...))
}
