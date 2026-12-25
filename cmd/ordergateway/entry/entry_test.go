package entry_test

import (
	"crypto/ed25519"
	"encoding/hex"
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	agents "github.com/terra-money/core/v2/x/agents/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	market "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

const (
	chainID = "Pledgeway-1"
	venue   = "desk/spot"
)

var (
	alice = secp256k1.GenPrivKeyFromSecret([]byte("alice"))
	bob   = secp256k1.GenPrivKeyFromSecret([]byte("bob"))
	rules = entry.Rules{ChainID: chainID, Market: venue, Orders: []string{"desk/order"}, MaxBytes: 32 << 10}
)

func address(k *secp256k1.PrivKey) string { return sdk.AccAddress(k.PubKey().Address()).String() }

func order(t testing.TB, k *secp256k1.PrivKey, nonce string, change func(*intents.IntentDoc, *market.OrderPayload)) intents.IntentDoc {
	p := market.OrderPayload{Market: venue, Side: market.Side_SIDE_BUY, Lots: 3, Price: 7, Beneficiary: address(k), Vault: "alice/funds", Reservation: "alice/r"}
	doc := intents.IntentDoc{
		ChainId: chainID, Type: "desk/order", TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte("schema")), Principal: address(k), Nonce: nonce,
		Deadline: pledgeway.Deadline{Height: 100}, Denom: "uusd", Quantity: sdkmath.NewInt(210),
	}
	if change != nil {
		change(&doc, &p)
	}
	b, err := p.Marshal()
	require.NoError(t, err)
	doc.Payload = b
	return doc
}

func sign(t testing.TB, k *secp256k1.PrivKey, b []byte) []byte {
	s, err := k.Sign(b)
	require.NoError(t, err)
	return s
}

func place(t testing.TB, k *secp256k1.PrivKey, doc intents.IntentDoc) []byte {
	signed, _, err := doc.SigningBytes()
	require.NoError(t, err)
	return encode(t, &entry.Request{Place: &entry.Place{Doc: doc, PublicKey: k.PubKey().Bytes(), Signature: sign(t, k, signed)}})
}

func encode(t testing.TB, m interface{ Marshal() ([]byte, error) }) []byte {
	b, err := m.Marshal()
	require.NoError(t, err)
	return b
}

func TestNoBitOfARequestCanChange(t *testing.T) {
	raw := place(t, alice, order(t, alice, "n-1", nil))
	q, err := rules.Check(raw)
	require.NoError(t, err)
	require.Equal(t, address(alice)+"/place/n-1", q.Key())
	require.Equal(t, entry.Queue_QUEUE_REGULAR, q.Queue)
	random := rand.New(rand.NewSource(1))
	for i := range raw {
		changed := append([]byte{}, raw...)
		changed[i] ^= 1 << random.Intn(8)
		_, err := rules.Check(changed)
		require.Error(t, err, "byte %d", i)
	}
	_, err = rules.Check(append(raw, 0))
	require.Error(t, err)
	_, err = rules.Check(raw[:len(raw)-1])
	require.Error(t, err)
}

func TestARequestIsForOneVenue(t *testing.T) {
	for name, change := range map[string]func(*intents.IntentDoc, *market.OrderPayload){
		"chain":  func(d *intents.IntentDoc, _ *market.OrderPayload) { d.ChainId = "other-1" },
		"market": func(_ *intents.IntentDoc, p *market.OrderPayload) { p.Market = "desk/other" },
		"type":   func(d *intents.IntentDoc, _ *market.OrderPayload) { d.Type = "desk/other" },
	} {
		_, err := rules.Check(place(t, alice, order(t, alice, "n", change)))
		require.Error(t, err, name)
	}
	_, err := rules.Check(place(t, bob, order(t, alice, "n", nil)))
	require.ErrorContains(t, err, "without a mandate")
}

