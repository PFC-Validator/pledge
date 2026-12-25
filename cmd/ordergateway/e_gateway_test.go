package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	intents "github.com/terra-money/core/v2/x/intents/types"
	market "github.com/terra-money/core/v2/x/marketexecution/types"
)

// raw signs a transaction that is not sent. ahead is how many of the wallet's
// transactions go before it in the same block.
func (c *localChain) raw(who wallet, ahead uint64, messages ...sdk.Msg) []byte {
	n := c.node()
	me, err := n.account(context.Background(), who.Addr)
	require.NoError(c, err)
	me.sequence += ahead
	tx, err := n.build(envelope{key: who.Key, account: me, gas: 3_000_000, fee: sdk.NewCoins(sdk.NewInt64Coin(gasDenom, 1)), timeout: 1_000_000, messages: messages})
	require.NoError(c, err)
	return tx
}

// waiting is what the next block will have. It gives the gateway time to act.
func (c *localChain) waiting() (out [][]byte) {
	for i := 0; i < 40 && len(out) == 0; i++ {
		time.Sleep(10 * time.Millisecond)
		c.with(func() { out = slices.Clone(c.pool) })
	}
	return out
}

func (g *operated) firstOf(raw []byte) ([]byte, *entry.Promise) {
	first := g.accept(raw).Receipts[0].Bytes
	return first, decodeReceipt(g, first).Receipt.Promise()
}

func (c *localChain) open(ctx sdk.Context, on bool) {
	require.NoError(c, c.market.PauseMarket(ctx, &market.MsgPauseMarket{Owner: desk.Addr, Market: venue, Paused: !on}))
}

func placed(t *testing.T, g *operated, raw []byte) *intents.MsgSubmitIntent {
	q, err := g.rules().Check(raw)
	require.NoError(t, err)
	p := q.Request.Place
	return &intents.MsgSubmitIntent{Submitter: relays[2].Addr, Doc: p.Doc, PublicKey: p.PublicKey, Signature: p.Signature}
}

// fitting makes a block as a proposer does: what does not fit under the limits
// stays in the pool, where the gateway's own timeout ends it.
func (c *localChain) fitting() {
	var out, wait [][]byte
	c.with(func() {
		gas, size := int64(0), int64(0)
		for _, tx := range c.pool {
			g := int64(contents(tx).gas)
			if gas+g > c.limits.MaxGas || size+int64(len(tx)) > c.limits.MaxBytes {
				wait = append(wait, tx)
				continue
			}
			gas, size, out = gas+g, size+int64(len(tx)), append(out, tx)
		}
		c.pool = out
	})
	c.block()
	c.with(func() { c.pool = append(wait, c.pool...) })
}

// rotate gives a stopped gateway its next receipt key.
func (g *operated) rotate(n int) {
	next := receiptKey(fmt.Sprint("key ", n))
	public := next.Public().(ed25519.PublicKey)
	now := time.Now().UnixMilli()
	g.keys.Keys[len(g.keys.Keys)-1].UntilMs = now
	g.keys.Keys = append(g.keys.Keys, entry.Key{ID: entry.KeyID(public), PublicKey: hex.EncodeToString(public), FromMs: now})
	writeJSON(g, filepath.Join(g.dir, "keys.json"), g.keys)
	require.NoError(g, os.WriteFile(filepath.Join(g.dir, "receipt"), []byte(hex.EncodeToString(next.Seed())), 0o600))
}

