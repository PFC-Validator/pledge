package voteexttest_test

import (
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	cfg "github.com/cometbft/cometbft/config"
	"github.com/cometbft/cometbft/consensus"
	"github.com/cometbft/cometbft/crypto/ed25519"
	cmtlog "github.com/cometbft/cometbft/libs/log"
	"github.com/cometbft/cometbft/mempool"
	"github.com/cometbft/cometbft/node"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/privval"
	"github.com/cometbft/cometbft/proxy"
	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/store"
	cmttypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/server"
	servertypes "github.com/cosmos/cosmos-sdk/server/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	pricetypes "github.com/terra-money/core/v2/x/priceoracle/types"
	"github.com/terra-money/core/v2/x/voteext/types"
	"github.com/terra-money/core/v2/x/voteext/voteexttest"
)

// marker carries the height it was signed at and records what it receives.
type marker struct {
	mu   sync.Mutex
	seen map[int64][]string
	// total is the voting power that each signed height was judged by.
	total map[int64]int64
}

func (*marker) Info() types.SlotInfo {
	return types.SlotInfo{Slot: 7, Name: "marker", Version: 1, MaxBytes: 64}
}

func (*marker) Extend(ctx sdk.Context) ([]byte, error) {
	return fmt.Appendf(nil, "h%d", ctx.BlockHeight()), nil
}

func (m *marker) Apply(ctx sdk.Context, votes types.Votes) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Optimistic execution may run a block twice, so replace, never add.
	var data []string
	for _, v := range votes.Votes {
		data = append(data, string(v.Data))
	}
	m.seen[ctx.BlockHeight()], m.total[votes.Height] = data, votes.TotalPower
	return nil
}

func (m *marker) at(height int64) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.seen[height]
}

// cometNode is a real CometBFT node over the test application.
type cometNode struct {
	config *cfg.Config
	key    *privval.FilePV
	id     *p2p.NodeKey
	appDB  dbm.DB
	dbs    cfg.DBProvider
	app    *voteexttest.App
	slot   *marker
	node   *node.Node
}

func (c *cometNode) start(t *testing.T, genesis *cmttypes.GenesisDoc, updates map[int64][]abci.ValidatorUpdate) {
	c.startWith(t, genesis, updates, func(a servertypes.ABCI) servertypes.ABCI { return a })
}

// startWith lets a test change what CometBFT gets from the application.
func (c *cometNode) startWith(t *testing.T, genesis *cmttypes.GenesisDoc, updates map[int64][]abci.ValidatorUpdate, wrap func(servertypes.ABCI) servertypes.ABCI) {
	c.slot = &marker{seen: map[int64][]string{}, total: map[int64]int64{}}
	c.app = voteexttest.NewApp(t, c.appDB, validators(genesis), c.slot)
	c.app.Updates = updates
	n, err := node.NewNode(c.config, c.key, c.id, proxy.NewLocalClientCreator(server.NewCometABCIWrapper(wrap(c.app))),
		func() (*cmttypes.GenesisDoc, error) { return genesis, nil },
		c.dbs, node.DefaultMetricsProvider(c.config.Instrumentation), cmtlog.NewNopLogger())
	require.NoError(t, err)
	require.NoError(t, n.Start())
	c.node = n
}

func (c *cometNode) stop(t *testing.T) {
	if c.node.IsRunning() {
		require.NoError(t, c.node.Stop())
		c.node.Wait()
	}
}

// kept opens every database once, so that a restarted node finds its data. The
// databases are in memory, where closing does nothing.
func kept[DB any](open func(*cfg.DBContext) (DB, error)) func(*cfg.DBContext) (DB, error) {
	opened := map[string]DB{}
	return func(ctx *cfg.DBContext) (DB, error) {
		if db, ok := opened[ctx.ID]; ok {
			return db, nil
		}
		db, err := open(ctx)
		if err == nil {
			opened[ctx.ID] = db
		}
		return db, err
	}
}

func freeAddress(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().String()
}

// cometNodes prepares four validators with the same power that know each
// other, and the genesis they share.
func cometNodes(t *testing.T, name string, enable int64) ([]*cometNode, *cmttypes.GenesisDoc) {
	genesis := &cmttypes.GenesisDoc{
		ChainID: voteexttest.ChainID, GenesisTime: time.Now(), InitialHeight: 1, ConsensusParams: cmttypes.DefaultConsensusParams(),
	}
	genesis.ConsensusParams.ABCI.VoteExtensionsEnableHeight = enable
	state, err := json.Marshal(voteexttest.Genesis{})
	require.NoError(t, err)
	genesis.AppState = state

	nodes := make([]*cometNode, 4)
	var peers []string
	for i := range nodes {
		c := cfg.TestConfig().SetRoot(t.TempDir())
		cfg.EnsureRoot(c.RootDir)
		c.P2P.ListenAddress = "tcp://" + freeAddress(t)
		c.P2P.AllowDuplicateIP, c.P2P.AddrBookStrict, c.P2P.PexReactor = true, false, false
		c.RPC.ListenAddress = ""
		c.Consensus.SetWalFile(c.RootDir + "/wal")
		key := privval.NewFilePV(ed25519.GenPrivKeyFromSecret([]byte(fmt.Sprint(name, i))), c.PrivValidatorKeyFile(), c.PrivValidatorStateFile())
		key.Save()
		id := &p2p.NodeKey{PrivKey: ed25519.GenPrivKey()}
		nodes[i] = &cometNode{config: c, key: key, id: id, appDB: dbm.NewMemDB(), dbs: kept(cfg.DefaultDBProvider)}
		peers = append(peers, string(id.ID())+"@"+strings.TrimPrefix(c.P2P.ListenAddress, "tcp://"))
		public, err := key.GetPubKey()
		require.NoError(t, err)
		genesis.Validators = append(genesis.Validators, cmttypes.GenesisValidator{PubKey: public, Address: public.Address(), Power: 10})
	}
	require.NoError(t, genesis.ValidateAndComplete())
	for i, n := range nodes {
		n.config.P2P.PersistentPeers = strings.Join(append(append([]string{}, peers[:i]...), peers[i+1:]...), ",")
	}
	return nodes, genesis
}