// TestLatestIsSigned lets nobody but the signer set, change or move the latest
// block of a request.
func TestLatestIsSigned(t *testing.T) {
	var p, other entry.Request
	require.NoError(t, p.Unmarshal(place(t, alice, order(t, alice, "n-1", nil))))
	require.NoError(t, other.Unmarshal(place(t, alice, order(t, alice, "n-2", nil))))
	q, err := rules.Check(encode(t, &p))
	require.NoError(t, err)
	require.Zero(t, q.Latest)
	terms := entry.LatestTerms{Version: entry.LatestVersion, ChainId: chainID, Market: venue, Digest: q.Digest, Height: 50}
	limit := func(k *secp256k1.PrivKey, terms entry.LatestTerms) *entry.Latest {
		b, err := terms.SigningBytes()
		require.NoError(t, err)
		return &entry.Latest{Height: terms.Height, Signature: sign(t, k, b)}
	}
	p.Latest = limit(alice, terms)
	limited, err := rules.Check(encode(t, &p))
	require.NoError(t, err)
	require.EqualValues(t, 50, limited.Latest)
	require.Equal(t, q.Digest, limited.Digest)

	other.Latest = p.Latest
	_, err = rules.Check(encode(t, &other))
	require.ErrorContains(t, err, "the latest block")
	p.Latest = &entry.Latest{Height: 51, Signature: p.Latest.Signature}
	_, err = rules.Check(encode(t, &p))
	require.ErrorContains(t, err, "the latest block")
	p.Latest = limit(bob, terms)
	_, err = rules.Check(encode(t, &p))
	require.ErrorContains(t, err, "the latest block")
	terms.Height = 0
	p.Latest = limit(alice, terms)
	_, err = rules.Check(encode(t, &p))
	require.Error(t, err)
}

func TestADelegateSignsTheMandate(t *testing.T) {
	doc := order(t, alice, "n", nil)
	signed, err := agents.DelegatedIntent{MandateId: "mandate-1", Doc: doc}.SigningBytes()
	require.NoError(t, err)
	p := entry.Place{Doc: doc, PublicKey: bob.PubKey().Bytes(), Signature: sign(t, bob, signed), MandateId: "mandate-1"}
	q, err := rules.Check(encode(t, &entry.Request{Place: &p}))
	require.NoError(t, err)
	require.Equal(t, address(bob), q.Signer)
	require.Equal(t, pledgeway.Hash(signed), q.SignedDigest)
	require.NotEqual(t, q.Digest, q.SignedDigest)
	p.MandateId = "mandate-2"
	_, err = rules.Check(encode(t, &entry.Request{Place: &p}))
	require.Error(t, err)
	p.MandateId = ""
	_, err = rules.Check(encode(t, &entry.Request{Place: &p}))
	require.Error(t, err)
}

func gateway(name string) (entry.Signer, entry.Key) {
	private := ed25519.NewKeyFromSeed(pledgeway.Hash([]byte(name)))
	public := private.Public().(ed25519.PublicKey)
	return entry.Signer{Private: private, Gateway: "gateway-a"}, entry.Key{ID: entry.KeyID(public), PublicKey: hex.EncodeToString(public)}
}

