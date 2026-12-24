package replica

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/config"
	cmtlog "github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/mempool"
	"github.com/cometbft/cometbft/node"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/privval"
	"github.com/cometbft/cometbft/proxy"
	cmttypes "github.com/cometbft/cometbft/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	"github.com/terra-money/core/v2/cmd/ordergateway/admission"
	"github.com/terra-money/core/v2/cmd/ordergateway/entry"
)

// pollPeers is how often a member asks a peer for the votes that it has.
const pollPeers = 200 * time.Millisecond

// Options are one member's own settings.
type Options struct {
	// Home has the keys and the data.
	Home      string
	Network   Network
	Committee feed.Committee
	// Peer and Service are the addresses to listen on.
	Peer, Service string
	// Commit is the least time between two batches.
	Commit time.Duration
	// Check asks a node whether the chain would take an order, before this
	// member hands it to the others. Everything is taken when it is nil.
	Check func(context.Context, entry.Signed) error
	// Verbose logs what CometBFT does, and not only its errors.
	Verbose bool
	// Server and Client are the gRPC transports to and from the others.
	Server []grpc.ServerOption
	Client []grpc.DialOption
}

// Replica is a running member.
type Replica struct {
	name   string
	epoch  feed.Epoch
	vouch  func(context.Context, entry.Signed) error
	ledger *ledger
	node   *node.Node
	server *grpc.Server
	listen net.Listener
	peers  map[string]entry.SequencerClient
	stop   context.CancelFunc
	done   sync.WaitGroup
	conns  []*grpc.ClientConn
}

var (
	_ entry.SequencerServer = (*Replica)(nil)
	_ feed.SequencingServer = (*Replica)(nil)
)

// configure returns CometBFT's settings for a home directory, and makes the
// directories.
func configure(home string) (*config.Config, error) {
	c := config.DefaultConfig().SetRoot(home)
	for _, dir := range []string{"config", "data"} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0o700); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// Start opens a member and joins the others.
func Start(o Options, key ed25519.PrivateKey) (r *Replica, err error) {
	if err := o.Network.Validate(o.Committee); err != nil {
		return nil, err
	}
	doc, err := o.Network.genesis()
	if err != nil {
		return nil, err
	}
	c, err := configure(o.Home)
	if err != nil {
		return nil, err
	}
	nodeKey, err := p2p.LoadNodeKey(c.NodeKeyFile())
	if err != nil {
		return nil, err
	}
	validator := privval.LoadFilePV(c.PrivValidatorKeyFile(), c.PrivValidatorStateFile())
	i := slices.IndexFunc(o.Network.Members, func(m Member) bool {
		return m.ConsensusKey == hex.EncodeToString(validator.Key.PubKey.Bytes()) && m.CheckpointKey == hex.EncodeToString(key.Public().(ed25519.PublicKey))
	})
	if i < 0 {
		return nil, fmt.Errorf("the keys in %s are not those of a member", o.Home)
	}
	me := o.Network.Members[i]
	if me.NodeID != string(nodeKey.ID()) {
		log.Printf("%s: the others expect node %s, and cannot call this one, %s", me.Name, me.NodeID, nodeKey.ID())
	}
	c.Moniker = me.Name
	// Nothing outside the committee talks to CometBFT.
	c.RPC.ListenAddress = ""
	c.TxIndex.Indexer = "null"
	c.P2P.ListenAddress = "tcp://" + o.Peer
	c.P2P.PersistentPeers = o.Network.peers(string(nodeKey.ID()))
	c.P2P.PexReactor = false
	c.P2P.AddrBookStrict = false
	c.P2P.AllowDuplicateIP = true
	c.Consensus.CreateEmptyBlocks = false
	c.Consensus.TimeoutCommit = o.Commit
	c.Consensus.PeerQueryMaj23SleepDuration = pollPeers
	c.Mempool.MaxTxBytes = o.Network.MaxBytes + 1024

	r = &Replica{name: me.Name, vouch: o.Check, peers: map[string]entry.SequencerClient{}}
	defer func() {
		if err != nil {
			r.close()
			r = nil
		}
	}()
	for _, e := range o.Committee {
		if e.Epoch == o.Network.Epoch {
			r.epoch = e
		}
	}
	if r.ledger, err = openLedger(filepath.Join(o.Home, "data", "ledger.db"), o.Network, o.Committee, key, c.Mempool.Size); err != nil {
		return r, err
	}
	for _, m := range o.Network.Members {
		if m.NodeID == me.NodeID {
			continue
		}
		conn, err := grpc.NewClient(m.Service, o.Client...)
		if err != nil {
			return r, err
		}
		r.conns = append(r.conns, conn)
		r.peers[m.Name] = entry.NewSequencerClient(conn)
	}
	level := cmtlog.AllowError()
	if o.Verbose {
		level = cmtlog.AllowInfo()
	}
	logger := cmtlog.NewFilter(cmtlog.NewTMLogger(cmtlog.NewSyncWriter(os.Stderr)).With("member", me.Name), level)
	if r.node, err = node.NewNode(c, validator, nodeKey, proxy.NewLocalClientCreator(r.ledger),
		func() (*cmttypes.GenesisDoc, error) { return doc, nil }, config.DefaultDBProvider, node.DefaultMetricsProvider(c.Instrumentation), logger); err != nil {
		return r, err
	}
	if r.listen, err = net.Listen("tcp", o.Service); err != nil {
		return r, err
	}
	if err = r.node.Start(); err != nil {
		return r, err
	}
	r.server = grpc.NewServer(append(o.Server, grpc.MaxRecvMsgSize(o.Network.MaxBytes+1024))...)
	entry.RegisterSequencerServer(r.server, r)
	feed.RegisterSequencingServer(r.server, r)
	ctx, stop := context.WithCancel(context.Background())
	r.stop = stop
	r.done.Go(func() { r.gather(ctx) })
	r.done.Go(func() { r.share(ctx) })
	r.done.Go(func() {
		if err := r.server.Serve(r.listen); err != nil {
			log.Printf("%s: %v", r.name, err)
		}
	})
	return r, nil
}

