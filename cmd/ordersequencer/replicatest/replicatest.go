// Package replicatest runs a whole sequencing committee inside a test.
package replicatest

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
	"github.com/terra-money/core/v2/cmd/ordersequencer/replica"
)

// Committee is one epoch of four members with equal votes.
type Committee struct {
	testing.TB
	Network    replica.Network
	Registered feed.Committee
	Homes      []string
	// Check is what the members ask before they take an order.
	Check   func(context.Context, entry.Signed) error
	running []*replica.Replica
}

// Address returns a free address for a server that is started later, perhaps
// more than once. It is below the ports that systems hand out by themselves,
// so no connection takes it meanwhile.
func Address(t testing.TB) string {
	for range 100 {
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", 12_000+rand.IntN(18_000)))
		if err == nil {
			defer l.Close()
			return l.Addr().String()
		}
	}
	require.FailNow(t, "there is no free port")
	return ""
}

// New makes the keys of a committee. A previous one hands over its history.
func New(t testing.TB, chainID, market string, orders []string, previous *Committee) *Committee {
	c := &Committee{TB: t, running: make([]*replica.Replica, 4), Network: replica.Network{
		ChainID: chainID, Market: market, Epoch: 1, Start: 1_700_000_000, Orders: orders, MaxBytes: 32 << 10,
	}}
	if previous != nil {
		last := previous.Certified(0)
		p := last[len(last)-1].Checkpoint
		digest, err := p.Digest()
		require.NoError(t, err)
		c.Network.Epoch, c.Network.Batch, c.Network.Position, c.Network.Digest = p.Epoch+1, p.Batch, p.Last, fmt.Sprintf("%x", digest)
		c.Registered = append(c.Registered, previous.Registered...)
	}
	epoch := feed.Epoch{Epoch: c.Network.Epoch, FirstBatch: c.Network.Batch + 1, Quorum: 3}
	for i := range 4 {
		home := t.TempDir()
		m, err := replica.Init(home, fmt.Sprintf("member-%d", i), Address(t), Address(t))
		require.NoError(t, err)
		c.Homes, c.Network.Members, epoch.Keys = append(c.Homes, home), append(c.Network.Members, m), append(epoch.Keys, m.CheckpointKey)
	}
	c.Registered = append(c.Registered, epoch)
	t.Cleanup(func() { c.Stop(0, 1, 2, 3) })
	return c
}

// Options are the settings of one member.
func (c *Committee) Options(i int) replica.Options {
	return replica.Options{
		Home: c.Homes[i], Network: c.Network, Committee: c.Registered, Peer: c.Network.Members[i].Peer, Service: c.Network.Members[i].Service, Commit: 50 * time.Millisecond, Verbose: os.Getenv("REPLICA_VERBOSE") != "",
		Check:  c.Check,
		Client: []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())},
	}
}

func (c *Committee) Start(members ...int) {
	c.Helper()
	for _, i := range members {
		key, err := replica.LoadKey(c.Homes[i])
		require.NoError(c, err)
		c.running[i], err = replica.Start(c.Options(i), key)
		require.NoError(c, err)
	}
}

func (c *Committee) Stop(members ...int) {
	for _, i := range members {
		if c.running[i] != nil {
			c.running[i].Stop()
			c.running[i] = nil
		}
	}
}

// Clients connects to a member.
func (c *Committee) Clients(i int) (entry.SequencerClient, feed.SequencingClient) {
	conn, err := grpc.NewClient(c.Network.Members[i].Service, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(c, err)
	c.Cleanup(func() { _ = conn.Close() })
	return entry.NewSequencerClient(conn), feed.NewSequencingClient(conn)
}

// Certified returns the whole certified history that a member serves, or
// nothing when it does not answer.
func (c *Committee) Certified(i int) (out []feed.Batch) {
	_, batches := c.Clients(i)
	for {
		after := c.Network.Batch
		if len(out) > 0 {
			after = out[len(out)-1].Checkpoint.Batch
		}
		res, err := batches.Batches(c.Context(), &feed.BatchesRequest{Market: c.Network.Market, After: after, Limit: 100})
		if err != nil || len(res.Batches) == 0 {
			return out
		}
		out = append(out, res.Batches...)
	}
}
