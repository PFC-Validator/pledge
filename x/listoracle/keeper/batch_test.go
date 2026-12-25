package keeper_test

import (
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/listoracle/types"
	policy "github.com/terra-money/core/v2/x/policy/types"
	"github.com/terra-money/core/v2/x/voteext/observe"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
	"github.com/terra-money/core/v2/x/voteext/voteexttest"
)

func many(prefix string, n int) (out []observe.Record) {
	for i := range n {
		out = append(out, listed(fmt.Sprint(prefix, i)))
	}
	return out
}

// follow runs blocks until a publication is complete and returns how many it
// took. Until then the list must not be current once any part is stored.
func follow(t *testing.T, n *voteexttest.Network, publication uint64, records, limit int) int {
	before := status(t, n, ofac).Stored.Index
	for blocks := 1; blocks <= limit; blocks++ {
		n.Next()
		s := status(t, n, ofac)
		if s.Coverage != complete {
			continue
		}
		if s.LastComplete.Publication == publication {
			require.EqualValues(t, records, s.Stored.Listed)
			require.Nil(t, s.Load)
			return blocks
		}
		require.Equal(t, before, s.Stored.Index, "the list is stored in part and current")
	}
	t.Fatalf("the list was not current after %d blocks", limit)
	return 0
}

func export(t *testing.T, n *voteexttest.Network) *types.GenesisState {
	a := n.Validators[0].App
	g, err := a.Lists.ExportGenesis(a.Committed(t))
	require.NoError(t, err)
	require.NoError(t, g.Validate())
	return g
}

func finding(t *testing.T, n *voteexttest.Network, wallet string, after time.Duration) policy.Finding {
	a := n.Validators[0].App
	f, err := a.Lists.WalletFeeds(nil).Lookup(a.Committed(t).WithBlockTime(voteexttest.Time(n.Height).Add(after)), ofac, sdk.AccAddress(address(wallet)).String())
	require.NoError(t, err)
	return f
}

// The list stops being current in the block that knows of a newer one, which
// is before the first change is stored.
func TestHoldsWhileUpdating(t *testing.T) {
	n := network(t, 4, nil, source(ofac))
	see(n, n.Validators, ofac, 1, listed("v"))
	run(n, settle)
	require.True(t, finding(t, n, "last", 0).Fresh)
	require.Equal(t, policy.Verdict_VERDICT_BLOCK, finding(t, n, "v", 0).Verdict)

	// Validators read different publications, so they agree on no change. All
	// of them say that the stored list is old.
	for i, v := range n.Validators {
		see(n, []*voteexttest.Validator{v}, ofac, uint64(i+2), listed("v"), listed(fmt.Sprint("w", i)))
	}
	run(n, 2)
	s := status(t, n, ofac)
	require.Equal(t, partial, s.Coverage)
	require.EqualValues(t, 1, s.Stored.Index)
	require.True(t, s.LastComplete.Updating)
	require.False(t, finding(t, n, "last", 0).Fresh)
	require.Equal(t, policy.Verdict_VERDICT_BLOCK, finding(t, n, "v", 0).Verdict, "a stored wallet is refused all the same")
	marked := n.Height
	res := lookup(t, n, "last", marked-1)
	require.Equal(t, complete, res.Sources[0].Coverage, "history keeps the moment")
	require.Equal(t, partial, lookup(t, n, "last", marked).Sources[0].Coverage)

	// The newer publications are withdrawn before anything of them was stored.
	see(n, n.Validators, ofac, 1, listed("v"))
	run(n, 2)
	require.Equal(t, complete, status(t, n, ofac).Coverage)

	// Two thirds exactly do not decide it.
	n = network(t, 3, nil, source(ofac))
	see(n, n.Validators, ofac, 1, listed("v"))
	run(n, settle)
	see(n, n.Validators[:2], ofac, 2, listed("v"), listed("last"))
	run(n, 2)
	require.Equal(t, complete, status(t, n, ofac).Coverage)
	require.Equal(t, n.Validators[0].App.LastCommitID().Hash, n.Replay().LastCommitID().Hash)
}

func TestBatch(t *testing.T) {
	n := network(t, 4, nil, source(ofac))
	run(n, 1)
	first := append(many("a", 300), listed("last"))
	see(n, n.Validators, ofac, 1, first...)
	t.Logf("%d wallets took %d blocks", len(first), follow(t, n, 1, len(first), 6))
	g := export(t, n)
	require.Len(t, g.Memberships, len(first))
	require.EqualValues(t, 40, g.Memberships[0].Power)

	// Another long publication replaces most of the wallets. The list is at its
	// limit, so it needs room for both for a moment.
	second := append(many("b", 9_999), listed("last"))
	see(n, n.Validators, ofac, 2, second...)
	t.Logf("%d wallets took %d blocks", len(second), follow(t, n, 2, len(second), 14))
	require.False(t, isListed(t, n, "a1"))
	require.EqualValues(t, len(second), status(t, n, ofac).Stored.Listed)
	export(t, n)
	require.Equal(t, n.Validators[0].App.LastCommitID().Hash, n.Replay().LastCommitID().Hash)
}

