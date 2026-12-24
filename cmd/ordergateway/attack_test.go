package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	agents "github.com/terra-money/core/v2/x/agents/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	market "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	topics "github.com/terra-money/core/v2/x/topics/types"
	"github.com/terra-money/core/v2/x/vaults/vaultstest"
)

// nobody has a key and no account.
var nobody = vaultstest.NewAccount("nobody")

// refused sends a request that must not get a receipt.
func (g *operated) refused(raw []byte, status int, why string) {
	g.Helper()
	code, a, err := g.submit(raw)
	require.NoError(g, err)
	require.Equal(g, status, code, a.Note)
	require.Contains(g, a.Note, why)
}

// blocksTo makes blocks until requests have a state, and returns how many it
// took.
func (g *operated) blocksTo(c *localChain, state string, most int64, requests ...[]byte) int64 {
	g.Helper()
	start := c.committed()
	for _, raw := range requests {
		for g.status(raw).Status != state {
			require.Less(g, c.committed()-start, most, "%s: %s", g.status(raw).Status, g.status(raw).Note)
			c.block()
			time.Sleep(60 * time.Millisecond)
		}
	}
	return c.committed() - start
}

// rawCancel signs a cancel for any account number.
func (c *localChain) rawCancel(who wallet, id string, me account, timeout int64) []byte {
	tx, err := (&node{chainID: chainID}).build(envelope{
		key: who.Key, account: me, gas: 1_000_000, fee: sdk.NewCoins(sdk.NewInt64Coin(gasDenom, 1)), timeout: timeout,
		messages: []sdk.Msg{&market.MsgCancelOrder{Principal: who.Addr, OrderId: id}},
	})
	require.NoError(c, err)
	return encodeRequest(c, entry.Request{Cancel: &entry.Cancel{Tx: tx, AccountNumber: me.number}})
}

// TestStrangersTakeNoRoom sends what costs its sender nothing. None of it gets
// a receipt or a place.
func TestStrangersTakeNoRoom(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays)
	orders := c.orders(buys(4, func(int) uint64 { return 10 })...)
	g.start()
	g.accept(orders[0])
	g.blocksTo(c, "accepted", 20, orders[0])

	target := digestOf(t, g.rules(), orders[0])
	g.refused(c.rawCancel(nobody, target, account{number: 1_000_000}, 1_000_000), 422, "no account")
	g.refused(c.rawCancel(alice, target, account{number: 1_000_000}, 1_000_000), 422, "account number")
	g.refused(c.cancel(alice, target, 16, 1_000_000), 422, "too far ahead")
	g.refused(c.cancel(alice, target, 0, 1<<40), 422, "deadline is more than")
	// Someone else's reservation, and none at all.
	for _, change := range []func(*intents.IntentDoc){
		func(d *intents.IntentDoc) { d.Principal = nobody.Addr },
		func(d *intents.IntentDoc) { d.Principal, d.Nonce = nobody.Addr, "other" },
	} {
		var q entry.Request
		require.NoError(t, q.Unmarshal(orders[1]))
		change(&q.Place.Doc)
		g.refused(signOrder(t, nobody, q.Place.Doc), 422, "no account")
	}
	var q entry.Request
	require.NoError(t, q.Unmarshal(orders[1]))
	o, err := market.DecodeOrder(q.Place.Doc)
	require.NoError(t, err)
	o.Reservation = "alice/none"
	q.Place.Doc.Payload, err = o.Marshal()
	require.NoError(t, err)
	g.refused(signOrder(t, bob, q.Place.Doc), 422, "refuse it now")
	// A delegate without a mandate borrows a real principal's name.
	require.NoError(t, q.Unmarshal(orders[1]))
	signed, err := (agents.DelegatedIntent{MandateId: "m-1", Doc: q.Place.Doc}).SigningBytes()
	require.NoError(t, err)
	g.refused(encodeRequest(t, entry.Request{Place: &entry.Place{Doc: q.Place.Doc, MandateId: "m-1", PublicKey: nobody.Key.PubKey().Bytes(), Signature: sign(t, nobody, signed)}}), 422, "refuse it now")
	for _, l := range g.load().Queues {
		require.Zero(t, l.Depth, l.Queue)
	}

	// While the node is away, only those that it vouched for before go on. A
	// restart remembers them.
	g.stop()
	g.start()
	c.with(func() { c.down = true })
	g.refused(c.rawCancel(nobody, target, account{number: 1_000_000}, 1_000_000), http.StatusServiceUnavailable, "vouch")
	g.accept(orders[2])
	g.refused(orders[3], http.StatusServiceUnavailable, "vouch")
	c.with(func() { c.down = false })
	g.accept(orders[3])
	g.blocksTo(c, "accepted", 20, orders[2:]...)
}

