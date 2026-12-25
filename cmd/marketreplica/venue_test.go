package main

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	topicskeeper "github.com/terra-money/core/v2/x/topics/keeper"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

const (
	chainID   = "pledge-test"
	marketID  = "spot/luna-usdc"
	topicID   = "spot/results"
	startTime = int64(1_800_000_000)
)

var operator = sdk.AccAddress(pledgeway.Hash([]byte("operator"))[:20])

type namespaces struct{ expected.Policy }

func (namespaces) NamespaceOwner(sdk.Context, string) (sdk.AccAddress, error) { return operator, nil }

// simulatedVenue is a public order book that publishes on a real x/topics
// keeper. No venue does so yet.
type simulatedVenue struct {
	*require.Assertions
	mu     sync.Mutex
	ctx    sdk.Context
	k      *topicskeeper.Keeper
	msg    topics.MsgServer
	query  topics.QueryServer
	open   []feed.Order // in priority order
	fills  []feed.Traded
	times  []int64
	orders uint64
	events uint64
	// all is every entry, as an archive has them.
	all []topics.Entry
}

func newVenue(t *testing.T) *simulatedVenue {
	key := storetypes.NewKVStoreKey(topics.StoreKey)
	registry := codectypes.NewInterfaceRegistry()
	topics.RegisterInterfaces(registry)
	k := topicskeeper.NewKeeper(codec.NewProtoCodec(registry), runtime.NewKVStoreService(key), namespaces{}, "gov")
	v := &simulatedVenue{Assertions: require.New(t), k: k, msg: topicskeeper.NewMsgServerImpl(k), query: topicskeeper.NewQueryServerImpl(k),
		ctx: testutil.DefaultContext(key, storetypes.NewTransientStoreKey("t")).WithChainID(chainID).WithBlockHeight(1).WithBlockTime(time.Unix(startTime, 0)).WithTxBytes([]byte("tx"))}
	v.NoError(k.InitGenesis(v.ctx, *topics.DefaultGenesis()))
	_, err := v.msg.CreateTopic(v.ctx, &topics.MsgCreateTopic{Owner: operator.String(), Topic: topics.Topic{
		Id: topicID, Visibility: topics.Visibility_VISIBILITY_PUBLIC, Publishers: []string{operator.String()}, Schemas: []string{feed.EventSchema, "other/1"}, Archive: "archive.example"}})
	v.NoError(err)
	return v
}

// publish commits an event. The caller holds the lock.
func (v *simulatedVenue) publish(change any) {
	e := feed.Event{ChainId: chainID, Market: marketID}
	switch c := change.(type) {
	case feed.Placed:
		e.Change = &feed.Event_Placed{Placed: &c}
	case feed.Traded:
		e.Change = &feed.Event_Traded{Traded: &c}
	case feed.Closed:
		e.Change = &feed.Event_Closed{Closed: &c}
	case feed.Anchor:
		e.Change = &feed.Event_Anchor{Anchor: &c}
	}
	b, err := e.Marshal()
	v.NoError(err)
	v.commit(feed.EventSchema, b)
}

func (v *simulatedVenue) commit(schema string, payload []byte) {
	v.events++
	res, err := v.msg.PublishEvent(v.ctx, &topics.MsgPublishEvent{Publisher: operator.String(), OperationId: fmt.Sprint("op-", v.events), Topic: topicID, Schema: schema, Payload: payload})
	v.NoError(err)
	got, err := v.query.Entries(v.ctx, &topics.QueryEntriesRequest{Topic: topicID, After: res.Sequence - 1, Limit: 1})
	v.NoError(err)
	v.all = append(v.all, got.Entries...)
}

// block ends a block, which prunes, and starts the next one.
func (v *simulatedVenue) block(seconds int64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.NoError(v.k.EndBlocker(v.ctx))
	v.ctx = v.ctx.WithBlockHeight(v.ctx.BlockHeight() + 1).WithBlockTime(v.ctx.BlockTime().Add(time.Duration(seconds) * time.Second))
}

func (v *simulatedVenue) place(side feed.Side, price, quantity uint64) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.orders++
	o := feed.Order{OrderId: fmt.Sprint("order-", v.orders), Side: side, Price: price, Quantity: quantity, Remaining: quantity, Priority: v.orders}
	v.open = append(v.open, o)
	v.publish(feed.Placed{OrderId: o.OrderId, Side: side, Price: price, Quantity: quantity, Priority: o.Priority})
	return o.OrderId
}

func (v *simulatedVenue) find(id string) int {
	for i, o := range v.open {
		if o.OrderId == id {
			return i
		}
	}
	v.Fail("no such order", id)
	return -1
}

func (v *simulatedVenue) trade(buy, sell string, price, quantity uint64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	t := feed.Traded{FillId: fmt.Sprint("fill-", len(v.fills)+1), BuyOrderId: buy, SellOrderId: sell, Price: price, Quantity: quantity}
	for id, remaining := range map[string]*uint64{buy: &t.BuyRemaining, sell: &t.SellRemaining} {
		i := v.find(id)
		v.open[i].Remaining -= quantity
		*remaining = v.open[i].Remaining
		if *remaining == 0 {
			v.open = append(v.open[:i:i], v.open[i+1:]...)
		}
	}
	v.fills, v.times = append(v.fills, t), append(v.times, v.ctx.BlockTime().Unix())
	v.publish(t)
}