func TestReceiptsAreTheGateways(t *testing.T) {
	q, err := rules.Check(place(t, alice, order(t, alice, "n-1", nil)))
	require.NoError(t, err)
	old, oldKey := gateway("old")
	now, nowKey := gateway("new")
	oldKey.UntilMs, nowKey.FromMs = 1_000, 900
	set := entry.KeySet{Gateway: "gateway-a", Keys: []entry.Key{oldKey, nowKey}}
	require.NoError(t, set.Validate())
	require.True(t, set.Rotates(1_000) && set.Rotates(900) && !set.Rotates(950))
	receipt := entry.Receipt{ChainId: chainID, Market: venue, Queue: q.Queue, Sequence: 4, Signer: q.Signer, RequestId: q.ID, Digest: q.Digest, SignedDigest: q.SignedDigest, UnixMs: 950, Received: &entry.Received{Entry: pledgeway.Hash([]byte("e"))}}
	for _, s := range []entry.Signer{old, now} {
		signed, err := s.Receipt(receipt)
		require.NoError(t, err)
		require.NoError(t, set.VerifyReceipt(signed))
		require.NoError(t, q.Matches(signed.Receipt))
		raw := encode(t, &signed)
		for i := range raw {
			changed := append([]byte{}, raw...)
			changed[i] ^= 1
			var r entry.SignedReceipt
			if pledgeway.DecodeCanonical(changed, &r) == nil {
				require.Error(t, set.VerifyReceipt(r), "byte %d", i)
			}
		}
	}
	for name, change := range map[string]func(*entry.Receipt){
		"chain":     func(r *entry.Receipt) { r.ChainId = "other-1" },
		"market":    func(r *entry.Receipt) { r.Market = "desk/other" },
		"queue":     func(r *entry.Receipt) { r.Queue = entry.Queue_QUEUE_TRADE },
		"signer":    func(r *entry.Receipt) { r.Signer = address(bob) },
		"request":   func(r *entry.Receipt) { r.RequestId = "n-2" },
		"digest":    func(r *entry.Receipt) { r.Digest = pledgeway.Hash([]byte("d")) },
		"signature": func(r *entry.Receipt) { r.SignedDigest = pledgeway.Hash([]byte("d")) },
	} {
		other := receipt
		change(&other)
		require.Error(t, q.Matches(other), name)
	}
	short := receipt
	short.SignedDigest = nil
	bare, err := now.Receipt(short)
	require.NoError(t, err)
	require.ErrorContains(t, set.VerifyReceipt(bare), "wrong form")
	// Outside their windows the keys say nothing.
	receipt.UnixMs = 1_001
	late, err := old.Receipt(receipt)
	require.NoError(t, err)
	require.Error(t, set.VerifyReceipt(late))
	receipt.UnixMs = 899
	early, err := now.Receipt(receipt)
	require.NoError(t, err)
	require.Error(t, set.VerifyReceipt(early))
	other := set
	other.Gateway = "gateway-b"
	require.Error(t, other.VerifyReceipt(late))
}

func TestContradictions(t *testing.T) {
	base := entry.Receipt{Gateway: "g", ChainId: chainID, Market: venue, Queue: entry.Queue_QUEUE_REGULAR, Sequence: 4, Signer: "a", RequestId: "n", Digest: []byte{1}, Received: &entry.Received{Entry: []byte{2}}}
	require.False(t, entry.Contradicts(base, base))
	for name, change := range map[string]func(*entry.Receipt){
		"two positions for a request": func(r *entry.Receipt) { r.Sequence = 5 },
		"two requests at a position":  func(r *entry.Receipt) { r.Digest = []byte{9} },
		"two mandates at a position":  func(r *entry.Receipt) { r.SignedDigest = []byte{9} },
		"two logs":                    func(r *entry.Receipt) { r.Received = &entry.Received{Entry: []byte{3}} },
	} {
		other := base
		change(&other)
		require.True(t, entry.Contradicts(base, other), name)
		require.True(t, entry.Contradicts(other, base), name)
	}
	other := base
	other.Sequence, other.RequestId = 5, "m"
	require.False(t, entry.Contradicts(base, other))

	// Neither a promise nor a reason to step aside can be told in two ways.
	promise := func(by int64) entry.Receipt {
		r := base
		r.Received = &entry.Received{Entry: []byte{2}, Promise: &entry.Promise{Height: 1, ByHeight: by}}
		return r
	}
	aside := func(why string) entry.Receipt {
		r := base
		r.Received, r.SteppedAside = nil, &entry.SteppedAside{Height: 3, Reason: why}
		return r
	}
	require.False(t, entry.Contradicts(promise(9), promise(9)))
	require.True(t, entry.Contradicts(promise(9), promise(10)))
	require.True(t, entry.Contradicts(promise(9), base))
	require.False(t, entry.Contradicts(aside("a"), aside("a")))
	require.True(t, entry.Contradicts(aside("a"), aside("b")))
	require.False(t, entry.Contradicts(aside("a"), promise(9)))
}

