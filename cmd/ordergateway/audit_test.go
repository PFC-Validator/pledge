package main

import (
	"context"
	"slices"
	"testing"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	"github.com/terra-money/core/v2/x/pledgeway"
)

func kinds(found []finding) (out []string) {
	for _, f := range found {
		out = append(out, f.Kind)
	}
	return out
}

func decodeReceipt(t testing.TB, b []byte) (r entry.SignedReceipt) {
	require.NoError(t, pledgeway.DecodeCanonical(b, &r))
	return r
}

// TestDishonestGatewayIsCaught lets a gateway that holds its real key say
// everything it should not. The client has only its own receipts, the
// published log and the chain.
func TestDishonestGatewayIsCaught(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays)
	orders := c.orders(buys(4, func(int) uint64 { return 10 })...)
	g.start()
	stop := c.run(40 * time.Millisecond)
	for _, raw := range orders {
		g.accept(raw)
	}
	g.until("accepted", orders...)
	stop()
	liar := entry.Signer{Private: receiptKey("gateway-a"), Gateway: "gateway-a"}
	honest := logOf("http://" + g.listen)
	cases := func() (out []kept) {
		for _, raw := range orders {
			k := kept{Request: raw}
			for _, r := range g.status(raw).Receipts {
				k.Receipts = append(k.Receipts, r.Bytes)
			}
			out = append(out, k)
		}
		return out
	}
	resign := func(k kept, i int, change func(*entry.Receipt)) []byte {
		r := decodeReceipt(t, k.Receipts[i]).Receipt
		change(&r)
		s, err := liar.Receipt(r)
		require.NoError(t, err)
		b, err := s.Marshal()
		require.NoError(t, err)
		return b
	}
	require.Empty(t, g.auditOf(cases(), honest))

	t.Run("a changed receipt", func(t *testing.T) {
		k := cases()
		b := append([]byte{}, k[0].Receipts[0]...)
		b[len(b)-1] ^= 1
		k[0].Receipts[0] = b
		require.Equal(t, []string{foundForged}, kinds(g.auditOf(k, honest)))
	})
	t.Run("a receipt for another request", func(t *testing.T) {
		k := cases()
		k[0].Receipts = append(k[0].Receipts, k[1].Receipts[0])
		require.Equal(t, []string{foundAltered}, kinds(g.auditOf(k, honest)))
	})
	t.Run("one position for two requests", func(t *testing.T) {
		k := cases()
		k[1].Receipts[0] = resign(k[1], 0, func(r *entry.Receipt) { r.Sequence = 1 })
		found := g.auditOf(k, honest)
		require.Contains(t, kinds(found), foundConflict)
		require.Contains(t, kinds(found), foundRewritten)
		require.True(t, found[0].Proof)
		// In the millisecond in which the key changes it proves nothing.
		ms := decodeReceipt(t, k[1].Receipts[0]).Receipt.UnixMs
		keys := g.keys
		defer func() { g.keys = keys }()
		g.keys.Keys = append(slices.Clone(keys.Keys), entry.Key{ID: "next", FromMs: ms})
		found = g.auditOf(k[1:2], honest)
		require.Contains(t, kinds(found), foundConflict)
		for _, f := range found {
			require.False(t, f.Proof, "%v", f)
		}
	})
	t.Run("a log without the request", func(t *testing.T) {
		headed := time.UnixMilli(decodeReceipt(t, cases()[3].Receipts[0]).Receipt.UnixMs)
		// It drops the second request and closes the gap, with good hashes.
		rewritten := func(ctx context.Context, q entry.Queue, after uint64) (entry.SignedHead, []entry.LogEntry, error) {
			_, entries, err := honest(ctx, q, 0)
			require.NoError(t, err)
			entries = append(entries[:1:1], entries[2:]...)
			var previous []byte
			for i := range entries {
				entries[i].Sequence, entries[i].Previous = uint64(i+1), previous
				previous, err = entries[i].Hash()
				require.NoError(t, err)
			}
			head, err := liar.Head(entry.Head{ChainId: chainID, Market: venue, Queue: q, Sequence: uint64(len(entries)), Entry: previous, UnixMs: headed.UnixMilli()})
			require.NoError(t, err)
			return head, entries, nil
		}
		found := g.auditOf(cases(), rewritten)
		require.Equal(t, []string{foundRewritten, foundRewritten, foundRewritten}, kinds(found))
		require.True(t, found[0].Proof)
		require.True(t, found[1].Proof)
		// The head can have been read before the receipt was on the disk.
		require.False(t, found[2].Proof)
		// A head from before the receipt can be somebody's old copy.
		headed = time.Unix(1, 0)
		found = g.auditOf(cases(), rewritten)
		require.Equal(t, []string{foundRewritten, foundRewritten, foundUnknown}, kinds(found))
	})
	t.Run("a made-up expiry", func(t *testing.T) {
		k := cases()
		k[2].Receipts[1] = resign(k[2], 1, func(r *entry.Receipt) {
			r.Outcome = &entry.Outcome{State: entry.State_STATE_EXPIRED, Height: c.committed()}
		})
		// The deadline is ahead, and the chain has the order.
		// The gateway itself still shows the first outcome.
		require.Equal(t, []string{foundConflict, foundFalse, foundFalse}, kinds(g.auditOf(k, honest)))
	})
	t.Run("a refusal that is another transaction's", func(t *testing.T) {
		bad := c.relayed(relays[2], 0, 1_000_000, signedTwin(t, orders[1]))
		c.block()
		k := cases()
		k[2].Receipts[1] = resign(k[2], 1, func(r *entry.Receipt) {
			r.Outcome = &entry.Outcome{State: entry.State_STATE_REFUSED, Height: c.committed(), TxHash: bad, Reason: "no funds"}
		})
		require.Contains(t, kinds(g.auditOf(k, honest)), foundFalse)
		k = cases()
		k[2].Receipts[1] = resign(k[2], 1, func(r *entry.Receipt) { r.Outcome.TxHash = pledgeway.HashHex([]byte("none")) })
		require.Equal(t, []string{foundConflict, foundFalse}, kinds(g.auditOf(k, honest)))
	})
	t.Run("a failure that the relay caused", func(t *testing.T) {
		starved := c.orders(order{who: alice, side: 1, lots: 1, price: 10})
		tx := c.relayed(relays[2], 1, 90_000, starved[0])
		c.block()
		q, err := g.rules().Check(starved[0])
		require.NoError(t, err)
		first := decodeReceipt(t, cases()[0].Receipts[0]).Receipt
		var receipts [][]byte
		for _, r := range []entry.Receipt{
			{UnixMs: first.UnixMs, Outcome: &entry.Outcome{State: entry.State_STATE_REFUSED, Height: c.committed(), TxHash: tx, Codespace: "sdk", Code: 11}},
		} {
			r.ChainId, r.Market, r.Queue, r.Sequence, r.Signer, r.RequestId, r.Digest, r.SignedDigest = chainID, venue, q.Queue, 9, q.Signer, q.ID, q.Digest, q.SignedDigest
			s, err := liar.Receipt(r)
			require.NoError(t, err)
			b, err := s.Marshal()
			require.NoError(t, err)
			receipts = append(receipts, b)
		}
		require.Equal(t, []string{foundSpoiled}, kinds(g.auditOf([]kept{{Request: starved[0], Receipts: receipts}}, honest)))
	})
	t.Run("a refusal without evidence", func(t *testing.T) {
		// It takes an order, never sends it, and blames something.
		held := c.orders(order{who: bob, side: 1, lots: 1, price: 10, until: c.committed() + 12})
		g.admins("pause/regular")
		a := g.accept(held[0])
		for range 13 {
			c.block()
		}
		k := kept{Request: held[0], Receipts: [][]byte{a.Receipts[0].Bytes}}
		k.Receipts = append(k.Receipts, resign(k, 0, func(r *entry.Receipt) {
			r.Received, r.Outcome = nil, &entry.Outcome{State: entry.State_STATE_REFUSED, Reason: "you had no funds"}
		}))
		found := g.auditOf([]kept{k}, honest)
		require.Equal(t, []string{foundDropped}, kinds(found))
		require.False(t, found[0].Proof)
		require.Contains(t, found[0].Detail, "you had no funds")
		require.Equal(t, excusedUnexplained, g.excuses[0].Kind)
	})
	t.Run("an order that overtook another", func(t *testing.T) {
		g.admins("resume/regular")
		pair := c.orders(buys(2, func(int) uint64 { return 10 })...)
		g.admins("pause/regular")
		g.accept(pair[0])
		g.accept(pair[1])
		// The relay slips the second one past the queue.
		c.relayed(relays[3], 0, 1_000_000, pair[1])
		c.block()
		g.admins("resume/regular")
		stop := c.run(40 * time.Millisecond)
		defer stop()
		g.until("accepted", pair...)
		require.Contains(t, kinds(g.audit(pair...)), foundOvertaken)
	})
}

