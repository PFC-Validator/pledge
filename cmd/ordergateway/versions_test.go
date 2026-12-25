package main

import (
	"bytes"
	"context"
	"fmt"
	"math/big"
	"math/rand"
	"path/filepath"
	"slices"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	curve "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"

	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	agentskeeper "github.com/terra-money/core/v2/x/agents/keeper"
	agents "github.com/terra-money/core/v2/x/agents/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	market "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// signAgain signs with a nonce of the signer's choice, so that the same bytes
// get as many valid signatures as the signer wants.
func signAgain(t testing.TB, who wallet, b []byte, nonce int64) []byte {
	n, k := curve.S256().N, big.NewInt(nonce)
	x, _ := curve.S256().ScalarBaseMult(k.Bytes())
	r := new(big.Int).Mod(x, n)
	s := new(big.Int).Mul(r, new(big.Int).SetBytes(who.Key.Key))
	s.Add(s, new(big.Int).SetBytes(pledgeway.Hash(b)))
	s.Mul(s, new(big.Int).ModInverse(k, n)).Mod(s, n)
	if s.Cmp(new(big.Int).Rsh(n, 1)) > 0 {
		s.Sub(n, s)
	}
	out := append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...)
	require.True(t, pledgeway.VerifySecp256k1(who.Key.PubKey().Bytes(), b, out))
	return out
}

// otherHalf is the second form that ECDSA has for every signature.
func otherHalf(signature []byte) []byte {
	s := new(big.Int).Sub(curve.S256().N, new(big.Int).SetBytes(signature[32:]))
	return append(slices.Clone(signature[:32]), s.FillBytes(make([]byte, 32))...)
}

// lend lets bob sign orders of alice.
func (c *localChain) lend() (mandate string) {
	c.inBlock(func(ctx sdk.Context) {
		most := sdkmath.NewInt(1_000_000_000)
		res, err := agentskeeper.NewMsgServerImpl(c.agents).GrantMandate(ctx, &agents.MsgGrantMandate{Granter: alice.Addr, Terms: agents.MandateTerms{
			ChainId: chainID, Principal: alice.Addr, Delegate: bob.Addr, Nonce: c.id("g"),
			Scope: agents.Scope{
				Vaults: []string{"alice/funds"}, Actions: []string{expected.ActionConsume}, Handlers: []string{expected.HandlerOrder},
				Beneficiaries: []string{market.ClearingAddress().String()}, Expires: pledgeway.Deadline{Height: 1_000_000},
				Limits: []agents.Limit{{Denom: usd, MaxPerOperation: most, MaxTotal: most}},
			},
		}})
		require.NoError(c, err)
		mandate = res.MandateId
	})
	return mandate
}

// underMandate signs an order of somebody else.
func underMandate(t testing.TB, who wallet, mandate string, doc intents.IntentDoc, sign func(testing.TB, wallet, []byte) []byte) []byte {
	b, err := (agents.DelegatedIntent{MandateId: mandate, Doc: doc}).SigningBytes()
	require.NoError(t, err)
	return encodeRequest(t, entry.Request{Place: &entry.Place{Doc: doc, MandateId: mandate, PublicKey: who.Key.PubKey().Bytes(), Signature: sign(t, who, b)}})
}

func decodeRequest(t testing.TB, raw []byte) (q entry.Request) {
	require.NoError(t, q.Unmarshal(raw))
	return q
}

// unknown is a field that no message has, and that a decoder can skip.
var unknown = []byte{0xfa, 0xff, 0x01, 0x01, 0x00}

// again is a signature that differs from the one that sign makes.
func again(t testing.TB, who wallet, b []byte) []byte { return signAgain(t, who, b, 7) }