// TestCancelsKeepMoving has somebody with an account fill the cancel queue
// with cancels that cannot be sent yet.
func TestCancelsKeepMoving(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays, "-cancel-window", "5")
	orders := c.orders(buys(3, func(int) uint64 { return 10 })...)
	g.start()
	for _, raw := range orders[:2] {
		g.accept(raw)
	}
	g.blocksTo(c, "accepted", 20, orders[:2]...)
	var stuck [][]byte
	for i := range 90 {
		raw := c.cancel(bob, pledgeway.HashHex([]byte(fmt.Sprint(i))), uint64(1+i%15), 1_000_000)
		g.accept(raw)
		stuck = append(stuck, raw)
	}
	own := c.cancel(alice, digestOf(t, g.rules(), orders[0]), 0, 1_000_000)
	g.accept(own)
	g.accept(orders[2])
	require.LessOrEqual(t, g.blocksTo(c, "cancelled", 10, own), int64(6))
	g.blocksTo(c, "accepted", 10, orders[2])
	// They are not lost: once the first one is there, one for each sequence
	// goes on.
	first := c.cancel(bob, digestOf(t, g.rules(), orders[1]), 0, 1_000_000)
	g.accept(first)
	g.blocksTo(c, "cancelled", 20, first)
	stop := c.run(60 * time.Millisecond)
	defer stop()
	require.Eventually(t, func() bool { return g.load().Queues[1].Depth == 0 }, 60*time.Second, 50*time.Millisecond)
	ended := map[string]int{}
	for _, raw := range stuck {
		ended[g.status(raw).Status]++
	}
	require.Equal(t, map[string]int{"cancelled": 15, "refused": 75}, ended)
}

// TestJunkWithFundsHoldsUpNobody signs many orders on one real reservation, so
// that each of them looks good until one of them is taken.
func TestJunkWithFundsHoldsUpNobody(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays)
	orders := c.orders(buys(6, func(int) uint64 { return 10 })...)
	g.start()
	g.admins("pause/regular")
	const junk = 40
	for i := range junk {
		var q entry.Request
		require.NoError(t, q.Unmarshal(orders[1]))
		q.Place.Doc.Nonce = fmt.Sprintf("junk-%d", i)
		g.accept(signOrder(t, bob, q.Place.Doc))
	}
	g.accept(orders[0])
	g.admins("resume/regular")
	require.LessOrEqual(t, g.blocksTo(c, "accepted", 30, orders[0]), int64(junk/2))
	// Bob has to wait until some of it is over, and alice does not.
	require.Eventually(t, func() bool { return g.load().Queues[0].Aside >= maxAside }, 5*time.Second, 10*time.Millisecond)
	g.refused(orders[3], http.StatusTooManyRequests, "does not take")
	g.accept(orders[2])
	require.LessOrEqual(t, g.blocksTo(c, "accepted", 30, orders[2]), int64(junk/2))
	// The refusals go on record while nobody else needs the room.
	stop := c.run(60 * time.Millisecond)
	defer stop()
	require.Eventually(t, func() bool { return g.load().Queues[0].Aside == 0 }, 60*time.Second, 50*time.Millisecond)
	require.Equal(t, junk-1, c.refusals())
	g.accept(orders[3])
	g.until("accepted", orders[3])
}