// One validator proposes and brings something else than what was agreed. The
// others refuse its blocks, and the next proposer goes on.
func TestForgedPayload(t *testing.T) {
	n := network(t, 4, nil, source(ofac))
	run(n, 1)
	// The limit on a block's payload makes the batch last for all the cases.
	n.MaxTxBytes = 100_000
	records := append(many("a", 5_000), listed("last"))
	see(n, n.Validators, ofac, 1, records...)
	cases := map[string]func(p *types.Payload){
		"a changed wallet": func(p *types.Payload) { p.Sources[0].Chunks[0].Changes[0].Address[0] ^= 1 },
		"a skipped chunk":  func(p *types.Payload) { p.Sources[0].Chunks = p.Sources[0].Chunks[1:] },
		"another source":   func(p *types.Payload) { p.Sources[0].Source = issuer },
		"a chunk twice":    func(p *types.Payload) { p.Sources[0].Chunks[1] = p.Sources[0].Chunks[0] },
		"another chain":    func(p *types.Payload) { p.Sources[0].Chunks[0].Next = make([]byte, 32) },
	}
	names := slices.Sorted(maps.Keys(cases))
	forged, dropped, height := 0, 0, int64(0)
	n.Tamper = func(_ *voteexttest.Validator, txs [][]byte) [][]byte {
		if len(txs) == 0 || !voteext.IsCommitted(txs[0]) || height == n.Height {
			return txs
		}
		c, err := voteext.DecodeCommitted(txs[0], 4)
		require.NoError(t, err)
		if len(c.Payloads) == 0 {
			return txs
		}
		// Once in a height.
		height = n.Height
		if forged == len(names) {
			if dropped == 0 {
				// To bring nothing is allowed. The next height's proposer does.
				dropped++
				c.Payloads = nil
			}
		} else {
			var p types.Payload
			require.NoError(t, p.Unmarshal(c.Payloads[0].Data))
			cases[names[forged]](&p)
			forged++
			c.Payloads[0].Data, err = p.Marshal()
			require.NoError(t, err)
		}
		tx, err := voteext.EncodeCommitted(c)
		require.NoError(t, err)
		return append([][]byte{tx}, txs[1:]...)
	}
	for blocks := 0; status(t, n, ofac).Coverage != complete; blocks++ {
		require.Less(t, blocks, 30)
		n.Next()
		require.Equal(t, forged, n.Refused, "%s was accepted", names[max(0, forged-1)])
	}
	require.Equal(t, len(names), n.Refused)
	require.Equal(t, 1, dropped)
	require.EqualValues(t, len(records), status(t, n, ofac).Stored.Listed)
	require.Equal(t, n.Validators[0].App.LastCommitID().Hash, n.Replay().LastCommitID().Hash)
}

// While a batch is stored, its proposers lose it, a newer publication comes
// out, governance changes the source, and the chain restarts from an export.
func TestInterruptedBatch(t *testing.T) {
	start := func() (*voteexttest.Network, []observe.Record) {
		n := network(t, 4, nil, source(ofac))
		see(n, n.Validators, ofac, 1, listed("v"))
		run(n, settle)
		records := append(many("a", 5_000), listed("last"))
		see(n, n.Validators, ofac, 2, records...)
		run(n, 3)
		s := status(t, n, ofac)
		require.NotNil(t, s.Load, "the batch is half stored")
		require.EqualValues(t, 2, s.Load.Publication)
		require.Equal(t, partial, s.Coverage)
		require.Greater(t, s.Stored.Index, uint64(1000))
		return n, records
	}
	forget := func(n *voteexttest.Network) {
		for _, v := range n.Validators {
			v.Observed.Observations.Lists = nil
		}
	}

	n, records := start()
	forget(n)
	run(n, 10)
	index := status(t, n, ofac).Stored.Index
	require.Equal(t, partial, status(t, n, ofac).Coverage, "nobody can bring the rest")
	// One proposer in four reads the list again. That is enough.
	see(n, n.Validators[:1], ofac, 2, records...)
	run(n, 8)
	require.Greater(t, status(t, n, ofac).Stored.Index, index)
	require.EqualValues(t, len(records), status(t, n, ofac).Stored.Listed)
	see(n, n.Validators, ofac, 2, records...)
	run(n, 2)
	require.Equal(t, complete, status(t, n, ofac).Coverage)

	n, _ = start()
	newer := append(many("c", 200), listed("last"))
	see(n, n.Validators, ofac, 3, newer...)
	follow(t, n, 3, len(newer), 12)
	export(t, n)

	n, records = start()
	s := source(ofac)
	s.Version = 2
	res := n.Next(n.Validators[0].App.Tx(t, &types.MsgSetSource{Authority: voteexttest.Authority, Source: s}))
	require.Zero(t, res.TxResults[len(res.TxResults)-1].Code)
	require.Nil(t, status(t, n, ofac).Load)
	follow(t, n, 2, len(records), 12)

	n, records = start()
	g := export(t, n)
	require.Len(t, g.Loads, 1)
	again := voteexttest.NewNetwork(t, voteexttest.Config{Powers: []int64{10, 10, 10, 10}, EnableHeight: n.Height + 1, InitialHeight: n.Height + 1, Lists: g})
	require.Equal(t, g, func() *types.GenesisState { again.Next(); return export(t, again) }())
	see(again, again.Validators, ofac, 2, records...)
	follow(t, again, 2, len(records), 12)
}