// ordersLike is all that alice and her delegate can sign for one order. The
// second list is of forms that nobody takes.
func ordersLike(t *testing.T, r entry.Rules, mandate string, first []byte) (good, bad [][]byte) {
	doc := decodeRequest(t, first).Place.Doc
	signed, _, err := doc.SigningBytes()
	require.NoError(t, err)
	with := func(signature []byte) []byte {
		q := decodeRequest(t, first)
		q.Place.Signature = signature
		return encodeRequest(t, q)
	}
	good = append(good, first, with(again(t, alice, signed)), with(signAgain(t, alice, signed, 11)),
		limited(t, r, alice, first, 900), limited(t, r, alice, with(again(t, alice, signed)), 901),
		underMandate(t, bob, mandate, doc, sign), underMandate(t, bob, mandate, doc, again),
		underMandate(t, bob, "m-1", doc, sign), underMandate(t, alice, mandate, doc, sign),
		limited(t, r, bob, underMandate(t, bob, mandate, doc, sign), 900), limited(t, r, bob, underMandate(t, bob, mandate, doc, again), 901))
	for _, change := range []func(*intents.IntentDoc){
		func(d *intents.IntentDoc) { d.Deadline.Height++ },
		func(d *intents.IntentDoc) { d.Deadline = pledgeway.Deadline{UnixTime: 1_800_100_000} },
		func(d *intents.IntentDoc) { d.Nonce += "x" },
		func(d *intents.IntentDoc) { d.Quantity = d.Quantity.AddRaw(1) },
		func(d *intents.IntentDoc) {
			o, err := market.DecodeOrder(*d)
			require.NoError(t, err)
			o.Price++
			d.Payload, err = o.Marshal()
			require.NoError(t, err)
		},
		func(d *intents.IntentDoc) { d.NotBeforeUnixTime = 1_700_000_000 },
		func(d *intents.IntentDoc) { d.NotBeforeUnixTime = 1_900_000_000 },
		func(d *intents.IntentDoc) { d.Executors = []string{relays[0].Addr} },
		func(d *intents.IntentDoc) { d.Executors = []string{nobody.Addr} },
		func(d *intents.IntentDoc) { d.SchemaHash = pledgeway.Hash([]byte("x")) },
		func(d *intents.IntentDoc) { d.TypeVersion++ },
		func(d *intents.IntentDoc) { d.Denom = luna },
	} {
		other := doc
		change(&other)
		good = append(good, signOrder(t, alice, other), underMandate(t, bob, mandate, other, sign))
	}
	return good, append(misshapen(first), with(otherHalf(decodeRequest(t, first).Place.Signature)))
}

// misshapen is one request in other encodings of the same fields.
func misshapen(raw []byte) [][]byte {
	return [][]byte{append(slices.Clone(raw), unknown...), append(slices.Clone(raw), raw...), append(slices.Clone(raw), 0)}
}

// cancelsLike is all that alice can sign for one cancel.
func cancelsLike(t *testing.T, r entry.Rules, first []byte) (good, bad [][]byte) {
	version := func(sign func(testing.TB, wallet, []byte) []byte, change func(*txtypes.TxBody, *txtypes.AuthInfo), more, moreAuth []byte) []byte {
		q := decodeRequest(t, first)
		var tx txtypes.TxRaw
		require.NoError(t, tx.Unmarshal(q.Cancel.Tx))
		var body txtypes.TxBody
		var auth txtypes.AuthInfo
		require.NoError(t, body.Unmarshal(tx.BodyBytes))
		require.NoError(t, auth.Unmarshal(tx.AuthInfoBytes))
		if change != nil {
			change(&body, &auth)
		}
		var err error
		tx.BodyBytes, err = body.Marshal()
		require.NoError(t, err)
		tx.BodyBytes = append(tx.BodyBytes, more...)
		tx.AuthInfoBytes, err = auth.Marshal()
		require.NoError(t, err)
		tx.AuthInfoBytes = append(tx.AuthInfoBytes, moreAuth...)
		b, err := (&txtypes.SignDoc{BodyBytes: tx.BodyBytes, AuthInfoBytes: tx.AuthInfoBytes, ChainId: chainID, AccountNumber: q.Cancel.AccountNumber}).Marshal()
		require.NoError(t, err)
		tx.Signatures = [][]byte{sign(t, alice, b)}
		q.Cancel.Tx, err = tx.Marshal()
		require.NoError(t, err)
		return encodeRequest(t, q)
	}
	stamp := time.Unix(1_900_000_000, 0).UTC()
	good = append(good, first, version(again, nil, nil, nil), version(func(t testing.TB, w wallet, b []byte) []byte { return signAgain(t, w, b, 11) }, nil, nil, nil),
		limited(t, r, alice, first, 900), limited(t, r, alice, version(again, nil, nil, nil), 901),
		// A decoder that skips it finds the same message.
		version(sign, nil, unknown, nil),
		version(sign, func(b *txtypes.TxBody, _ *txtypes.AuthInfo) { b.Memo = "m" }, nil, nil),
		version(again, func(b *txtypes.TxBody, _ *txtypes.AuthInfo) { b.Memo = "m" }, nil, nil),
		version(sign, func(b *txtypes.TxBody, _ *txtypes.AuthInfo) { b.TimeoutHeight++ }, nil, nil),
		version(sign, func(b *txtypes.TxBody, _ *txtypes.AuthInfo) { b.TimeoutTimestamp = &stamp }, nil, nil),
		version(sign, func(_ *txtypes.TxBody, a *txtypes.AuthInfo) { a.Fee.GasLimit++ }, nil, nil),
		version(sign, func(_ *txtypes.TxBody, a *txtypes.AuthInfo) { a.SignerInfos[0].Sequence++ }, nil, nil),
		version(sign, func(_ *txtypes.TxBody, a *txtypes.AuthInfo) { a.Fee.Amount = a.Fee.Amount.Add(a.Fee.Amount[0]) }, nil, nil),
		version(sign, func(_ *txtypes.TxBody, a *txtypes.AuthInfo) { a.Fee.Payer = alice.Addr }, nil, nil),
		version(sign, func(_ *txtypes.TxBody, a *txtypes.AuthInfo) { a.Fee.Granter = bob.Addr }, nil, nil),
		version(sign, nil, nil, unknown),
		// The memo twice, of which a decoder takes the last one.
		version(sign, func(b *txtypes.TxBody, _ *txtypes.AuthInfo) { b.Memo = "a" }, []byte{0x12, 0x01, 'b'}, nil))
	half, number := decodeRequest(t, first), decodeRequest(t, first)
	var tx txtypes.TxRaw
	require.NoError(t, tx.Unmarshal(half.Cancel.Tx))
	tx.Signatures[0] = otherHalf(tx.Signatures[0])
	var err error
	half.Cancel.Tx, err = tx.Marshal()
	require.NoError(t, err)
	number.Cancel.AccountNumber++
	odd := decodeRequest(t, first)
	odd.Cancel.Tx = append(slices.Clone(odd.Cancel.Tx), unknown...)
	return good, append(misshapen(first), encodeRequest(t, half), encodeRequest(t, number), encodeRequest(t, odd))
}

