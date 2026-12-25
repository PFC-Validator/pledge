package replica

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"math/rand"
	"path/filepath"
	"testing"

	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmttypes "github.com/cometbft/cometbft/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	intents "github.com/terra-money/core/v2/x/intents/types"
	market "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

func sequencedOrder(t testing.TB, n int) []byte { return orderOf(t, "trader", n) }

func orderOf(t testing.TB, trader string, n int) []byte {
	key := secp256k1.GenPrivKeyFromSecret([]byte(trader))
	who := sdk.AccAddress(key.PubKey().Address()).String()
	payload, err := (&market.OrderPayload{Market: "m", Side: market.Side_SIDE_BUY, Lots: 1, Price: 1, Beneficiary: who, Vault: "v", Reservation: "r"}).Marshal()
	require.NoError(t, err)
	doc := intents.IntentDoc{
		ChainId: "c", Type: "a/o", TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte("s")), Principal: who, Nonce: fmt.Sprint("n-", n),
		Deadline: pledgeway.Deadline{Height: 1_000}, Denom: "uusd", Quantity: sdkmath.NewInt(1), Payload: payload,
	}
	signed, _, err := doc.SigningBytes()
	require.NoError(t, err)
	signature, err := key.Sign(signed)
	require.NoError(t, err)
	raw, err := (&entry.Request{Place: &entry.Place{Doc: doc, PublicKey: key.PubKey().Bytes(), Signature: signature}}).Marshal()
	require.NoError(t, err)
	q, err := (entry.Rules{ChainID: "c", Market: "m", Orders: []string{"a/o"}, MaxBytes: 1 << 15}).Check(raw)
	require.NoError(t, err)
	out, err := entry.ToSequence(raw, q)
	require.NoError(t, err)
	return out
}