// TestBadRequestsWithoutSimulation has a node that cannot try a transaction.
// The transactions themselves then show which request is bad.
func TestBadRequestsWithoutSimulation(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays)
	orders := c.orders(buys(6, func(int) uint64 { return 10 })...)
	bad := signedTwin(t, orders[1])
	g.start()
	g.admins("pause/regular")
	for _, raw := range append([][]byte{orders[1], bad}, orders[2:]...) {
		g.accept(raw)
	}
	c.with(func() { c.blind = true })
	g.admins("resume/regular")
	g.blocksTo(c, "accepted", 20, orders[1:]...)
	g.blocksTo(c, "refused", 20, bad)
}

// TestLateSettlementsShareTheQueue has settlements that can never end, because
// one of their orders was cancelled, before each new order.
func TestLateSettlementsShareTheQueue(t *testing.T) {
	c := newChain(t)
	const hold = 6
	g := newOperated(c, "gateway-a", relays, "-hold-blocks", fmt.Sprint(hold), "-promise-blocks", unhurried)
	orders := c.orders(append([]order{
		{who: alice, side: market.Side_SIDE_BUY, lots: 5, price: 20}, {who: bob, side: market.Side_SIDE_SELL, lots: 5, price: 20},
	}, buys(6, func(int) uint64 { return 10 })...)...)
	g.start()
	g.accept(orders[0])
	g.accept(orders[1])
	g.blocksTo(c, "accepted", 20, orders[:2]...)
	var late [][]byte
	for i := range 6 {
		late = append(late, c.settle(matcher, fmt.Sprintf("late-%d", i), c.committed()+80))
	}
	cancel := c.cancel(alice, digestOf(t, g.rules(), orders[0]), 0, 1_000_000)
	g.accept(cancel)
	g.blocksTo(c, "cancelled", 10, cancel)
	for i, raw := range late {
		g.accept(raw)
		g.accept(orders[2+i])
	}
	took := g.blocksTo(c, "accepted", 70, orders[2:]...)
	t.Logf("six orders behind six settlements took %d blocks", took)
	// The first one holds the queue, and the queue is then free for as long.
	require.LessOrEqual(t, took, int64(5*hold))
	// They end by their deadline, on the topic.
	g.blocksTo(c, "expired", 90, late...)
	require.Empty(t, g.audit(append(orders[2:], cancel)...))
	for _, f := range g.audit(late...) {
		require.False(t, f.Proof, "%v", f)
	}
}

// commit puts messages of a relay on the chain and returns the transaction.
func (c *localChain) commit(relay wallet, messages ...sdk.Msg) (string, *result) {
	n := c.node()
	me, err := n.account(context.Background(), relay.Addr)
	require.NoError(c, err)
	tx, err := n.build(envelope{key: relay.Key, account: me, gas: 3_000_000, fee: sdk.NewCoins(sdk.NewInt64Coin(gasDenom, 1)), timeout: 1_000_000, messages: messages})
	require.NoError(c, err)
	res, err := n.txs.BroadcastTx(context.Background(), &txtypes.BroadcastTxRequest{TxBytes: tx, Mode: txtypes.BroadcastMode_BROADCAST_MODE_SYNC})
	require.NoError(c, err)
	require.Zero(c, res.TxResponse.Code, res.TxResponse.RawLog)
	c.block()
	r, err := n.find(context.Background(), hashOf(tx))
	require.NoError(c, err)
	require.NotNil(c, r)
	return hashOf(tx), r
}

// says is a receipt in which a gateway claims an outcome.
func (g *operated) says(first []byte, o entry.Outcome) []byte {
	r := decodeReceipt(g, first).Receipt
	r.Received, r.Outcome = nil, &o
	s, err := (entry.Signer{Private: receiptKey(g.name), Gateway: g.name}).Receipt(r)
	require.NoError(g, err)
	b, err := s.Marshal()
	require.NoError(g, err)
	return b
}

func outcomeOf(state entry.State, hash string, r *result) entry.Outcome {
	return entry.Outcome{State: state, Height: r.height, TxHash: hash, Codespace: r.codespace, Code: r.code, Reason: clip(r.log, 200)}
}