// settlementsLike is all that the matcher can sign for one settlement.
func settlementsLike(t *testing.T, r entry.Rules, first []byte) (good, bad [][]byte) {
	version := func(sign func(testing.TB, wallet, []byte) []byte, change func(*entry.SettleTerms)) []byte {
		q := decodeRequest(t, first)
		change(&q.Settle.Terms)
		b, err := q.Settle.Terms.SigningBytes()
		require.NoError(t, err)
		q.Settle.Signature = sign(t, matcher, b)
		return encodeRequest(t, q)
	}
	same := func(*entry.SettleTerms) {}
	other := func(e *entry.SettleTerms) { e.Id += "x" }
	good = append(good, first, version(again, same), version(sign, other), version(again, other),
		limited(t, r, matcher, first, 900), limited(t, r, matcher, version(again, same), 901),
		version(sign, func(e *entry.SettleTerms) { e.Deadline.Height++ }),
		version(sign, func(e *entry.SettleTerms) { e.Deadline = pledgeway.Deadline{UnixTime: 1_800_100_000} }))
	half := decodeRequest(t, first)
	half.Settle.Signature = otherHalf(half.Settle.Signature)
	return good, append(misshapen(first), encodeRequest(t, half))
}

// settlementsBetween are settlements that mix a batch's and a trade's.
func settlementsBetween(t *testing.T, batch, trade []byte) (out [][]byte) {
	a, b := decodeRequest(t, batch).Settle.Terms, decodeRequest(t, trade).Settle.Terms
	one, two, three, four := a, b, a, b
	one.Number, one.Digest, one.QuoteId, one.AcceptId = 0, nil, b.QuoteId, b.AcceptId
	two.Number, two.Digest, two.QuoteId, two.AcceptId = a.Number, a.Digest, "", ""
	three.Number, three.Id = a.Number+1, "s-9"
	four.QuoteId, four.AcceptId, four.Id = b.AcceptId, b.QuoteId, "t-9"
	for _, terms := range []entry.SettleTerms{one, two, three, four} {
		out = append(out, signSettle(t, matcher, terms))
	}
	return out
}

func provedKinds(found []finding) (out []string) {
	for _, f := range found {
		if f.Proof {
			out = append(out, f.Kind)
		}
	}
	return out
}