// Validators that miss one wallet of a long list never agree with the others
// on a batch. The wallets that all of them see are stored one by one.
func TestDisagreementInALongList(t *testing.T) {
	n := network(t, 4, nil, source(ofac))
	records := many("a", 40)
	see(n, n.Validators, ofac, 1, records...)
	digest := n.Validators[0].Observed.Lists[0].Digest
	for _, v := range n.Validators[:2] {
		see(n, []*voteexttest.Validator{v}, ofac, 1, records[1:]...)
		v.Observed.Observations.Lists[0].Digest = digest
	}
	run(n, 20)
	require.EqualValues(t, len(records)-1, status(t, n, ofac).Stored.Listed)
	require.False(t, isListed(t, n, "a0"))
	require.Equal(t, partial, status(t, n, ofac).Coverage)
}

// A confirmation counts for a time as well as for a number of blocks.
func TestStaleSeconds(t *testing.T) {
	s := source(ofac)
	s.StaleAfterSeconds = 30
	n := network(t, 4, nil, s)
	see(n, n.Validators, ofac, 1, listed("v"))
	run(n, settle)
	at := time.Unix(status(t, n, ofac).LastComplete.ConfirmedAt, 0).Sub(voteexttest.Time(n.Height))
	require.True(t, finding(t, n, "last", at+29*time.Second).Fresh)
	require.False(t, finding(t, n, "last", at+30*time.Second).Fresh)
	require.Equal(t, policy.Verdict_VERDICT_BLOCK, finding(t, n, "v", 72*time.Hour).Verdict)
	for range 12 {
		see(n, n.Validators, ofac, 1, listed("v"))
		n.Next()
		require.True(t, finding(t, n, "last", 0).Fresh, "it is renewed in time")
	}
	s.StaleAfterSeconds = 0
	require.EqualValues(t, 3600, s.StaleSeconds())
}

// Governance recovers a source whose publisher once used a number that is far
// too high.
func TestWrongPublicationNumber(t *testing.T) {
	n := network(t, 4, nil, source(ofac))
	see(n, n.Validators, ofac, 20620102, listed("v"), listed("w"))
	run(n, settle)
	see(n, n.Validators, ofac, 20260103, listed("w"), listed("last"))
	run(n, settle)
	require.False(t, isListed(t, n, "last"))
	s := source(ofac)
	s.Version = 2
	n.Next(n.Validators[0].App.Tx(t, &types.MsgSetSource{Authority: voteexttest.Authority, Source: s}))
	run(n, settle)
	require.True(t, isListed(t, n, "last"))
	require.False(t, isListed(t, n, "v"))
	got := status(t, n, ofac)
	require.Equal(t, complete, got.Coverage)
	require.EqualValues(t, 20260103, got.LastComplete.Publication)
	see(n, n.Validators, ofac, 20260104, listed("last"))
	run(n, settle)
	require.False(t, isListed(t, n, "w"))
	g := export(t, n)
	i := slices.IndexFunc(g.Checkpoints, func(c types.Checkpoint) bool { return c.Version == 2 })
	require.Positive(t, i)
	require.Equal(t, n.Validators[0].App.LastCommitID().Hash, n.Replay().LastCommitID().Hash)
}

// What a validator does for one proposal that brings as many changes as a block
// may have. The proposer also compares the lists, and the block stores them.
func BenchmarkPayload(b *testing.B) {
	g := types.DefaultGenesis()
	g.Sources = []types.Source{source(ofac)}
	n := voteexttest.NewNetwork(b, voteexttest.Config{Powers: []int64{10}, EnableHeight: 1, Lists: g})
	see(n, n.Validators, ofac, 1, many("a", 10_000)...)
	run(n, 2)
	a := n.Validators[0].App
	ctx := a.Committed(b)
	slot := a.Lists.Slot().(voteext.Carrier)
	data, err := slot.Carry(ctx, voteext.MaxPayloadBytes)
	require.NoError(b, err)
	b.Run("check", func(b *testing.B) {
		for b.Loop() {
			require.NoError(b, slot.CheckPayload(ctx, data))
		}
	})
	b.Run("apply", func(b *testing.B) {
		for b.Loop() {
			cached, _ := ctx.CacheContext()
			require.NoError(b, slot.ApplyPayload(cached.WithBlockHeight(n.Height+1), data))
		}
	})
}

// Right after a halt, validators sign for a block whose time is from before
// it. What they read back then does not become fresh by that.
func TestReadBeforeAHalt(t *testing.T) {
	n := network(t, 4, nil, source(ofac))
	run(n, 1)
	see(n, n.Validators, ofac, 1)
	run(n, 2)
	c := status(t, n, ofac).LastComplete
	require.EqualValues(t, 2, c.SignedHeight)
	require.Equal(t, voteexttest.Time(2).Unix(), c.ConfirmedAt)
}