// lying is a gateway that took a request and kept it, and then lies about it
// with its own key.
type lying struct {
	*operated
	c     *localChain
	raw   []byte
	first []byte
}

func newLying(t *testing.T, make func(*localChain) []byte) lying {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays)
	raw := make(c)
	g.start()
	for _, q := range []string{"regular", "cancel", "trade"} {
		g.admins("pause/" + q)
	}
	return lying{g, c, raw, g.accept(raw).Receipts[0].Bytes}
}

func (l lying) found(o entry.Outcome) []finding {
	return l.auditOf([]kept{{Request: l.raw, Receipts: [][]byte{l.first, l.says(l.first, o)}}}, logOf("http://"+l.listen))
}

// open requires a finding, none that is proof, and an excuse that lists it.
func (l lying) open(found []finding) {
	l.Helper()
	require.NotEmpty(l, found)
	for _, f := range found {
		require.False(l, f.Proof, "%v", f)
	}
	require.NotEmpty(l, l.excuses)
}

// proved requires a finding that anyone can check.
func proved(t *testing.T, found []finding) {
	t.Helper()
	for _, f := range found {
		if f.Proof {
			return
		}
	}
	t.Fatalf("nothing is proved: %v", found)
}

func TestSpoiledRequestIsFound(t *testing.T) {
	one := func(c *localChain) []byte {
		return c.orders(order{who: alice, side: 1, lots: 1, price: 10, until: c.committed() + 40})[0]
	}
	submit := func(l lying) *intents.MsgSubmitIntent {
		q, err := l.rules().Check(l.raw)
		require.NoError(t, err)
		p := q.Request.Place
		return &intents.MsgSubmitIntent{Submitter: relays[2].Addr, Doc: p.Doc, PublicKey: p.PublicKey, Signature: p.Signature}
	}
	for name, spoil := range map[string]func(*intents.MsgSubmitIntent){
		"nonce":       func(m *intents.MsgSubmitIntent) { m.Doc.Nonce = "x" },
		"amount":      func(m *intents.MsgSubmitIntent) { m.Doc.Quantity = m.Doc.Quantity.AddRaw(1) },
		"payload":     func(m *intents.MsgSubmitIntent) { m.Doc.Payload = append([]byte{}, m.Doc.Payload[1:]...) },
		"key":         func(m *intents.MsgSubmitIntent) { m.PublicKey = matcher.Key.PubKey().Bytes() },
		"signature":   func(m *intents.MsgSubmitIntent) { m.Signature = append([]byte{m.Signature[0] ^ 1}, m.Signature[1:]...) },
		"no evidence": func(m *intents.MsgSubmitIntent) { m.Signature, m.PublicKey = nil, nil },
	} {
		t.Run(name, func(t *testing.T) {
			l := newLying(t, one)
			m := submit(l)
			spoil(m)
			hash, tx := l.c.commit(relays[2], m)
			require.NotZero(t, tx.code)
			// At once, and not only when the deadline is over.
			proved(t, l.found(outcomeOf(entry.State_STATE_REFUSED, hash, tx)))
			o := outcomeOf(entry.State_STATE_EXPIRED, "", tx)
			o.RefusedTxHash = hash
			proved(t, l.found(o))
		})
	}
	t.Run("another order rides along", func(t *testing.T) {
		l := newLying(t, one)
		bad := *submit(l)
		bad.Doc.Nonce = "x"
		hash, tx := l.c.commit(relays[2], submit(l), &bad)
		require.NotZero(t, tx.code)
		l.open(l.found(outcomeOf(entry.State_STATE_REFUSED, hash, tx)))
	})
	t.Run("sent after its deadline", func(t *testing.T) {
		l := newLying(t, one)
		for range 45 {
			l.c.block()
		}
		hash, tx := l.c.commit(relays[2], submit(l))
		require.NotZero(t, tx.code)
		found := l.found(outcomeOf(entry.State_STATE_REFUSED, hash, tx))
		require.Equal(t, []string{foundDropped}, kinds(found))
		l.open(found)
		require.Equal(t, excusedUnexplained, l.excuses[0].Kind)
	})
	t.Run("a wrong reason, height or state", func(t *testing.T) {
		l := newLying(t, one)
		hash, tx := l.c.commit(relays[2], submit(l))
		require.Zero(t, tx.code)
		good := outcomeOf(entry.State_STATE_ACCEPTED, hash, tx)
		require.Empty(t, l.found(good))
		l.c.block()
		for _, change := range []func(*entry.Outcome){
			func(o *entry.Outcome) { o.State = entry.State_STATE_REFUSED },
			func(o *entry.Outcome) { o.State = entry.State_STATE_EXPIRED },
			func(o *entry.Outcome) { o.State = entry.State_STATE_SETTLED },
			func(o *entry.Outcome) { o.State, o.TxHash = entry.State_STATE_EXPIRED, "" },
			func(o *entry.Outcome) { o.Height++ },
			func(o *entry.Outcome) { o.State, o.TxHash = entry.State_STATE_REFUSED, "" },
			func(o *entry.Outcome) { o.TxHash = ""; o.Height++ },
			func(o *entry.Outcome) { o.Codespace, o.Code = "pledgeway", 6 },
			func(o *entry.Outcome) { o.RefusedTxHash = hash },
		} {
			o := good
			change(&o)
			l.open(l.found(o))
		}
	})
	t.Run("given up too early", func(t *testing.T) {
		l := newLying(t, one)
		l.c.inBlock(func(ctx sdk.Context) {
			require.NoError(t, l.c.market.SetMinLots(ctx, &market.MsgSetMinLots{Owner: desk.Addr, Market: venue, MinLots: 9}))
		})
		hash, tx := l.c.commit(relays[2], submit(l))
		require.NotZero(t, tx.code)
		found := l.found(outcomeOf(entry.State_STATE_REFUSED, hash, tx))
		require.Equal(t, []string{foundGivenUp}, kinds(found))
		l.open(found)
	})
}