func TestLogHasNoHoles(t *testing.T) {
	var log []entry.LogEntry
	var previous []byte
	for i := range 9 {
		e := entry.LogEntry{Gateway: "g", ChainId: chainID, Market: venue, Queue: entry.Queue_QUEUE_REGULAR, Sequence: uint64(i + 1), Digest: []byte{byte(i)}, Previous: previous}
		log = append(log, e)
		var err error
		previous, err = e.Hash()
		require.NoError(t, err)
	}
	last, err := entry.ReadLog(0, nil, log)
	require.NoError(t, err)
	require.Equal(t, previous, last)
	for i := range log {
		_, err := entry.ReadLog(0, nil, append(append([]entry.LogEntry{}, log[:i]...), log[i+1:]...))
		if i < len(log)-1 {
			require.Error(t, err, "without %d", i)
		}
		changed := append([]entry.LogEntry{}, log...)
		changed[i].Digest = []byte{99}
		end, err := entry.ReadLog(0, nil, changed)
		require.False(t, err == nil && string(end) == string(last), "changed %d", i)
	}
}

func TestSequencedOrders(t *testing.T) {
	raw := place(t, alice, order(t, alice, "n-1", nil))
	q, err := rules.Check(raw)
	require.NoError(t, err)
	b, err := entry.ToSequence(raw, q)
	require.NoError(t, err)
	back, again, err := rules.FromSequence(b)
	require.NoError(t, err)
	require.Equal(t, raw, back)
	require.Equal(t, q.Key(), again.Key())
	// The fields beside the signed order cannot say something else.
	for name, change := range map[string]func(*feed.Request){
		"chain":  func(r *feed.Request) { r.ChainId = "other-1" },
		"market": func(r *feed.Request) { r.Market = "desk/other" },
		"order":  func(r *feed.Request) { r.OrderId = pledgeway.HashHex([]byte("x")) },
		"kind":   func(r *feed.Request) { r.Kind = feed.Request_KIND_CANCEL },
		"signer": func(r *feed.Request) { r.Signature[3] ^= 1 },
	} {
		var r feed.Request
		require.NoError(t, r.Unmarshal(b))
		change(&r)
		_, _, err := rules.FromSequence(encode(t, &r))
		require.Error(t, err, name)
	}
}

func TestInclusionProofs(t *testing.T) {
	var keys []ed25519.PrivateKey
	epoch := feed.Epoch{Epoch: 1, FirstBatch: 1, Quorum: 3}
	for _, name := range []string{"a", "b", "c", "d"} {
		k := ed25519.NewKeyFromSeed(pledgeway.Hash([]byte(name)))
		keys = append(keys, k)
		epoch.Keys = append(epoch.Keys, hex.EncodeToString(k.Public().(ed25519.PublicKey)))
	}
	committee := feed.Committee{epoch}
	for size := 1; size <= 17; size++ {
		b := feed.Batch{Checkpoint: feed.Checkpoint{ChainId: chainID, Market: venue, Epoch: 1, Batch: 1, First: 1, Last: uint64(size)}}
		for i := range size {
			b.Requests = append(b.Requests, []byte{byte(i), 7})
		}
		b.Checkpoint.Root = feed.Root(1, b.Requests)
		signed, err := b.Checkpoint.SigningBytes()
		require.NoError(t, err)
		for _, k := range keys[:3] {
			b.Signatures = append(b.Signatures, feed.Signature{PublicKey: k.Public().(ed25519.PublicKey), Signature: ed25519.Sign(k, signed)})
		}
		for i := range size {
			proof, err := entry.Prove(b, uint64(i+1))
			require.NoError(t, err)
			require.NoError(t, proof.Verify(committee, chainID, venue, b.Requests[i]))
			require.Error(t, proof.Verify(committee, chainID, venue, []byte("other")))
			require.Error(t, proof.Verify(committee, "other-1", venue, b.Requests[i]))
			moved := proof
			moved.Position++
			require.Error(t, moved.Verify(committee, chainID, venue, b.Requests[i]))
			short := proof
			short.Signatures = []feed.Signature{b.Signatures[0], b.Signatures[1], b.Signatures[1]}
			require.ErrorContains(t, short.Verify(committee, chainID, venue, b.Requests[i]), "2 of 3")
			if len(proof.Path) > 0 {
				proof.Path[0].Hash = pledgeway.Hash([]byte("x"))
				require.Error(t, proof.Verify(committee, chainID, venue, b.Requests[i]))
			}
		}
		_, err = entry.Prove(b, uint64(size+1))
		require.Error(t, err)
	}
}
