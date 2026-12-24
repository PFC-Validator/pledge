package replica_test

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	"github.com/terra-money/core/v2/cmd/ordersequencer/replica"
	"github.com/terra-money/core/v2/cmd/ordersequencer/replicatest"
	intents "github.com/terra-money/core/v2/x/intents/types"
	market "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

const (
	chainID   = "Pledgeway-1"
	venue     = "desk/spot"
	orderType = "desk/order"
)

var trader = secp256k1.GenPrivKeyFromSecret([]byte("trader"))

func order(t testing.TB, n int) []byte {
	who := sdk.AccAddress(trader.PubKey().Address()).String()
	payload, err := (&market.OrderPayload{Market: venue, Side: market.Side_SIDE_BUY, Lots: 1, Price: uint64(n + 1), Beneficiary: who, Vault: "v", Reservation: "r"}).Marshal()
	require.NoError(t, err)
	doc := intents.IntentDoc{
		ChainId: chainID, Type: orderType, TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte("s")), Principal: who, Nonce: fmt.Sprintf("n-%d", n),
		Deadline: pledgeway.Deadline{Height: 1_000}, Denom: "uusd", Quantity: sdkmath.NewInt(1), Payload: payload,
	}
	signed, _, err := doc.SigningBytes()
	require.NoError(t, err)
	signature, err := trader.Sign(signed)
	require.NoError(t, err)
	raw, err := (&entry.Request{Place: &entry.Place{Doc: doc, PublicKey: trader.PubKey().Bytes(), Signature: signature}}).Marshal()
	require.NoError(t, err)
	return raw
}

func orders(t testing.TB, from, to int) (out [][]byte) {
	for i := from; i < to; i++ {
		out = append(out, order(t, i))
	}
	return out
}

func rules(c *replicatest.Committee) entry.Rules {
	return entry.Rules{ChainID: chainID, Market: venue, Orders: []string{orderType}, Certified: true, MaxBytes: c.Network.MaxBytes}
}

// submit offers orders to a member until it takes them.
func submit(t testing.TB, c *replicatest.Committee, member int, raws ...[]byte) {
	t.Helper()
	to, _ := c.Clients(member)
	for _, raw := range raws {
		require.Eventually(t, func() bool {
			_, err := to.Submit(context.Background(), &entry.SubmitRequest{Request: raw})
			return err == nil
		}, 30*time.Second, 50*time.Millisecond)
	}
}

// history verifies all that a member certified, as a stranger would.
func history(t testing.TB, c *replicatest.Committee, member int) (at feed.Position, digests []string) {
	t.Helper()
	at = start(t, c)
	for _, b := range c.Certified(member) {
		next, _, err := c.Registered.Verify(chainID, venue, at, b)
		require.NoError(t, err)
		at = next
		for _, r := range b.Requests {
			_, q, err := rules(c).FromSequence(r)
			require.NoError(t, err)
			digests = append(digests, q.DigestHex())
		}
	}
	return at, digests
}

func start(t testing.TB, c *replicatest.Committee) feed.Position {
	d, err := hex.DecodeString(c.Network.Digest)
	require.NoError(t, err)
	return feed.Position{Batch: c.Network.Batch, Last: c.Network.Position, Digest: d}
}

func waitFor(t testing.TB, c *replicatest.Committee, count int, members ...int) {
	t.Helper()
	for _, m := range members {
		require.Eventually(t, func() bool {
			n := 0
			for _, b := range c.Certified(m) {
				n += len(b.Requests)
			}
			return n >= count
		}, 90*time.Second, 100*time.Millisecond, "member %d", m)
	}
}

// same requires one history at all members, which has each order once.
func same(t testing.TB, c *replicatest.Committee, want [][]byte, members ...int) {
	t.Helper()
	at, digests := history(t, c, members[0])
	set := map[string]bool{}
	for _, d := range digests {
		require.False(t, set[d], "an order has two positions")
		set[d] = true
	}
	for _, raw := range want {
		q, err := rules(c).Check(raw)
		require.NoError(t, err)
		require.True(t, set[q.DigestHex()])
	}
	require.Len(t, digests, len(want))
	for _, m := range members[1:] {
		other, again := history(t, c, m)
		require.Equal(t, at, other, "member %d", m)
		require.Equal(t, digests, again)
	}
}