func TestSpoiledCancelIsFound(t *testing.T) {
	l := newLying(t, func(c *localChain) []byte {
		return c.cancel(alice, pledgeway.HashHex([]byte("an order")), 0, 1_000_000)
	})
	other, tx := l.c.commit(relays[2], &intents.MsgSubmitIntent{Submitter: relays[2].Addr})
	for _, state := range []entry.State{entry.State_STATE_CANCELLED, entry.State_STATE_REFUSED} {
		proved(t, l.found(outcomeOf(state, other, tx)))
	}
	require.NotEmpty(t, l.found(entry.Outcome{State: entry.State_STATE_CANCELLED, Height: tx.height}))
	l.open(l.found(entry.Outcome{State: entry.State_STATE_REFUSED, Height: tx.height, Reason: "another transaction used the account's sequence"}))
	l.open(l.found(entry.Outcome{State: entry.State_STATE_EXPIRED, Height: tx.height}))
}

func TestSpoiledQuoteSettlementIsFound(t *testing.T) {
	var quote, accept []byte
	rules := entry.Rules{ChainID: chainID, Market: venue, Quotes: []string{quoteType}, Accepts: []string{takeType}, MaxBytes: 1 << 20}
	l := newLying(t, func(c *localChain) []byte {
		quote, accept = c.quote()
		return signSettle(t, matcher, entry.SettleTerms{
			Version: entry.SettleVersion, ChainId: chainID, Market: venue, Signer: matcher.Addr, Id: "t-1", Deadline: pledgeway.Deadline{Height: 1_000_000},
			QuoteId: digestOf(t, rules, quote), AcceptId: digestOf(t, rules, accept),
		})
	})
	hash, tx := l.c.commit(relays[2], &market.MsgSettleQuote{Executor: relays[2].Addr, QuoteId: digestOf(t, rules, accept), AcceptId: digestOf(t, rules, accept)})
	require.NotZero(t, tx.code)
	proved(t, l.found(outcomeOf(entry.State_STATE_REFUSED, hash, tx)))
	l.open(l.found(entry.Outcome{State: entry.State_STATE_SETTLED, Height: tx.height}))
	// The same pair before the quote is there is refused for now.
	hash, tx = l.c.commit(relays[2], &market.MsgSettleQuote{Executor: relays[2].Addr, QuoteId: digestOf(t, rules, quote), AcceptId: digestOf(t, rules, accept)})
	require.NotZero(t, tx.code)
	require.Equal(t, []string{foundGivenUp}, kinds(l.found(outcomeOf(entry.State_STATE_REFUSED, hash, tx))))
}