// An honest gateway through keys that change, restarts, halts, lost answers,
// full blocks, pauses, larger smallest orders and new limits. It is audited all
// the time, with all receipts and with the first ones only.
func TestEHonestRunsConvictNobody(t *testing.T) {
	if testing.Short() {
		t.Skip("it takes a minute")
	}
	for seed := range int64(4) {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			r := rand.New(rand.NewSource(seed))
			c := newChain(t)
			// The gateway's clock is far ahead of the chain's, or behind it.
			ahead := seed%2 == 1
			c.with(func() {
				if c.time = time.Now().Add(-72 * time.Hour); ahead {
					c.time = time.Now().Add(time.Hour)
				}
			})
			g := newOperated(c, "gateway-a", relays)
			var want []order
			for i := range 90 {
				want = append(want, order{who: []wallet{alice, bob}[i%2], side: 1, lots: uint64(1 + r.Intn(6)), price: uint64(5 + r.Intn(9)), until: c.committed() + 30 + r.Int63n(200)})
			}
			want[0], want[1] = order{who: alice, side: 1, lots: 5, price: 20}, order{who: bob, side: 2, lots: 5, price: 20}
			orders := c.orders(want...)
			g.start()
			g.accept(orders[0])
			g.accept(orders[1])
			g.blocksTo(c, "accepted", 20, orders[:2]...)
			var cases []kept
			take := func(raw []byte) {
				code, a, err := g.submit(raw)
				require.NoError(t, err)
				if code/100 == 2 {
					cases = append(cases, kept{Request: raw, Receipts: [][]byte{a.Receipts[0].Bytes}})
				}
			}
			next, paused, keys, halts, junk := 2, false, 0, 0, uint64(0)
			found, audits := map[string]int{}, 0
			// seen has every receipt that the gateway ever showed for a request.
			seen := map[string][][]byte{}
			audit := func() {
				audits++
				for _, all := range []bool{false, true} {
					look := cases
					if all {
						look = nil
						for _, k := range cases {
							a := g.status(k.Request)
							full := kept{Request: k.Request, Receipts: seen[string(k.Request)]}
							for _, b := range a.Receipts {
								if !slices.ContainsFunc(full.Receipts, func(was []byte) bool { return bytes.Equal(was, b.Bytes) }) {
									full.Receipts = append(full.Receipts, b.Bytes)
								}
							}
							seen[string(k.Request)] = full.Receipts
							look = append(look, full)
						}
					}
					for _, f := range g.auditOf(look, logOf("http://"+g.listen)) {
						found[f.Kind]++
						require.False(t, f.Proof, "height %d: %v", c.committed(), f)
					}
				}
			}
			for b := range 110 {
				for n := r.Intn(3); n > 0 && next < len(orders); n-- {
					take(orders[next])
					next++
				}
				switch r.Intn(24) {
				case 0:
					paused = !paused
					c.with(func() { c.setup = append(c.setup, func(ctx sdk.Context) { c.open(ctx, !paused) }) })
				case 1:
					take(c.settle(matcher, fmt.Sprint("s-", b), c.committed()+20+r.Int63n(80)))
				case 2:
					take(c.cancel(alice, digestOf(t, g.rules(), orders[2*r.Intn(10)]), junk, c.committed()+60))
					junk++
				case 3:
					g.stop()
					g.start()
				case 4:
					// With a chain ahead of it no new key's window would have begun.
					if ahead {
						break
					}
					g.stop()
					g.rotate(keys)
					keys++
					g.start()
				case 5:
					halts++
					c.with(func() { c.time = c.time.Add(time.Hour) })
				case 6:
					c.with(func() { c.limits.MaxGas = []int64{8_000_000, 30_000_000, 100_000_000}[r.Intn(3)] })
				case 7:
					c.atLeast(uint64(1 + r.Intn(4)))
				case 8:
					c.with(func() { c.lost, c.unanswered, c.lag = 0.2*r.Float64(), 0.2*r.Float64(), int64(r.Intn(2)) })
				case 9:
					c.with(func() { c.flickers = !c.flickers && !paused })
				case 10, 11, 12:
					// Somebody fills the next block.
					tx := c.raw(relays[2], 0, placed(t, g, orders[0]))
					c.with(func() { c.pool = append([][]byte{tx}, c.pool...) })
				}
				time.Sleep(50 * time.Millisecond)
				c.fitting()
				if b%20 == 19 {
					audit()
				}
			}
			c.with(func() { c.flickers, c.lost, c.unanswered, c.lag = false, 0, 0, 0 })
			for range 30 {
				time.Sleep(50 * time.Millisecond)
				c.fitting()
			}
			audit()
			kinds := map[string]int{}
			for _, e := range g.excuses {
				kinds[e.Kind]++
			}
			t.Logf("%d requests, %d keys, %d halts, %d audits. Without proof: %v. Listed at the end: %v", len(cases), keys+1, halts, audits, found, kinds)
		})
	}
}