// TestNoVersionOfARequestIsProof sends all versions of an order, a cancel, a
// batch's settlement and a trade's that their signers can make, in any order and
// twice. Then it shows each of them with every receipt that the gateway gave for
// any. A client can make each of these differences alone, so none is proof. What
// the gateway itself does wrong is proved with the same requests.
func TestNoVersionOfARequestIsProof(t *testing.T) {
	seeds := int64(4)
	if testing.Short() {
		seeds = 1
	}
	for seed := range seeds {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			random := rand.New(rand.NewSource(seed))
			c := newChain(t)
			g := newOperated(c, "gateway-a", relays[:2])
			mandate := c.lend()
			book := c.orders(order{who: alice, side: 1, lots: 5, price: 20}, order{who: bob, side: 2, lots: 5, price: 20}, order{who: alice, side: 1, lots: 1, price: 10},
				order{who: alice, side: 1, lots: 1, price: 9, until: 500})
			quote, accept := c.quote()
			g.start()
			before := append(book[:3:3], quote, accept)
			for _, raw := range before {
				g.accept(raw)
			}
			g.blocksTo(c, "accepted", 20, before...)

			// The chain wants the mandate in the nonce.
			doc := decodeRequest(t, book[3]).Place.Doc
			doc.Nonce = agents.NoncePrefix(mandate) + "1"
			trade := signSettle(t, matcher, entry.SettleTerms{
				Version: entry.SettleVersion, ChainId: chainID, Market: venue, Signer: matcher.Addr, Id: "t-1", Deadline: pledgeway.Deadline{Height: 500},
				QuoteId: digestOf(t, g.rules(), quote), AcceptId: digestOf(t, g.rules(), accept),
			})
			var kinds [4][][]byte
			var bad [4][][]byte
			kinds[0], bad[0] = ordersLike(t, g.rules(), mandate, signOrder(t, alice, doc))
			kinds[1], bad[1] = cancelsLike(t, g.rules(), c.cancel(alice, digestOf(t, g.rules(), book[2]), 0, 500))
			kinds[2], bad[2] = settlementsLike(t, g.rules(), c.settle(matcher, "s-1", 500))
			kinds[3], bad[3] = settlementsLike(t, g.rules(), trade)
			kinds[3] = append(kinds[3], settlementsBetween(t, kinds[2][0], trade)...)
			all := slices.Concat(kinds[:]...)
			for _, raw := range slices.Concat(bad[:]...) {
				code, _, err := g.submit(raw)
				require.NoError(t, err)
				require.Equal(t, 422, code)
				_, err = g.rules().Check(raw)
				require.Error(t, err)
			}

			var receipts, taken [][]byte
			keep := func(a answer) {
				for _, r := range a.Receipts {
					if !slices.ContainsFunc(receipts, func(b []byte) bool { return bytes.Equal(b, r.Bytes) }) {
						receipts = append(receipts, r.Bytes)
					}
				}
			}
			look := func() {
				for _, raw := range taken {
					keep(g.status(raw))
				}
			}
			round := append(slices.Clone(all), all...)
			random.Shuffle(len(round), func(i, j int) { round[i], round[j] = round[j], round[i] })
			codes := map[int]int{}
			for _, raw := range round {
				code, a, err := g.submit(raw)
				require.NoError(t, err)
				codes[code]++
				if code/100 == 2 {
					keep(a)
					taken = append(taken, raw)
				}
				// With few blocks the gateway has many versions at a time.
				if random.Intn([]int{6, 12, 30, 90}[seed%4]) == 0 {
					c.block()
					time.Sleep(60 * time.Millisecond)
					look()
				}
			}
			for range 15 {
				c.block()
				time.Sleep(60 * time.Millisecond)
			}
			look()

			published := logOf("http://" + g.listen)
			var together []kept
			for _, raw := range all {
				together = append(together, kept{Request: raw, Receipts: receipts})
			}
			require.Empty(t, provedKinds(g.auditOf(together, published)))
			for _, r := range receipts {
				var cases []kept
				for _, raw := range all {
					cases = append(cases, kept{Request: raw, Receipts: [][]byte{r}})
				}
				for _, f := range g.auditOf(cases, published) {
					require.False(t, f.Proof, "%v", f)
				}
			}
			ended := map[string]int{}
			for _, raw := range taken {
				ended[g.status(raw).Queue+" "+g.status(raw).Status]++
			}
			t.Logf("%d versions, answers %v, %d receipts, ends %v", len(all), codes, len(receipts), ended)

			// The gateway sends something else, or takes its word back.
			altered, tx := c.commit(relays[2], placed(t, g, signOrder(t, bob, decodeRequest(t, book[1]).Place.Doc)))
			for i, name := range []string{"order", "cancel", "settlement", "trade"} {
				own := map[string]int{}
				for _, r := range receipts {
					first := decodeReceipt(t, r).Receipt
					if first.Received == nil {
						continue
					}
					for _, raw := range kinds[i] {
						q, err := g.rules().Check(raw)
						require.NoError(t, err)
						if q.Matches(first) != nil {
							continue
						}
						show := func(more ...[]byte) []string {
							return provedKinds(g.auditOf([]kept{{Request: raw, Receipts: append([][]byte{r}, more...)}}, published))
						}
						own[name]++
						for _, state := range []entry.State{entry.State_STATE_REFUSED, ends[q.Kind]} {
							if found := show(g.says(r, outcomeOf(state, altered, tx))); command(q) {
								// The outcome of a command is in the topic.
								require.NotContains(t, found, foundFalse)
							} else {
								require.Contains(t, found, foundFalse, name)
							}
						}
						promise := func(change func(*entry.Promise)) []byte {
							says := first
							received, p := *first.Received, *first.Received.Promise
							change(&p)
							received.Promise, says.Received = &p, &received
							s, err := (entry.Signer{Private: receiptKey(g.name), Gateway: g.name}).Receipt(says)
							require.NoError(t, err)
							return encodeReceipt(t, s)
						}
						require.Contains(t, show(promise(func(p *entry.Promise) { p.ByHeight++ })), foundConflict, name)
						require.Contains(t, show(promise(func(p *entry.Promise) { p.ByHeight = p.Height - 1 })), foundMalformed, name)
					}
				}
				require.NotZero(t, own[name], name)
			}
		})
	}
}