// TestOneMemberOffline is the first case of TP6. The other three go on, and
// the fourth catches up later.
func TestOneMemberOffline(t *testing.T) {
	c := replicatest.New(t, chainID, venue, []string{orderType}, nil)
	c.Start(0, 1, 2)
	all := orders(t, 0, 24)
	submit(t, c, 0, all[:8]...)
	submit(t, c, 1, all[4:16]...)
	waitFor(t, c, 16, 0, 1, 2)
	same(t, c, all[:16], 0, 1, 2)
	c.Start(3)
	submit(t, c, 3, all[16:]...)
	waitFor(t, c, 24, 0, 1, 2, 3)
	same(t, c, all, 0, 1, 2, 3)

	// A restart of everyone keeps the history and goes on from it.
	before, _ := history(t, c, 0)
	c.Stop(0, 1, 2, 3)
	c.Start(0, 1, 2, 3)
	more := orders(t, 24, 27)
	submit(t, c, 2, append(more, all[0])...)
	waitFor(t, c, 27, 0, 3)
	after, _ := history(t, c, 0)
	require.Greater(t, after.Batch, before.Batch)
	same(t, c, append(all, more...), 0, 3)
}

// TestQuorumLossPauses stops two of four. Nothing is certified until one is
// back.
func TestQuorumLossPauses(t *testing.T) {
	c := replicatest.New(t, chainID, venue, []string{orderType}, nil)
	c.Start(0, 1, 2, 3)
	all := orders(t, 0, 6)
	submit(t, c, 0, all[:3]...)
	waitFor(t, c, 3, 0, 1, 2, 3)
	c.Stop(2, 3)
	submit(t, c, 0, all[3:]...)
	time.Sleep(3 * time.Second)
	_, digests := history(t, c, 0)
	require.Len(t, digests, 3)
	c.Start(3)
	waitFor(t, c, 6, 0, 1, 3)
	same(t, c, all, 0, 1, 3)
}

// TestEquivocatingMember runs one member twice with the same keys, so that it
// proposes and votes for two things at the same height.
func TestEquivocatingMember(t *testing.T) {
	c := replicatest.New(t, chainID, venue, []string{orderType}, nil)
	c.Start(0, 1, 2, 3)

	double := c.Options(3)
	double.Home = t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(double.Home, "config"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(double.Home, "data"), 0o700))
	for _, name := range []string{"config/priv_validator_key.json", "config/checkpoint_key"} {
		b, err := os.ReadFile(filepath.Join(c.Homes[3], name))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(double.Home, name), b, 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(double.Home, "data", "priv_validator_state.json"), []byte(`{"height":"0","round":0,"step":0}`), 0o600))
	key, err := replica.LoadKey(double.Home)
	require.NoError(t, err)
	// The twin has a network identity of its own, and signs as the member.
	_, err = p2p.LoadOrGenNodeKey(filepath.Join(double.Home, "config", "node_key.json"))
	require.NoError(t, err)
	double.Peer, double.Service = "127.0.0.1:0", "127.0.0.1:0"
	twin, err := replica.Start(double, key)
	require.NoError(t, err)
	defer twin.Stop()

	require.Eventually(t, func() bool {
		submit(t, c, 0, order(t, 0))
		res, err := twin.Batches(t.Context(), &feed.BatchesRequest{Market: venue, Limit: 1})
		return err == nil && res.Latest > 0
	}, time.Minute, 100*time.Millisecond, "the twin has to take part")

	// Both halves see different orders first, until the others have the proof
	// that the member signed two things.
	said := &lines{}
	log.SetOutput(said)
	defer log.SetOutput(os.Stderr)
	all := orders(t, 0, 1)
	for n := 1; n < 3_000 && !said.has("misbehaved"); n++ {
		raw := order(t, n)
		all = append(all, raw)
		if n%2 == 0 {
			_, err := twin.Submit(t.Context(), &entry.SubmitRequest{Request: raw})
			require.NoError(t, err)
		} else {
			submit(t, c, 3, raw)
		}
		time.Sleep(20 * time.Millisecond)
	}
	require.True(t, said.has("misbehaved"), "the member never signed two things")
	for _, raw := range all {
		submit(t, c, 1, raw)
	}
	waitFor(t, c, len(all), 0, 1, 2)
	same(t, c, all, 0, 1, 2)
	t.Logf("%d orders, and proof of a double signature", len(all))
}