func (v *simulatedVenue) cancel(id string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	i := v.find(id)
	remaining := v.open[i].Remaining
	v.open = append(v.open[:i:i], v.open[i+1:]...)
	v.publish(feed.Closed{OrderId: id, Outcome: feed.Outcome_OUTCOME_CANCELLED, Remaining: remaining})
}

func (v *simulatedVenue) book() feed.Book {
	return feed.Book{ChainId: chainID, Market: marketID, Orders: append([]feed.Order(nil), v.open...)}
}

func (v *simulatedVenue) anchor() {
	v.mu.Lock()
	defer v.mu.Unlock()
	digest, err := v.book().Digest()
	v.NoError(err)
	v.publish(feed.Anchor{Digest: digest})
}

func (v *simulatedVenue) head() uint64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return uint64(len(v.all))
}

// node serves the venue's topic as one provider, which can go away.
type node struct {
	topics.UnimplementedQueryServer
	v       *simulatedVenue
	down    atomic.Bool
	archive bool
	// alter changes what this provider says.
	alter   func(*topics.Entry)
	address string
}

func (n *node) Topic(_ context.Context, req *topics.QueryTopicRequest) (*topics.QueryTopicResponse, error) {
	if n.down.Load() {
		return nil, errors.New("down")
	}
	n.v.mu.Lock()
	defer n.v.mu.Unlock()
	return n.v.query.Topic(n.v.ctx, req)
}

func (n *node) Entries(_ context.Context, req *topics.QueryEntriesRequest) (*topics.QueryEntriesResponse, error) {
	if n.down.Load() {
		return nil, errors.New("down")
	}
	n.v.mu.Lock()
	defer n.v.mu.Unlock()
	if n.archive {
		from := min(int(req.After), len(n.v.all))
		return &topics.QueryEntriesResponse{Entries: n.v.all[from:min(from+int(req.Limit), len(n.v.all))]}, nil
	}
	res, err := n.v.query.Entries(n.v.ctx, req)
	if err == nil && n.alter != nil {
		for i := range res.Entries {
			n.alter(&res.Entries[i])
		}
	}
	return res, err
}

func serve(t *testing.T, register func(*grpc.Server)) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := grpc.NewServer()
	register(s)
	go s.Serve(l)
	t.Cleanup(s.Stop)
	return l.Addr().String()
}

func (v *simulatedVenue) node(t *testing.T) *node {
	n := &node{v: v}
	n.address = serve(t, func(s *grpc.Server) { topics.RegisterQueryServer(s, n) })
	return n
}

// simulatedSequencer certifies batches with the keys of four members.
type simulatedSequencer struct {
	mu      sync.Mutex
	t       *testing.T
	keys    []ed25519.PrivateKey
	batches []feed.Batch
	address string
	file    string
}

func newSequencer(t *testing.T) *simulatedSequencer {
	s := &simulatedSequencer{t: t}
	epoch := feed.Epoch{Epoch: 1, FirstBatch: 1, Quorum: 3}
	for i := range 4 {
		key := ed25519.NewKeyFromSeed(pledgeway.Hash([]byte{byte(i)}))
		s.keys = append(s.keys, key)
		epoch.Keys = append(epoch.Keys, hex.EncodeToString(key.Public().(ed25519.PublicKey)))
	}
	b, err := json.Marshal(feed.Committee{epoch})
	require.NoError(t, err)
	s.file = filepath.Join(t.TempDir(), "committee.json")
	require.NoError(t, os.WriteFile(s.file, b, 0o600))
	s.address = serve(t, func(g *grpc.Server) { feed.RegisterSequencingServer(g, s) })
	return s
}

func (s *simulatedSequencer) Batches(_ context.Context, req *feed.BatchesRequest) (*feed.BatchesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	from := min(int(req.After), len(s.batches))
	return &feed.BatchesResponse{Batches: s.batches[from:], Latest: uint64(len(s.batches))}, nil
}

// certify orders requests, with the votes of some members.
func (s *simulatedSequencer) certify(votes int, change func(*feed.Checkpoint), requests ...feed.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := feed.Checkpoint{ChainId: chainID, Market: marketID, Epoch: 1, Batch: uint64(len(s.batches)) + 1, First: 1}
	if len(s.batches) > 0 {
		last := s.batches[len(s.batches)-1].Checkpoint
		digest, err := last.Digest()
		require.NoError(s.t, err)
		c.First, c.Previous = last.Last+1, digest
	}
	c.Last = c.First + uint64(len(requests)) - 1
	b := feed.Batch{}
	for _, r := range requests {
		r.ChainId, r.Market = chainID, marketID
		raw, err := r.Marshal()
		require.NoError(s.t, err)
		b.Requests = append(b.Requests, raw)
	}
	c.Root = feed.Root(c.First, b.Requests)
	if change != nil {
		change(&c)
	}
	signed, err := c.SigningBytes()
	require.NoError(s.t, err)
	for _, key := range s.keys[:votes] {
		b.Signatures = append(b.Signatures, feed.Signature{PublicKey: key.Public().(ed25519.PublicKey), Signature: ed25519.Sign(key, signed)})
	}
	b.Checkpoint = c
	s.batches = append(s.batches, b)
}
