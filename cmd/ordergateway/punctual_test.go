package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	cmtservice "github.com/cosmos/cosmos-sdk/client/grpc/cmtservice"
	sdk "github.com/cosmos/cosmos-sdk/types"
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
	r.Received, r.SteppedAside = nil, &s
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

// TestBrokenPromiseIsProved has a gateway that keeps each kind of request. The
// first receipt and the chain are all that it takes to show it.
func TestBrokenPromiseIsProved(t *testing.T) {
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
			require.True(t, found[0].Proof, "%v", found)
		})
	}
}

// TestHonestDelayIsNotProved has gateways that could not be quicker.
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
			quiet(t, l)
			// From here on there is room.
			l.c.blocksOf(promised)
			proved(t, l.now())
		})
	}
	t.Run("the account cannot send the cancel yet", func(t *testing.T) {
		l := newLying(t, func(c *localChain) []byte {
			return c.cancel(alice, pledgeway.HashHex([]byte("an order")), 1, 1_000_000)
		})
		l.c.blocksOf(3 * promised)
		quiet(t, l)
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
		quiet(t, l)
		l.c.inBlock(func(ctx sdk.Context) { l.c.bank.Give(ctx, alice.Addr, sdk.NewInt64Coin(gasDenom, 1_000_000)) })
		l.c.blocksOf(promised)
		proved(t, l.now())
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
}

// TestOrderInsideABlockIsProved puts two orders in one block, in either order,
// in one transaction and in two.
func TestOrderInsideABlockIsProved(t *testing.T) {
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
				require.True(t, found[0].Proof, "%v", found)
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
	l.c.block()
	proved(t, l.now(s))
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