func TestSpoiledSettlementIsFound(t *testing.T) {
	for name, spoil := range map[string]func(*topics.MsgEnqueue){
		"digest": func(m *topics.MsgEnqueue) {
			b, err := (&market.SettleCommand{Market: venue, Number: 1, Digest: pledgeway.Hash([]byte("x"))}).Marshal()
			require.NoError(t, err)
			m.Body = b
		},
		"deadline": func(m *topics.MsgEnqueue) { m.Deadline.Height-- },
	} {
		t.Run(name, func(t *testing.T) {
			l := newLying(t, func(c *localChain) []byte {
				orders := c.orders(order{who: alice, side: market.Side_SIDE_BUY, lots: 5, price: 20}, order{who: bob, side: market.Side_SIDE_SELL, lots: 5, price: 20})
				c.relayed(relays[2], 0, 2_000_000, orders...)
				c.block()
				return c.settle(matcher, "s-1", 1_000_000)
			})
			q, err := l.rules().Check(l.raw)
			require.NoError(t, err)
			m, err := enqueued(topicID, relays[2].Addr, q)
			require.NoError(t, err)
			require.Equal(t, expected.HandlerSettleBatch, m.Handler)
			spoil(m)
			hash, tx := l.c.commit(relays[2], m, &topics.MsgExecute{Executor: relays[2].Addr, Topic: topicID, CommandId: m.CommandId})
			require.Zero(t, tx.code, tx.log)
			command, _, err := l.c.node().command(t.Context(), topicID, m.CommandId)
			require.NoError(t, err)
			o, _ := commandOutcome(*command)
			o.TxHash = hash
			found := l.found(o)
			// Every publisher of the topic could have done it.
			l.open(found)
			// Without the transaction it could be another publisher's doing.
			o.TxHash = ""
			require.Contains(t, kinds(l.found(o)), foundSwapped)
		})
	}
}