// TestLedgers feeds random blocks to members that crash at random between a
// block and its commit. All end with one history, and none takes a proposal
// with an order that is known, repeated or altered.
func TestLedgers(t *testing.T) {
	random := rand.New(rand.NewSource(7))
	checkpoint := ed25519.NewKeyFromSeed(pledgeway.Hash([]byte("k")))
	public := hex.EncodeToString(checkpoint.Public().(ed25519.PublicKey))
	n := Network{ChainID: "c", Market: "m", Epoch: 1, Start: 1, Orders: []string{"a/o"}, MaxBytes: 1 << 15}
	const last = 25
	committee := feed.Committee{{Epoch: 1, FirstBatch: 1, Quorum: 1, Keys: []string{public}}, {Epoch: 2, FirstBatch: last + 1, Quorum: 1, Keys: []string{public}}}
	paths := []string{filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")}
	open := func(i int) *ledger {
		l, err := openLedger(paths[i], n, committee, checkpoint, 5_000)
		require.NoError(t, err)
		return l
	}
	members := []*ledger{open(0), open(1)}
	accepts := func(l *ledger, txs [][]byte) bool {
		res, err := l.ProcessProposal(t.Context(), &abci.RequestProcessProposal{Txs: txs})
		require.NoError(t, err)
		return res.IsAccepted()
	}
	var known [][]byte
	next := 0
	for height := int64(1); members[0].at.Batch < last; height++ {
		var fresh [][]byte
		for range random.Intn(5) {
			fresh = append(fresh, sequencedOrder(t, next))
			next++
		}
		offered := append([][]byte{}, fresh...)
		if len(known) > 0 {
			offered = append(offered, known[random.Intn(len(known))])
		}
		if len(fresh) > 0 {
			altered := append([]byte{}, fresh[0]...)
			altered[random.Intn(len(altered))] ^= 1
			offered = append(offered, fresh[0], altered)
			for _, bad := range [][]byte{fresh[0], altered} {
				require.False(t, accepts(members[1], append(fresh[:len(fresh):len(fresh)], bad)))
			}
		}
		if len(known) > 0 {
			require.False(t, accepts(members[1], append(fresh[:len(fresh):len(fresh)], known[0])))
		}
		block, err := members[0].PrepareProposal(t.Context(), &abci.RequestPrepareProposal{Txs: offered})
		require.NoError(t, err)
		require.Equal(t, len(fresh), len(block.Txs))
		var hashes [][]byte
		for i := range members {
			require.True(t, accepts(members[i], block.Txs))
			finalize := func() []byte {
				res, err := members[i].FinalizeBlock(t.Context(), &abci.RequestFinalizeBlock{Height: height, Txs: block.Txs})
				require.NoError(t, err)
				return res.AppHash
			}
			hash := finalize()
			if random.Intn(3) == 0 {
				require.NoError(t, members[i].db.Close())
				members[i] = open(i)
				info, err := members[i].Info(t.Context(), nil)
				require.NoError(t, err)
				require.Equal(t, height-1, info.LastBlockHeight, "an uncommitted block left something")
				// CometBFT gives it the block again.
				require.Equal(t, hash, finalize())
			}
			_, err := members[i].Commit(t.Context(), nil)
			require.NoError(t, err)
			hashes = append(hashes, hash)
		}
		require.Equal(t, hashes[0], hashes[1])
		known = append(known, block.Txs...)
	}
	require.Equal(t, members[0].at, members[1].at)

	// The epoch is over.
	more := sequencedOrder(t, next)
	require.False(t, accepts(members[0], [][]byte{more}))
	res, err := members[0].CheckTx(t.Context(), &abci.RequestCheckTx{Tx: more})
	require.NoError(t, err)
	require.NotZero(t, res.Code)
	at, position := feed.Position{}, 0
	for i := uint64(1); i <= last; i++ {
		b, err := members[1].batch(i)
		require.NoError(t, err)
		s, err := members[1].sign(b.Checkpoint)
		require.NoError(t, err)
		b.Signatures = []feed.Signature{s}
		at, _, err = committee.Verify("c", "m", at, *b)
		require.NoError(t, err)
		position += len(b.Requests)
	}
	require.Len(t, known, position)

	// Another network's file is not taken over.
	require.NoError(t, members[1].db.Close())
	other := n
	other.Market = "x"
	_, err = openLedger(paths[1], other, committee, checkpoint, 5_000)
	require.ErrorContains(t, err, "another network")
	require.NoError(t, members[0].db.Close())

	// Nor is one that another version of the program wrote.
	for _, format := range []string{"", "1", "3"} {
		db, err := bolt.Open(paths[0], 0o600, nil)
		require.NoError(t, err)
		require.NoError(t, db.Update(func(tx *bolt.Tx) error {
			if format == "" {
				return tx.Bucket(bucketMeta).Delete(keyFormat)
			}
			return tx.Bucket(bucketMeta).Put(keyFormat, []byte(format))
		}))
		require.NoError(t, db.Close())
		for range 2 {
			_, err = openLedger(paths[0], n, committee, checkpoint, 5_000)
			require.ErrorContains(t, err, "another version of this program")
		}
	}
}

// peer is another member as this one calls it.
type peer struct {
	entry.SequencerClient
	down     bool
	refuses  string
	received []string
}

func (p *peer) Submit(_ context.Context, q *entry.SubmitRequest, _ ...grpc.CallOption) (*entry.SubmitResponse, error) {
	if p.down {
		return nil, status.Error(codes.Unavailable, "down")
	}
	if string(q.Request) == p.refuses {
		return nil, status.Error(codes.ResourceExhausted, "full")
	}
	p.received = append(p.received, string(q.Request))
	return &entry.SubmitResponse{}, nil
}

// TestLateOrdersAreSentAgain is for a member that is alone with an order.
func TestLateOrdersAreSentAgain(t *testing.T) {
	rules := entry.Rules{ChainID: "c", Market: "m", Orders: []string{"a/o"}, Certified: true, MaxBytes: 1 << 15}
	var txs cmttypes.Txs
	var raws []string
	for n := range 3 {
		tx := sequencedOrder(t, n)
		raw, _, err := rules.FromSequence(tx)
		require.NoError(t, err)
		txs, raws = append(txs, tx), append(raws, string(raw))
	}
	up, down, full := &peer{}, &peer{down: true}, &peer{refuses: raws[0]}
	r := &Replica{ledger: &ledger{rules: rules}, peers: map[string]entry.SequencerClient{"up": up, "down": down, "full": full}}
	seen := r.resend(t.Context(), txs[:2], nil)
	require.Empty(t, up.received, "CometBFT has just sent them")
	seen = r.resend(t.Context(), txs, seen)
	require.Equal(t, raws[:2], up.received)
	require.Equal(t, raws[1:2], full.received)
	// The first two have a position now. The other member is back.
	down.down = false
	r.resend(t.Context(), txs[2:], seen)
	require.Equal(t, raws, up.received)
	require.Equal(t, raws[2:], down.received)
}

// TestMempoolIsShared lets one signer take what it can. Others still find
// room, and a block gives the room back.
func TestMempoolIsShared(t *testing.T) {
	checkpoint := ed25519.NewKeyFromSeed(pledgeway.Hash([]byte("k")))
	n := Network{ChainID: "c", Market: "m", Epoch: 1, Start: 1, Orders: []string{"a/o"}, MaxBytes: 1 << 15}
	l, err := openLedger(filepath.Join(t.TempDir(), "a"), n, feed.Committee{{Epoch: 1, FirstBatch: 1, Quorum: 1, Keys: []string{hex.EncodeToString(checkpoint.Public().(ed25519.PublicKey))}}}, checkpoint, 20)
	require.NoError(t, err)
	defer l.db.Close()
	take := func(trader string) (taken [][]byte) {
		for i := range 25 {
			raw := orderOf(t, trader, i)
			res, err := l.CheckTx(t.Context(), &abci.RequestCheckTx{Tx: raw})
			require.NoError(t, err)
			if res.Code == 0 {
				taken = append(taken, raw)
			}
		}
		return taken
	}
	greedy := take("greedy")
	require.Len(t, greedy, 10)
	require.NotEmpty(t, take("one"))
	require.NotEmpty(t, take("two"))
	_, err = l.FinalizeBlock(t.Context(), &abci.RequestFinalizeBlock{Height: 1, Txs: greedy})
	require.NoError(t, err)
	_, err = l.Commit(t.Context(), &abci.RequestCommit{})
	require.NoError(t, err)
	require.NotEmpty(t, take("three"))
}
