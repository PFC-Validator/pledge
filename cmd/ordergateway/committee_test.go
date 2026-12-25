package main

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	"github.com/terra-money/core/v2/cmd/ordergateway/admission"
	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	"github.com/terra-money/core/v2/cmd/ordersequencer/replicatest"
	agents "github.com/terra-money/core/v2/x/agents/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	market "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// withholder is a dishonest replica. It takes orders and drops them, and
// serves true batches with too few signatures or another content.
type withholder struct {
	entry.UnimplementedSequencerServer
	honest feed.SequencingClient
	forge  bool
}

func (w *withholder) Submit(context.Context, *entry.SubmitRequest) (*entry.SubmitResponse, error) {
	return &entry.SubmitResponse{}, nil
}

func (w *withholder) Batches(ctx context.Context, q *feed.BatchesRequest) (*feed.BatchesResponse, error) {
	res, err := w.honest.Batches(ctx, q)
	if err != nil {
		return nil, err
	}
	for i := range res.Batches {
		if w.forge = !w.forge; w.forge {
			res.Batches[i].Signatures = res.Batches[i].Signatures[:2]
		} else {
			res.Batches[i].Requests[0] = append([]byte{}, res.Batches[i].Requests[0][1:]...)
		}
	}
	return res, nil
}

func (w *withholder) serve(t testing.TB) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := grpc.NewServer()
	entry.RegisterSequencerServer(s, w)
	feed.RegisterSequencingServer(s, w)
	go func() { _ = s.Serve(l) }()
	t.Cleanup(s.Stop)
	return l.Addr().String()
}

// TestTwoGatewaysOverACommittee is TP6 with the gateways.
func TestTwoGatewaysOverACommittee(t *testing.T) {
	c := newChain(t)
	members := replicatest.New(t, chainID, venue, []string{orderType}, nil)
	conn, err := dial(c.address, transport(false))
	require.NoError(t, err)
	defer conn.Close()
	members.Check = admission.New(conn, nil).Check
	members.Start(0, 1, 2, 3)
	member, honest := members.Clients(3)
	registered := writeJSON(t, filepath.Join(t.TempDir(), "committee.json"), members.Registered)
	at := func(i int) string { return members.Network.Members[i].Service }
	one := newOperated(c, "gateway-a", relays[:2], "-committee", registered, "-replicas", strings.Join([]string{(&withholder{honest: honest}).serve(t), at(0), at(1)}, ","), "-promise-blocks", unhurried)
	two := newOperated(c, "gateway-b", relays[2:], "-committee", registered, "-replicas", strings.Join([]string{at(0), at(1), at(2)}, ","), "-promise-blocks", unhurried)
	orders := c.orders(buys(14, func(i int) uint64 { return uint64(10 + i%3) })...)
	doomed := c.orders(order{who: alice, side: market.Side_SIDE_BUY, lots: 1, price: 9, until: 400})[0]
	// Nobody gets a position past the gateways for what the chain refuses.
	var stray entry.Request
	require.NoError(t, stray.Unmarshal(orders[0]))
	stray.Place.Doc.Principal = nobody.Addr
	_, err = member.Submit(t.Context(), &entry.SubmitRequest{Request: signOrder(t, nobody, stray.Place.Doc)})
	require.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	one.startProcess()
	two.start()
	defer c.run(60 * time.Millisecond)()

	for i, raw := range orders[:8] {
		if i%3 != 1 {
			one.accept(raw)
		}
		if i%3 != 0 {
			two.accept(raw)
		}
	}
	for i, raw := range orders[:8] {
		g := one
		if i%3 == 1 {
			g = two
		}
		g.until("accepted", raw)
		g.provesPlace(members.Registered, raw)
	}

	// The first gateway takes orders and relays none. It dies, and the
	// second one, which never saw them, brings them to the chain.
	one.admins("pause/regular")
	for _, raw := range orders[8:11] {
		one.accept(raw)
	}
	one.until("sequenced", orders[8])
	require.Eventually(t, func() bool {
		for _, raw := range orders[8:11] {
			if _, has := c.intent(digestOf(t, one.rules(), raw)); !has {
				return false
			}
		}
		return true
	}, time.Minute, 50*time.Millisecond)
	one.stop()
	one.startProcess()
	one.admins("resume/regular")
	one.until("accepted", orders[8:11]...)

	// Without a quorum no order gets a position. Cancels go on, through the
	// gateway and past it.
	members.Stop(0, 1)
	one.accept(orders[11])
	two.accept(orders[12])
	two.accept(doomed)
	through := c.cancel(alice, digestOf(t, one.rules(), orders[0]), 0, 1_000_000)
	two.accept(through)
	two.until("cancelled", through)
	var direct entry.Request
	require.NoError(t, direct.Unmarshal(c.cancel(bob, digestOf(t, one.rules(), orders[1]), 0, 1_000_000)))
	res, err := c.node().txs.BroadcastTx(t.Context(), &txtypes.BroadcastTxRequest{TxBytes: direct.Cancel.Tx, Mode: txtypes.BroadcastMode_BROADCAST_MODE_SYNC})
	require.NoError(t, err)
	require.Zero(t, res.TxResponse.Code, res.TxResponse.RawLog)
	require.Eventually(t, func() bool {
		i, _ := c.intent(digestOf(t, one.rules(), orders[1]))
		return i.State == intents.IntentState_INTENT_STATE_CANCELLED
	}, 20*time.Second, 50*time.Millisecond)
	two.until("expired", doomed)
	require.Equal(t, "received", one.status(orders[11]).Status)
	require.Equal(t, "received", two.status(orders[12]).Status)

	members.Start(0, 1)
	one.until("accepted", orders[11])
	two.until("accepted", orders[12])

	// The chain has the orders in the order of the certified positions. The
	// gateways can have a certificate from one member before another has it.
	var want, got []string
	require.Eventually(t, func() bool {
		want = nil
		at := feed.Position{}
		for _, b := range members.Certified(2) {
			next, _, err := members.Registered.Verify(chainID, venue, at, b)
			require.NoError(t, err)
			at = next
			for _, r := range b.Requests {
				_, q, err := one.rules().FromSequence(r)
				require.NoError(t, err)
				if q.DigestHex() != digestOf(t, one.rules(), doomed) {
					want = append(want, q.DigestHex())
				}
			}
		}
		return len(want) >= 13
	}, 30*time.Second, 50*time.Millisecond)
	seen := map[string]bool{}
	messages, _ := sent[*intents.MsgSubmitIntent](c)
	for _, m := range messages {
		if id := intentID(t, m.Doc); !seen[id] {
			seen[id] = true
			got = append(got, id)
		}
	}
	require.Len(t, got, 13)
	require.Equal(t, want, got)
	require.Empty(t, two.audit(orders[12], through))
	require.Empty(t, one.audit(orders[0], orders[2], orders[3], orders[11]))
}