// An order waits for a settlement in a market that pauses, opens and changes at
// random, also inside the blocks. It is never later than promised.
func TestEHoldIsAtMostFiftyBlocks(t *testing.T) {
	most := int64(0)
	for seed := range int64(3) {
		r := rand.New(rand.NewSource(seed))
		c := newChain(t)
		g := newOperated(c, "gateway-a", relays)
		orders := c.orders(order{who: alice, side: 1, lots: 5, price: 20}, order{who: bob, side: 2, lots: 5, price: 20}, order{who: alice, side: 1, lots: 5, price: 10})
		g.start()
		g.accept(orders[0])
		g.accept(orders[1])
		g.blocksTo(c, "accepted", 20, orders[:2]...)
		settle := c.settle(matcher, "s-1", 1_000_000)
		c.with(func() { c.flickers = true })
		g.accept(settle)
		_, p := g.firstOf(orders[2])
		start := c.committed()
		for g.status(orders[2]).Status != "accepted" && c.committed()-start < 150 {
			c.waiting()
			switch r.Intn(12) {
			case 0:
				c.atLeast(uint64(1 + r.Intn(5)))
			case 1:
				g.stop()
				g.start()
			case 2:
				c.with(func() { c.blind = !c.blind })
			case 3:
				c.with(func() { c.lost = 0.3 - c.lost })
			}
			c.block()
		}
		took := c.committed() - start
		most = max(most, took)
		require.LessOrEqual(t, c.committed(), p.ByHeight, "seed %d", seed)
		for _, f := range g.audit(settle, orders[2]) {
			require.False(t, f.Proof, "%v", f)
		}
	}
	t.Logf("the order behind the settlement took %d blocks at most", most)
	require.LessOrEqual(t, most, int64(maxHold+2*txBlocks))
}

// Two gateways with one name and key, such as a restored copy, contradict each
// other when both give a position away.
func TestETwinGatewayIsProved(t *testing.T) {
	c := newChain(t)
	one, two := newOperated(c, "gateway-a", relays[:2]), newOperated(c, "gateway-a", relays[2:])
	orders := c.orders(buys(2, func(int) uint64 { return 10 })...)
	one.start()
	two.start()
	one.admins("pause/regular")
	two.admins("pause/regular")
	var cases []kept
	for i, g := range []*operated{one, two} {
		cases = append(cases, kept{Request: orders[i], Receipts: [][]byte{g.accept(orders[i]).Receipts[0].Bytes}})
	}
	proved := false
	for _, f := range one.auditOf(cases, logOf("http://"+one.listen)) {
		proved = proved || f.Proof && f.Kind == foundConflict
	}
	require.True(t, proved)
}

// A request whose receipt cannot be signed or stored is not acknowledged and
// leaves no place behind.
func TestEFailedStoreAcknowledgesNothing(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays)
	o, err := parse(g.args)
	require.NoError(t, err)
	s, err := openStore(filepath.Join(t.TempDir(), "gateway.db"), entry.Signer{Private: receiptKey(g.name), Gateway: g.name}, chainID, venue, "log")
	require.NoError(t, err)
	orders := c.orders(buys(2, func(int) uint64 { return 10 })...)
	check := func(raw []byte) entry.Signed {
		q, err := o.rules.Check(raw)
		require.NoError(t, err)
		return q
	}
	_, _, err = s.admit(orders[0], check(orders[0]), o.limits)
	require.NoError(t, err)
	require.NoError(t, s.db.Close())
	_, _, err = s.admit(orders[1], check(orders[1]), o.limits)
	require.Error(t, err)
	require.Equal(t, 1, s.depth(entry.Queue_QUEUE_REGULAR))
}