func encodeReceipt(t testing.TB, r entry.SignedReceipt) []byte {
	b, err := r.Marshal()
	require.NoError(t, err)
	return b
}

// TestCancelWithAnotherSignature has a gateway that names the transaction with
// the client's other signature. The client could have sent that one itself.
func TestCancelWithAnotherSignature(t *testing.T) {
	c := newChain(t)
	g := newOperated(c, "gateway-a", relays)
	g.start()
	resting := c.orders(order{who: alice, side: 1, lots: 1, price: 10})[0]
	g.accept(resting)
	g.blocksTo(c, "accepted", 20, resting)
	versions, _ := cancelsLike(t, g.rules(), c.cancel(alice, digestOf(t, g.rules(), resting), 0, 500))
	one, two, memo := versions[0], versions[1], versions[6]
	first := map[string][]byte{}
	for _, raw := range [][]byte{one, two, memo} {
		first[string(raw)] = g.accept(raw).Receipts[0].Bytes
	}
	g.blocksTo(c, "cancelled", 20, one)
	// Each has its own end, and none stays in the queue.
	g.blocksTo(c, "refused", 60, two, memo)
	require.Empty(t, provedKinds(g.audit(one, two, memo)))
	for _, l := range g.load().Queues {
		require.Zero(t, l.Depth, l.Queue)
	}
	hash := hashOf(decodeRequest(t, one).Cancel.Tx)
	tx, err := c.node().find(context.Background(), hash)
	require.NoError(t, err)
	says := func(raw []byte) []string {
		r := first[string(raw)]
		found := g.auditOf([]kept{{Request: raw, Receipts: [][]byte{r, g.says(r, outcomeOf(entry.State_STATE_CANCELLED, hash, tx))}}}, logOf("http://"+g.listen))
		require.Contains(t, kinds(found), foundFalse)
		return provedKinds(found)
	}
	require.NotContains(t, says(two), foundFalse)
	require.Contains(t, says(memo), foundFalse)
}

// TestOldFileIsRefused opens files that another version of the program wrote.
func TestOldFileIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.db")
	open := func() error {
		s, err := openStore(path, entry.Signer{Private: receiptKey("gateway-a"), Gateway: "gateway-a"}, chainID, venue, "log")
		if err == nil {
			err = s.close()
		}
		return err
	}
	require.NoError(t, open())
	require.NoError(t, open())
	for _, format := range []string{"", "1", "3"} {
		db, err := bolt.Open(path, 0o600, nil)
		require.NoError(t, err)
		require.NoError(t, db.Update(func(tx *bolt.Tx) error {
			if format == "" {
				return tx.Bucket(bucketMeta).Delete([]byte("format"))
			}
			return tx.Bucket(bucketMeta).Put([]byte("format"), []byte(format))
		}))
		require.NoError(t, db.Close())
		require.ErrorContains(t, open(), "another version of this program")
		// It stays as it was.
		require.ErrorContains(t, open(), "another version of this program")
	}
}