// Four CometBFT nodes on this machine cross the enable height, change a
// validator's power, lose and restart one validator, and agree throughout.
func TestFourCometNodes(t *testing.T) {
	const (
		enable = 5
		change = 8
	)
	nodes, genesis := cometNodes(t, "comet", enable)
	heavier := cmttypes.TM2PB.ValidatorUpdate(cmttypes.NewValidator(genesis.Validators[2].PubKey, 13))
	updates := map[int64][]abci.ValidatorUpdate{change: {heavier}}
	for _, n := range nodes {
		n.start(t, genesis, updates)
	}
	defer func() {
		for _, n := range nodes {
			n.stop(t)
		}
	}()

	reach := func(height int64, running ...*cometNode) {
		t.Helper()
		require.Eventually(t, func() bool {
			for _, n := range running {
				if n.app.LastBlockHeight() < height {
					return false
				}
			}
			return true
		}, time.Minute, 20*time.Millisecond, "height %d was not reached", height)
	}
	// An ordinary transaction before, around and after the enable height.
	sent := map[string]bool{}
	for i := range uint64(12) {
		tx := nodes[0].app.Tx(t, &pricetypes.MsgUpdateParams{
			Authority: voteexttest.Authority, Params: pricetypes.Params{HistoryBlocks: 1000 + i, MaxPageSize: 10},
		})
		require.NoError(t, nodes[0].node.Mempool().CheckTx(tx, nil, mempool.TxInfo{}))
		sent[string(tx)] = true
		reach(int64(i)+1, nodes...)
	}
	reach(change+4, nodes...)

	// Three of the four carry on without the fourth.
	nodes[3].stop(t)
	stopped := nodes[3].app.LastBlockHeight()
	reach(stopped+5, nodes[:3]...)
	// It comes back over its old databases, so it replays and catches up.
	nodes[3].start(t, genesis, updates)
	require.GreaterOrEqual(t, nodes[3].app.LastBlockHeight(), stopped)
	// Stopping a peer in the middle of block sync can crash CometBFT 0.40.1, so
	// wait for that to end.
	require.Eventually(t, func() bool { return !nodes[3].node.ConsensusReactor().WaitSync() }, time.Minute, 20*time.Millisecond)
	reach(nodes[0].app.LastBlockHeight()+5, nodes...)

	blocks := nodes[0].node.BlockStore()
	top := blocks.Height() - 1
	reach(top, nodes...)
	blocksWithExtensions := 0
	for h := int64(1); h <= top; h++ {
		block := blocks.LoadBlock(h)
		for _, n := range nodes {
			require.Equal(t, block.AppHash, n.node.BlockStore().LoadBlock(h).AppHash)
		}
		carried := len(block.Txs) > 0 && types.IsCommitted(block.Txs[0])
		require.Equal(t, h > enable, carried, "height %d", h)
		for _, tx := range block.Txs {
			delete(sent, string(tx))
		}
		if !carried {
			require.Empty(t, nodes[0].slot.at(h))
			continue
		}
		blocksWithExtensions++
		data := nodes[0].slot.at(h)
		require.GreaterOrEqual(t, len(data), 3)
		for _, d := range data {
			require.Equal(t, fmt.Sprintf("h%d", h-1), d)
		}
		// CometBFT uses a changed power two heights later.
		want := int64(40)
		if h-1 >= change+2 {
			want = 43
		}
		nodes[0].slot.mu.Lock()
		require.Equal(t, want, nodes[0].slot.total[h-1], "signed height %d", h-1)
		nodes[0].slot.mu.Unlock()
	}
	require.Empty(t, sent, "every ordinary transaction is in a block")
	require.Greater(t, blocksWithExtensions, 10)

	// Replay the stored blocks into a new application, without sources and with
	// CometBFT's own handshake. It never calls ProcessProposal.
	last := nodes[0]
	last.stop(t)
	nodes = nodes[1:]
	hash := last.app.LastCommitID().Hash
	stateDB, err := last.dbs(&cfg.DBContext{ID: "state", Config: last.config})
	require.NoError(t, err)
	blockDB, err := last.dbs(&cfg.DBContext{ID: "blockstore", Config: last.config})
	require.NoError(t, err)
	states := sm.NewStore(stateDB, sm.StoreOptions{})
	current, err := states.Load()
	require.NoError(t, err)
	replayed := voteexttest.NewApp(t, dbm.NewMemDB(), validators(genesis), &marker{seen: map[int64][]string{}, total: map[int64]int64{}})
	replayed.Updates = updates
	conns := proxy.NewAppConns(proxy.NewLocalClientCreator(server.NewCometABCIWrapper(replayed)), proxy.NopMetrics())
	require.NoError(t, conns.Start())
	require.NoError(t, consensus.NewHandshaker(states, current, store.NewBlockStore(blockDB), genesis).Handshake(conns))
	require.Equal(t, last.app.LastBlockHeight(), replayed.LastBlockHeight())
	require.Equal(t, hash, replayed.LastCommitID().Hash)
	require.NoError(t, conns.Stop())
}

func validators(genesis *cmttypes.GenesisDoc) (set []*cmttypes.Validator) {
	for _, v := range genesis.Validators {
		set = append(set, cmttypes.NewValidator(v.PubKey, v.Power))
	}
	return set
}