// signedTwin is another order of the same owner that the chain refuses.
func signedTwin(t testing.TB, raw []byte) []byte {
	var q entry.Request
	require.NoError(t, q.Unmarshal(raw))
	q.Place.Doc.Nonce = "twin"
	return signOrder(t, bob, q.Place.Doc)
}

// relayed puts orders on the chain past every gateway, and returns the
// transaction's hash.
func (c *localChain) relayed(relay wallet, sequence uint64, gas uint64, orders ...[]byte) string {
	n := c.node()
	me, err := n.account(context.Background(), relay.Addr)
	require.NoError(c, err)
	me.sequence = sequence
	d := &drain{key: relay.Key, node: n}
	var send []resolved
	for _, raw := range orders {
		q, err := (entry.Rules{ChainID: chainID, Market: venue, Orders: []string{orderType}, MaxBytes: 1 << 20}).Check(raw)
		require.NoError(c, err)
		send = append(send, resolved{signed: &q})
	}
	messages, err := d.messages(context.Background(), send)
	require.NoError(c, err)
	tx, err := n.build(envelope{key: relay.Key, account: me, gas: gas, fee: sdk.NewCoins(sdk.NewInt64Coin(gasDenom, 1)), timeout: 1_000_000, messages: messages})
	require.NoError(c, err)
	res, err := n.txs.BroadcastTx(context.Background(), &txtypes.BroadcastTxRequest{TxBytes: tx, Mode: txtypes.BroadcastMode_BROADCAST_MODE_SYNC})
	require.NoError(c, err)
	require.Zero(c, res.TxResponse.Code, res.TxResponse.RawLog)
	return hashOf(tx)
}