// Stop leaves the committee, and returns when the files are closed.
func (r *Replica) Stop() { r.close() }

func (r *Replica) close() {
	if r.stop != nil {
		r.stop()
	}
	if r.server != nil {
		r.server.Stop()
	} else if r.listen != nil {
		_ = r.listen.Close()
	}
	r.done.Wait()
	if r.node != nil && r.node.IsRunning() {
		// CometBFT closes its files without waiting for the routine of each
		// peer, which then panics. The routine looks whether it should end
		// after at most four pauses.
		if err := r.node.Switch().Stop(); err != nil {
			log.Printf("%s: %v", r.name, err)
		}
		time.Sleep(5 * pollPeers)
		if err := r.node.Stop(); err != nil {
			log.Printf("%s: %v", r.name, err)
		}
		r.node.Wait()
	}
	for _, c := range r.conns {
		_ = c.Close()
	}
	if r.ledger != nil {
		if err := r.ledger.db.Close(); err != nil {
			log.Printf("%s: %v", r.name, err)
		}
	}
}

// Submit takes a signed order from a gateway or from its owner. It promises
// nothing: only a certificate gives a position.
func (r *Replica) Submit(ctx context.Context, q *entry.SubmitRequest) (*entry.SubmitResponse, error) {
	signed, err := r.ledger.rules.Check(q.Request)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	request, err := entry.ToSequence(q.Request, signed)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if known, err := r.ledger.known(signed.SignedDigest); err != nil || known {
		return &entry.SubmitResponse{Known: known}, err
	}
	if r.vouch != nil {
		if err := r.vouch(ctx, signed); errors.Is(err, admission.ErrBusy) {
			return nil, status.Error(codes.Aborted, err.Error())
		} else if err != nil {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
	}
	answer := make(chan *abci.ResponseCheckTx, 1)
	err = r.node.Mempool().CheckTx(request, func(res *abci.ResponseCheckTx) { answer <- res }, mempool.TxInfo{})
	if errors.Is(err, mempool.ErrTxInCache) {
		return &entry.SubmitResponse{}, nil
	}
	if err != nil {
		return nil, status.Error(codes.ResourceExhausted, err.Error())
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-answer:
		if res.Code != 0 {
			return nil, status.Error(codes.FailedPrecondition, res.Log)
		}
		return &entry.SubmitResponse{}, nil
	}
}

// Vote signs a batch that this member stored.
func (r *Replica) Vote(_ context.Context, q *entry.VoteRequest) (*entry.VoteResponse, error) {
	b, err := r.ledger.batch(q.Batch)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, status.Errorf(codes.NotFound, "batch %d is not stored", q.Batch)
	}
	s, err := r.ledger.sign(b.Checkpoint)
	return &entry.VoteResponse{Checkpoint: b.Checkpoint, Signature: s}, err
}