// lines collects a log.
type lines struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lines) has(s string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Contains(l.b.String(), s)
}

// TestDishonestVotesCertifyNothing has votes of one member for another batch,
// with a good key, and too few honest ones.
func TestDishonestVotesCertifyNothing(t *testing.T) {
	c := replicatest.New(t, chainID, venue, []string{orderType}, nil)
	c.Start(0, 1, 2, 3)
	all := orders(t, 0, 3)
	submit(t, c, 1, all...)
	waitFor(t, c, 3, 0)
	good := c.Certified(0)[0]
	at := start(t, c)
	_, _, err := c.Registered.Verify(chainID, venue, at, good)
	require.NoError(t, err)

	few := good
	few.Signatures = good.Signatures[:2]
	_, _, err = c.Registered.Verify(chainID, venue, at, few)
	require.ErrorContains(t, err, "2 of 3")

	// One member signs a batch without the first request.
	liar, err := replica.LoadKey(c.Homes[3])
	require.NoError(t, err)
	forged := good
	forged.Requests = [][]byte{mustSequence(t, c, order(t, 99))}
	forged.Checkpoint.Last = forged.Checkpoint.First
	forged.Checkpoint.Root = feed.Root(forged.Checkpoint.First, forged.Requests)
	b, err := forged.Checkpoint.SigningBytes()
	require.NoError(t, err)
	vote := feed.Signature{PublicKey: liar.Public().(ed25519.PublicKey), Signature: ed25519.Sign(liar, b)}
	forged.Signatures = []feed.Signature{vote, vote, vote, good.Signatures[0], good.Signatures[1]}
	_, _, err = c.Registered.Verify(chainID, venue, at, forged)
	require.ErrorContains(t, err, "1 of 3")

	// The others say so when asked for what they stored.
	to, _ := c.Clients(1)
	_, err = to.Vote(t.Context(), &entry.VoteRequest{Batch: good.Checkpoint.Batch + 50})
	require.Error(t, err)
	_, err = to.Submit(t.Context(), &entry.SubmitRequest{Request: append(all[0][:len(all[0])-1:len(all[0])-1], all[0][len(all[0])-1]^1)})
	require.Error(t, err, "a changed signature")
	res, err := to.Submit(t.Context(), &entry.SubmitRequest{Request: all[0]})
	require.NoError(t, err)
	require.True(t, res.Known)
}

func mustSequence(t testing.TB, c *replicatest.Committee, raw []byte) []byte {
	q, err := rules(c).Check(raw)
	require.NoError(t, err)
	b, err := entry.ToSequence(raw, q)
	require.NoError(t, err)
	return b
}

// TestEpochRotation hands the history to a new committee.
func TestEpochRotation(t *testing.T) {
	first := replicatest.New(t, chainID, venue, []string{orderType}, nil)
	first.Start(0, 1, 2, 3)
	all := orders(t, 0, 8)
	submit(t, first, 0, all[:4]...)
	waitFor(t, first, 4, 0, 1)
	old, _ := history(t, first, 0)
	second := replicatest.New(t, chainID, venue, []string{orderType}, first)
	first.Stop(0, 1, 2, 3)

	// The old members are told, and certify nothing beyond the boundary.
	first.Registered = second.Registered
	first.Start(0, 1, 2)
	to, _ := first.Clients(0)
	require.Eventually(t, func() bool {
		_, err := to.Submit(context.Background(), &entry.SubmitRequest{Request: all[5]})
		return err != nil && len(first.Certified(0)) > 0
	}, 20*time.Second, 100*time.Millisecond)
	require.Error(t, func() error { _, err := to.Submit(t.Context(), &entry.SubmitRequest{Request: all[5]}); return err }())
	first.Stop(0, 1, 2)

	second.Start(0, 1, 2, 3)
	submit(t, second, 1, all[4:]...)
	waitFor(t, second, 4, 0, 1, 2, 3)
	at, digests := history(t, second, 2)
	require.Len(t, digests, 4)
	require.Equal(t, old.Last+4, at.Last)
	b := second.Certified(0)[0]
	require.EqualValues(t, 2, b.Checkpoint.Epoch)
	_, _, err := first.Registered[:1].Verify(chainID, venue, old, b)
	require.Error(t, err, "the old committee does not vouch for the new epoch")
}