// provesPlace checks the proof of a position with nothing but the registered
// committee and the client's own order.
func (g *operated) provesPlace(c feed.Committee, raw []byte) {
	g.Helper()
	a := g.status(raw)
	require.NotNil(g, a.Proof)
	var proof entry.Inclusion
	require.NoError(g, pledgeway.DecodeCanonical(a.Proof.Bytes, &proof))
	q, err := g.rules().Check(raw)
	require.NoError(g, err)
	sequenced, err := entry.ToSequence(raw, q)
	require.NoError(g, err)
	require.NoError(g, proof.Verify(c, chainID, venue, sequenced))
	// An audit ranks the order by this position and not by the gateway's own.
	var audited audited
	audited.signed = q
	require.NoError(g, auditor{rules: g.rules(), committee: c}.ranked(&audited, a.Proof.Bytes))
	require.Equal(g, rank{"committee", proof.Position}, audited.rank)
	proof.Signatures = proof.Signatures[:2]
	require.Error(g, proof.Verify(c, chainID, venue, sequenced))
}

// TestCommitteeTellsMandatesApart has orders with one ID and other signers. Each
// gets its own position, and what became of one closes no other.
func TestCommitteeTellsMandatesApart(t *testing.T) {
	c := newChain(t)
	members := replicatest.New(t, chainID, venue, []string{orderType}, nil)
	members.Start(0, 1, 2, 3)
	member, _ := members.Clients(3)
	registered := writeJSON(t, filepath.Join(t.TempDir(), "committee.json"), members.Registered)
	g := newOperated(c, "gateway-a", relays, "-committee", registered, "-replicas", members.Network.Members[0].Service+","+members.Network.Members[1].Service, "-promise-blocks", unhurried)
	mandate := c.lend()
	doc := decodeRequest(t, c.orders(order{who: alice, side: market.Side_SIDE_BUY, lots: 1, price: 10})[0]).Place.Doc
	doc.Nonce = agents.NoncePrefix(mandate) + "1"
	direct, delegated := signOrder(t, alice, doc), underMandate(t, bob, mandate, doc, sign)
	// Somebody asks a member for alice's place, with a mandate that nobody gave.
	_, err := member.Submit(t.Context(), &entry.SubmitRequest{Request: underMandate(t, nobody, "m-1", doc, sign)})
	require.NoError(t, err)
	g.start()
	stop := c.run(60 * time.Millisecond)
	defer func() { stop() }()
	g.accept(direct)
	g.accept(delegated)
	g.until("accepted", direct, delegated)
	for _, raw := range [][]byte{direct, delegated} {
		g.provesPlace(members.Registered, raw)
	}
	require.Empty(t, provedKinds(g.audit(direct, delegated)))

	// An outcome without a position closes the order that it is about.
	s, err := openStore(filepath.Join(t.TempDir(), "gateway.db"), entry.Signer{Private: receiptKey(g.name), Gateway: g.name}, chainID, venue, "committee")
	require.NoError(t, err)
	defer s.close()
	q := &sequencing{rules: g.rules(), store: s, node: c.node(), now: time.Now}
	head, err := q.node.head(t.Context())
	require.NoError(t, err)
	closed := func(raw []byte) bool {
		signed, err := g.rules().Check(raw)
		require.NoError(t, err)
		r, _, err := s.admit(raw, signed, limits{backlog: map[entry.Queue]int{entry.Queue_QUEUE_REGULAR: 10}, signer: 10})
		require.NoError(t, err)
		is, err := q.closed(t.Context(), head, &unplaced{Record: r, deadline: signed.Deadline})
		require.NoError(t, err)
		return is
	}
	require.False(t, closed(direct))
	require.False(t, closed(delegated))
	signed, err := g.rules().Check(delegated)
	require.NoError(t, err)
	require.NoError(t, s.resolve(signed.Queue, []resolved{{signed: &signed, outcome: entry.Outcome{State: entry.State_STATE_ACCEPTED, Height: 5}}}, 0, false))
	require.False(t, closed(direct))
	require.True(t, closed(delegated))
}