// Batches returns certified batches only.
func (r *Replica) Batches(_ context.Context, q *feed.BatchesRequest) (*feed.BatchesResponse, error) {
	if q.Market != r.ledger.network.Market {
		return nil, status.Errorf(codes.NotFound, "there is no market %.80q", q.Market)
	}
	latest, err := r.ledger.certified()
	if err != nil {
		return nil, err
	}
	out := &feed.BatchesResponse{Latest: latest}
	// The epoch before has the older batches.
	after, size := max(q.After, r.ledger.network.Batch), 0
	if q.After < after {
		return out, nil
	}
	for n := after + 1; n <= latest && len(out.Batches) < int(min(q.Limit, 100)); n++ {
		b, err := r.ledger.batch(n)
		if err != nil {
			return nil, err
		}
		// A client takes messages of up to 4 MiB.
		if size += b.Size(); size > 3<<20 && len(out.Batches) > 0 {
			break
		}
		out.Batches = append(out.Batches, *b)
	}
	return out, nil
}

// share hands the others the orders that stay without a position. CometBFT
// sends a transaction once, and a member that is still catching up drops it.
// Without empty blocks a quorum would then wait for an order that only one
// member has.
func (r *Replica) share(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var seen map[string]bool
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			seen = r.resend(ctx, r.node.Mempool().ReapMaxTxs(200), seen)
		}
	}
}

// resend gives the others what was waiting the last time too, and returns what
// waits now.
func (r *Replica) resend(ctx context.Context, waiting cmttypes.Txs, seen map[string]bool) map[string]bool {
	now := map[string]bool{}
	var late [][]byte
	for _, tx := range waiting {
		now[string(tx)] = true
		if !seen[string(tx)] {
			continue
		}
		raw, _, err := r.ledger.rules.FromSequence(tx)
		if err != nil {
			log.Printf("%s: an order in the mempool: %v", r.name, err)
			continue
		}
		late = append(late, raw)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var peers sync.WaitGroup
	for _, peer := range r.peers {
		peers.Go(func() {
			for _, raw := range late {
				// A refusal is about one order. The rest can still go.
				if _, err := peer.Submit(ctx, &entry.SubmitRequest{Request: raw}); status.Code(err) == codes.Unavailable || ctx.Err() != nil {
					return
				}
			}
		})
	}
	peers.Wait()
	return now
}

// gather collects the others' signatures for each batch in turn.
func (r *Replica) gather(ctx context.Context) {
	said := map[string]bool{}
	for {
		progress, err := r.certify(ctx, said)
		if err != nil && ctx.Err() == nil {
			log.Printf("%s: %v", r.name, err)
		}
		if progress && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-r.ledger.stored:
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (r *Replica) certify(ctx context.Context, said map[string]bool) (bool, error) {
	last, err := r.ledger.certified()
	if err != nil {
		return false, err
	}
	b, err := r.ledger.batch(last + 1)
	if err != nil || b == nil {
		return false, err
	}
	own, err := r.ledger.sign(b.Checkpoint)
	if err != nil {
		return false, err
	}
	type vote struct {
		name     string
		response *entry.VoteResponse
		err      error
	}
	votes := make(chan vote, len(r.peers))
	ask, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for name, peer := range r.peers {
		go func() {
			v, err := peer.Vote(ask, &entry.VoteRequest{Batch: b.Checkpoint.Batch})
			votes <- vote{name, v, err}
		}()
	}
	b.Signatures = []feed.Signature{own}
	for range r.peers {
		if len(b.Signatures) >= r.epoch.Quorum {
			break
		}
		v := <-votes
		if v.err != nil {
			continue
		}
		if err := verify(r.epoch, b.Checkpoint, *v.response); err != nil {
			// Both statements together prove who is dishonest.
			if line := fmt.Sprintf("%s: %s: %v", r.name, v.name, err); !said[line] {
				said[line] = true
				log.Print(line)
			}
			continue
		}
		if !slices.ContainsFunc(b.Signatures, func(s feed.Signature) bool { return slices.Equal(s.PublicKey, v.response.Signature.PublicKey) }) {
			b.Signatures = append(b.Signatures, v.response.Signature)
		}
	}
	if len(b.Signatures) < r.epoch.Quorum {
		return false, nil
	}
	return true, r.ledger.certify(*b)
}