// TestDelegatedOrderNamesItsMandate covers what an intent's ID does not say.
func TestDelegatedOrderNamesItsMandate(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays)
	var q entry.Request
	require.NoError(t, q.Unmarshal(c.orders(order{who: alice, side: 1, lots: 1, price: 10})[0]))
	under := func(mandate string) entry.Signed {
		b, err := (agents.DelegatedIntent{MandateId: mandate, Doc: q.Place.Doc}).SigningBytes()
		require.NoError(t, err)
		s, err := g.rules().Check(encodeRequest(t, entry.Request{Place: &entry.Place{Doc: q.Place.Doc, MandateId: mandate, PublicKey: bob.Key.PubKey().Bytes(), Signature: sign(t, bob, b)}}))
		require.NoError(t, err)
		return s
	}
	a := auditor{rules: g.rules(), topic: topicID}
	one, two := under("m-1"), under("m-2")
	require.Equal(t, one.Digest, two.Digest)
	message := func(s entry.Signed) result {
		p := s.Request.Place
		return result{messages: []sdk.Msg{&agents.MsgSubmitDelegated{Submitter: relays[0].Addr, MandateId: p.MandateId, Doc: p.Doc, PublicKey: p.PublicKey, Signature: p.Signature}}}
	}
	require.True(t, a.carries(message(one), "", one))
	require.False(t, a.carries(message(two), "", one))
	p := one.Request.Place
	require.False(t, a.carries(result{messages: []sdk.Msg{&intents.MsgSubmitIntent{Doc: p.Doc, PublicKey: p.PublicKey, Signature: p.Signature}}}, "", one))

	s, err := openStore(t.TempDir()+"/x.db", entry.Signer{Private: receiptKey("gateway-a"), Gateway: "gateway-a"}, chainID, venue, "local")
	require.NoError(t, err)
	defer s.close()
	most := limits{backlog: map[entry.Queue]int{entry.Queue_QUEUE_REGULAR: 10}, signer: 10}
	_, _, err = s.admit(encodeRequest(t, one.Request), one, most)
	require.NoError(t, err)
	_, _, err = s.admit(encodeRequest(t, two.Request), two, most)
	require.ErrorIs(t, err, errConflict)

	// What became of one says nothing about the principal's own signature for
	// the same intent, though both have its ID.
	require.NoError(t, s.resolve(one.Queue, []resolved{{position: 1, signed: &one, outcome: entry.Outcome{State: entry.State_STATE_ACCEPTED, Height: 5, TxHash: "AB"}}}, 1, false))
	raw := encodeRequest(t, q)
	direct, err := g.rules().Check(raw)
	require.NoError(t, err)
	require.Equal(t, one.Digest, direct.Digest)
	_, _, err = s.admit(raw, direct, most)
	require.NoError(t, err)
	st, err := s.find(direct.Key())
	require.NoError(t, err)
	require.Nil(t, st.outcome)
	st, err = s.find(one.Key())
	require.NoError(t, err)
	require.Len(t, st.receipts, 2)
	for _, r := range st.receipts {
		require.NoError(t, one.Matches(r.Receipt))
		require.Error(t, two.Matches(r.Receipt))
	}
}

// TestReceiptsAreForOneMandate shows an honest gateway's receipts with the same
// order as the client signed it under a mandate.
func TestReceiptsAreForOneMandate(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays)
	g.start()
	sent := c.orders(order{who: alice, side: 1, lots: 1, price: 10})[0]
	var q entry.Request
	require.NoError(t, q.Unmarshal(sent))
	b, err := (agents.DelegatedIntent{MandateId: "m-1", Doc: q.Place.Doc}).SigningBytes()
	require.NoError(t, err)
	q.Place.MandateId, q.Place.Signature = "m-1", sign(t, alice, b)
	g.accept(sent)
	g.blocksTo(c, "accepted", 20, sent)
	other := kept{Request: encodeRequest(t, q)}
	for _, r := range g.status(sent).Receipts {
		other.Receipts = append(other.Receipts, r.Bytes)
	}
	require.Len(t, other.Receipts, 2)
	found := g.auditOf([]kept{other}, logOf("http://"+g.listen))
	require.Equal(t, []string{foundAltered, foundAltered}, kinds(found)[:2])
	for _, f := range found {
		require.False(t, f.Proof, "%v", f)
	}
}

// TestNobodyFillsAQueue has many signers that each take what they can.
func TestNobodyFillsAQueue(t *testing.T) {
	c := newChain(t)
	s, err := openStore(t.TempDir()+"/x.db", entry.Signer{Private: receiptKey("gateway-a"), Gateway: "gateway-a"}, chainID, venue, "local")
	require.NoError(t, err)
	defer s.close()
	most := limits{backlog: map[entry.Queue]int{entry.Queue_QUEUE_REGULAR: 100}, signer: 60}
	take := func(who string) (n int) {
		for {
			q := entry.Signed{Queue: entry.Queue_QUEUE_REGULAR, Signer: who}
			if err := s.room(q, most); err != nil {
				require.True(t, strings.Contains(err.Error(), "full") || strings.Contains(err.Error(), "unresolved"), err.Error())
				return n
			}
			_, full := s.take(q, most)
			require.NoError(c, full)
			n++
		}
	}
	require.Equal(t, 50, take("greedy"))
	for i := range 4 {
		require.NotZero(t, take(fmt.Sprint(i)))
	}
	require.Less(t, s.depth(entry.Queue_QUEUE_REGULAR), 100)
}
