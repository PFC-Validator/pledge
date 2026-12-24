package keeper_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/listoracle/keeper"
	"github.com/terra-money/core/v2/x/listoracle/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policy "github.com/terra-money/core/v2/x/policy/types"
	"github.com/terra-money/core/v2/x/voteext/observe"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
	"github.com/terra-money/core/v2/x/voteext/voteexttest"
)

const (
	local  = "cosmos:Pledgeway-1"
	eth    = "eip155:1"
	ofac   = "test/ofac"
	issuer = "test/issuer"

	complete = types.Coverage_COVERAGE_COMPLETE
	stale    = types.Coverage_COVERAGE_STALE
	partial  = types.Coverage_COVERAGE_PARTIAL

	// settle is how many blocks a new publication needs: one to sign the
	// changes, one to apply them, one to sign that the list is complete and
	// one to apply that.
	settle = 4
)

func source(id string) types.Source {
	return types.Source{
		Id: id, Version: 1, Parser: "test/1", Networks: []string{eth, local},
		Verdicts:         []types.CategoryVerdict{{Category: "sanctioned", Verdict: policy.Verdict_VERDICT_BLOCK}},
		StaleAfterBlocks: 8, ActivationHeight: 1, Simulated: true, MaxReadAgeSeconds: 60,
	}
}

func network(t *testing.T, validators int, change func(*types.GenesisState), sources ...types.Source) *voteexttest.Network {
	g := types.DefaultGenesis()
	g.Params.LocalNetwork = local
	g.Sources = sources
	if change != nil {
		change(g)
	}
	return voteexttest.NewNetwork(t, voteexttest.Config{Powers: slices.Repeat([]int64{10}, validators), EnableHeight: 1, Lists: g})
}

func address(name string) []byte {
	b := sha256.Sum256([]byte(name))
	return b[:20]
}

// listed is a record about a wallet of this chain.
func listed(wallet string) observe.Record {
	return observe.Record{Network: local, Address: address(wallet), ID: "r-" + wallet, Category: "sanctioned"}
}

// see gives validators a publication, read at the time of the next height.
func see(n *voteexttest.Network, validators []*voteexttest.Validator, source string, publication uint64, records ...observe.Record) {
	digest := sha256.Sum256(fmt.Append(nil, source, publication, records))
	records = slices.Clone(records)
	slices.SortFunc(records, func(a, b observe.Record) int {
		return strings.Compare(types.WalletKey(a.Network, a.Address)+a.ID, types.WalletKey(b.Network, b.Address)+b.ID)
	})
	l := observe.List{
		Source: source, Parser: "test/1", Publication: publication, Digest: digest[:], Records: records,
		ReadAt: voteexttest.Time(n.Height + 1).Unix(), Simulated: true,
	}
	for _, v := range validators {
		// A published observation never changes, so replace the slice.
		lists := slices.DeleteFunc(slices.Clone(v.Observed.Observations.Lists), func(o observe.List) bool { return o.Source == source })
		v.Observed.Observations.Lists = append(lists, l)
	}
}

func run(n *voteexttest.Network, blocks int) {
	for range blocks {
		n.Next()
	}
}

func lookup(t *testing.T, n *voteexttest.Network, wallet string, height int64) *types.QueryLookupWalletResponse {
	a := n.Validators[0].App
	res, err := keeper.NewQueryServerImpl(a.Lists).LookupWallet(a.Committed(t), &types.QueryLookupWalletRequest{
		Network: local, Address: hex.EncodeToString(address(wallet)), Height: height,
	})
	require.NoError(t, err)
	return res
}

func isListed(t *testing.T, n *voteexttest.Network, wallet string) bool {
	return len(lookup(t, n, wallet, 0).Matches) > 0
}

func status(t *testing.T, n *voteexttest.Network, source string) *types.QueryGetSourceStatusResponse {
	a := n.Validators[0].App
	res, err := keeper.NewQueryServerImpl(a.Lists).GetSourceStatus(a.Committed(t), &types.QueryGetSourceStatusRequest{Source: source})
	require.NoError(t, err)
	return res
}

func TestThreeOfFourAddAndRemove(t *testing.T) {
	n := network(t, 4, nil, source(ofac))
	run(n, 1)
	require.Equal(t, partial, status(t, n, ofac).Coverage)
	most := n.Validators[:3]
	see(n, most, ofac, 1, listed("v"), listed("w"))
	run(n, 2)
	require.True(t, isListed(t, n, "v"))
	require.Equal(t, partial, status(t, n, ofac).Coverage, "the additions are in, but nobody confirmed the whole list yet")
	m := lookup(t, n, "v", 0).Matches[0]
	require.Equal(t, []int64{2, 3, 30, 40}, []int64{m.SignedHeight, m.AppliedHeight, m.Power, m.TotalPower})
	want, err := types.VoteFor(voteexttest.ChainID, 2, types.SourceReport{Source: ofac, Version: 1, Publication: 1, Evidence: m.Evidence},
		types.Change{Network: local, Address: address("v"), Record: "r-v", Category: "sanctioned", Operation: types.Operation_OPERATION_ADD}).Digest()
	require.NoError(t, err)
	require.Equal(t, want, m.VoteDigest)
	run(n, 2)
	s := status(t, n, ofac)
	require.Equal(t, complete, s.Coverage)
	require.EqualValues(t, 2, s.LastComplete.Listed)

	see(n, most, ofac, 2, listed("w"))
	run(n, settle)
	require.False(t, isListed(t, n, "v"))
	require.True(t, isListed(t, n, "w"))
	require.Equal(t, complete, status(t, n, ofac).Coverage)
	// The history still answers for the time when v was listed.
	require.Empty(t, lookup(t, n, "v", 2).Matches)
	require.Len(t, lookup(t, n, "v", 3).Matches, 1)
	require.Len(t, lookup(t, n, "v", 6).Matches, 1)
	require.Empty(t, lookup(t, n, "v", 7).Matches)
	n.Replay()
}

func TestSplitChangesNothing(t *testing.T) {
	n := network(t, 4, nil, source(ofac))
	see(n, n.Validators[:2], ofac, 1, listed("v"))
	see(n, n.Validators[2:], ofac, 1)
	run(n, 4)
	require.False(t, isListed(t, n, "v"))
	require.Equal(t, partial, status(t, n, ofac).Coverage)
	require.Zero(t, status(t, n, ofac).Stored.Index)

	// The same split over a removal. The third vote decides it.
	n = network(t, 4, nil, source(ofac))
	see(n, n.Validators, ofac, 1, listed("v"), listed("w"))
	run(n, settle)
	see(n, n.Validators[:2], ofac, 2, listed("w"))
	run(n, settle)
	require.True(t, isListed(t, n, "v"))
	see(n, n.Validators[2:3], ofac, 2, listed("w"))
	run(n, 2)
	require.False(t, isListed(t, n, "v"))
	require.True(t, isListed(t, n, "w"))
}

// Disagreement about w does not hold up v.
func TestPartialAgreement(t *testing.T) {
	n := network(t, 4, nil, source(ofac))
	records := []observe.Record{listed("v"), listed("w")}
	see(n, n.Validators, ofac, 1, records...)
	digest := n.Validators[0].Observed.Lists[0].Digest
	for _, v := range n.Validators[:2] {
		// These two parse the same file and miss w.
		see(n, []*voteexttest.Validator{v}, ofac, 1, listed("v"))
		v.Observed.Observations.Lists[0].Digest = digest
	}
	run(n, 4)
	require.True(t, isListed(t, n, "v"))
	require.False(t, isListed(t, n, "w"))
	require.NotEqual(t, complete, status(t, n, ofac).Coverage)
}

// Of four, one lies, one is silent in turn and one replays, and the list
// follows only what three say.
func TestLiarSilentReplay(t *testing.T) {
	n := network(t, 7, nil, source(ofac))
	liar, silent, replayer, honest := n.Validators[0], n.Validators[1], n.Validators[2], n.Validators[2:]
	silent.Absent = true
	var captured []byte
	replayer.Forge = func(_ int64, own []byte) []byte {
		if captured == nil {
			captured = own
		}
		return captured
	}
	// The liar leaves v out and puts an innocent wallet in. With only four
	// honest votes left of seven nothing is decided, so nothing false is.
	see(n, honest, ofac, 1, listed("v"))
	see(n, []*voteexttest.Validator{liar}, ofac, 1, listed("innocent"))
	n.Next()
	n.Next()
	require.True(t, isListed(t, n, "v"), "the replayer's first extension was good")
	run(n, settle)
	require.False(t, isListed(t, n, "innocent"))
	require.Equal(t, partial, status(t, n, ofac).Coverage)
	require.EqualValues(t, 1, n.Tally().Last.Malformed)

	silent.Absent = false
	see(n, []*voteexttest.Validator{silent}, ofac, 1, listed("v"))
	run(n, settle)
	require.Equal(t, complete, status(t, n, ofac).Coverage)
	require.False(t, isListed(t, n, "innocent"))
	n.Replay()
}

func TestTwoSources(t *testing.T) {
	n := network(t, 4, nil, source(ofac), source(issuer))
	see(n, n.Validators, ofac, 1, listed("v"))
	see(n, n.Validators, issuer, 1, listed("v"))
	run(n, settle)
	require.Len(t, lookup(t, n, "v", 0).Matches, 2)
	see(n, n.Validators, issuer, 2)
	run(n, settle)
	res := lookup(t, n, "v", 0)
	require.Len(t, res.Matches, 1)
	require.Equal(t, ofac, res.Matches[0].Source)
	require.Len(t, res.Sources, 2)

	// Two records of one source stand by themselves too.
	other := listed("v")
	other.ID = "r-second"
	see(n, n.Validators, ofac, 2, listed("v"), other)
	run(n, settle)
	require.Len(t, lookup(t, n, "v", 0).Matches, 2)
	see(n, n.Validators, ofac, 3, other)
	run(n, settle)
	require.Equal(t, "r-second", lookup(t, n, "v", 0).Matches[0].Record)
}

func TestOldAndConflictingPublications(t *testing.T) {
	n := network(t, 4, nil, source(ofac))
	see(n, n.Validators, ofac, 5, listed("v"))
	run(n, settle)
	require.Equal(t, complete, status(t, n, ofac).Coverage)
	// Apply what was signed before the source changed its answer.
	see(n, n.Validators, ofac, 4)
	run(n, 1)
	before := status(t, n, ofac)

	// An older publication without v says nothing about the newer one.
	run(n, settle)
	require.Equal(t, before.Stored, status(t, n, ofac).Stored)
	require.Equal(t, before.LastComplete, status(t, n, ofac).LastComplete)
	run(n, 4)
	require.Equal(t, stale, status(t, n, ofac).Coverage)
	// The publisher changed the list and kept the number. The change cannot be
	// stored, but the stored list is not what is published any more.
	see(n, n.Validators, ofac, 5, listed("v"))
	run(n, 2)
	require.Equal(t, complete, status(t, n, ofac).Coverage)
	see(n, n.Validators, ofac, 5)
	run(n, 2)
	require.True(t, isListed(t, n, "v"))
	require.Equal(t, before.Stored, status(t, n, ofac).Stored)
	require.Equal(t, partial, status(t, n, ofac).Coverage)
	before = status(t, n, ofac)
	require.True(t, before.LastComplete.Updating)

	// Votes that validators craft for it are refused by the state as well.
	for name, r := range map[string]types.SourceReport{
		"old removal":      {Publication: 4, Changes: []types.Change{removal("v")}},
		"same publication": {Publication: 5, Changes: []types.Change{removal("v")}},
		"old confirmation": {Publication: 4, Complete: true, ConfirmedIndex: 1},
		"other index":      {Publication: 6, Complete: true, ConfirmedIndex: 2},
		"other network":    {Publication: 6, Changes: []types.Change{{Network: "eip155:5", Address: address("x"), Record: "x", Category: "c", Operation: 1}}},
		"future version":   {Publication: 6, Version: 2, Changes: []types.Change{removal("v")}},
	} {
		craft(t, n, r)
		run(n, settle)
		require.True(t, isListed(t, n, "v"), name)
		require.Equal(t, before.Stored, status(t, n, ofac).Stored, name)
		require.Equal(t, before.LastComplete, status(t, n, ofac).LastComplete, name)
	}
	craft(t, n, types.SourceReport{Publication: 6, Changes: []types.Change{removal("v")}})
	run(n, 4)
	require.False(t, isListed(t, n, "v"))
	require.EqualValues(t, 2, status(t, n, ofac).Stored.Index, "the same vote again has no effect")
	n.Replay()
}

func removal(wallet string) types.Change {
	return types.Change{Network: local, Address: address(wallet), Record: "r-" + wallet, Operation: types.Operation_OPERATION_REMOVE}
}

// craft makes every validator sign one report, whatever its source says.
func craft(t *testing.T, n *voteexttest.Network, r types.SourceReport) {
	r.Source, r.Version, r.Evidence = ofac, max(r.Version, 1), make([]byte, 32)
	data, err := (&types.WalletSlot{Reports: []types.SourceReport{r}}).Marshal()
	require.NoError(t, err)
	for _, v := range n.Validators {
		v.Forge = func(h int64, _ []byte) []byte {
			b, err := (&voteext.Envelope{Version: 1, Height: h, Slots: []voteext.SlotData{{Slot: voteext.SlotWallets, Version: 1, Data: data}}}).Marshal()
			require.NoError(t, err)
			return b
		}
	}
}

// Freshness needs a recent complete read, not just running validators.
func TestFreshness(t *testing.T) {
	n := network(t, 4, nil, source(ofac))
	see(n, n.Validators, ofac, 1, listed("v"))
	run(n, settle)
	first := status(t, n, ofac).LastComplete.AppliedHeight
	// The list does not change and is still read, so it stays fresh.
	for range 20 {
		see(n, n.Validators, ofac, 1, listed("v"))
		n.Next()
		require.Equal(t, complete, status(t, n, ofac).Coverage)
	}
	require.Greater(t, status(t, n, ofac).LastComplete.AppliedHeight, first)
	require.EqualValues(t, 1, status(t, n, ofac).Stored.Index)

	// The publisher is down. Its last answer counts for 60 seconds, which are
	// 12 blocks, and the last confirmation for 8 more.
	run(n, 25)
	require.Equal(t, stale, status(t, n, ofac).Coverage)
	require.True(t, isListed(t, n, "v"), "a match outlives the freshness")

	see(n, n.Validators, ofac, 1, listed("v"))
	run(n, 2)
	require.Equal(t, complete, status(t, n, ofac).Coverage)
}

func TestCoverage(t *testing.T) {
	shadow := source(issuer)
	shadow.Shadow = true
	n := network(t, 4, nil, source(ofac), shadow)
	see(n, n.Validators, ofac, 1, listed("v"))
	see(n, n.Validators, issuer, 1)
	run(n, settle)
	a := n.Validators[0].App
	q := keeper.NewQueryServerImpl(a.Lists)
	res, err := q.LookupWallet(a.Committed(t), &types.QueryLookupWalletRequest{Network: "eip155:5", Address: "0x" + strings.Repeat("11", 20)})
	require.NoError(t, err)
	require.Empty(t, res.Matches)
	require.Equal(t, types.Coverage_COVERAGE_UNSUPPORTED, res.Sources[0].Coverage)
	require.True(t, res.Sources[0].Simulated)

	// The same bytes on another network are another wallet.
	res, err = q.LookupWallet(a.Committed(t), &types.QueryLookupWalletRequest{Network: eth, Address: hex.EncodeToString(address("v"))})
	require.NoError(t, err)
	require.Empty(t, res.Matches)
	require.Equal(t, complete, res.Sources[1].Coverage)
	res, err = q.LookupWallet(a.Committed(t), &types.QueryLookupWalletRequest{Network: local, Address: sdk.AccAddress(address("v")).String()})
	require.NoError(t, err)
	require.Len(t, res.Matches, 1)

	for _, req := range []types.QueryLookupWalletRequest{
		{Network: eth}, {Address: "11"}, {Network: eth, Address: sdk.AccAddress(address("v")).String()}, {Network: local, Address: "11", Height: 99}, {Network: local, Address: "11", Height: -1},
	} {
		_, err = q.LookupWallet(a.Committed(t), &req)
		require.Error(t, err)
	}
}

// A new version, for instance after a change of the parser, ends completeness
// until validators confirm the list under it, even for the same publication.
func TestSourceChange(t *testing.T) {
	n := network(t, 4, nil, source(ofac))
	a := n.Validators[0].App
	see(n, n.Validators, ofac, 1, listed("v"))
	run(n, settle)
	set := func(authority string, change func(*types.Source)) uint32 {
		s := source(ofac)
		s.Version = 2
		change(&s)
		res := n.Next(a.Tx(t, &types.MsgSetSource{Authority: authority, Source: s}))
		return res.TxResults[len(res.TxResults)-1].Code
	}
	require.NotZero(t, set(sdk.AccAddress(address("stranger")).String(), func(*types.Source) {}))
	require.NotZero(t, set(voteexttest.Authority, func(s *types.Source) { s.Version = 1; s.Shadow = true }))
	require.NotZero(t, set(voteexttest.Authority, func(s *types.Source) { s.Networks = nil }))
	require.Equal(t, complete, status(t, n, ofac).Coverage)
	for _, v := range n.Validators {
		v.Observed.Observations.Lists = nil
	}
	require.Zero(t, set(voteexttest.Authority, func(*types.Source) {}))
	require.Equal(t, partial, status(t, n, ofac).Coverage)
	require.True(t, isListed(t, n, "v"))
	require.Zero(t, set(voteexttest.Authority, func(*types.Source) {}), "an exact repeat has no effect")

	see(n, n.Validators, ofac, 1, listed("w"))
	run(n, settle)
	require.True(t, isListed(t, n, "w"))
	require.False(t, isListed(t, n, "v"))
	require.Equal(t, complete, status(t, n, ofac).Coverage)
	n.Replay()
}

func TestAbstains(t *testing.T) {
	for name, change := range map[string]func(*observe.List){
		"other parser":       func(l *observe.List) { l.Parser = "test/2" },
		"read too long ago":  func(l *observe.List) { l.ReadAt -= 60 },
		"read in the future": func(l *observe.List) { l.ReadAt += 600 },
	} {
		n := network(t, 4, nil, source(ofac))
		see(n, n.Validators, ofac, 1, listed("v"))
		l := n.Validators[0].Observed.Lists[0]
		change(&l)
		for _, v := range n.Validators {
			v.Observed.Observations.Lists = []observe.List{l}
		}
		run(n, 2)
		require.EqualValues(t, 4, n.Tally().Last.Empty, name)
	}
	real := source(ofac)
	real.Simulated = false
	n := network(t, 4, nil, real)
	see(n, n.Validators, ofac, 1, listed("v"))
	run(n, 2)
	require.EqualValues(t, 4, n.Tally().Last.Empty, "a fixture must not feed a source that is taken for real")
}

// A list that the state cannot take is not stored in part, and the last one is
// not current any more.
func TestListThatCannotBeStored(t *testing.T) {
	bad := listed("w")
	bad.ID = "with space"
	for name, records := range map[string][]observe.Record{"bad record ID": {listed("v"), bad}, "too many": {listed("v"), listed("w"), listed("x")}} {
		n := network(t, 4, func(g *types.GenesisState) { g.Params.MaxListed = 2 }, source(ofac))
		see(n, n.Validators, ofac, 1, listed("v"))
		run(n, settle)
		require.Equal(t, complete, status(t, n, ofac).Coverage)
		see(n, n.Validators, ofac, 2, records...)
		run(n, 2)
		require.Equal(t, partial, status(t, n, ofac).Coverage, name)
		require.EqualValues(t, 1, status(t, n, ofac).Stored.Index, name)
		require.True(t, isListed(t, n, "v"))
	}
}

// Raising the limit takes effect at once.
func TestRaisedLimit(t *testing.T) {
	n := network(t, 4, func(g *types.GenesisState) { g.Params.MaxListed = 1 }, source(ofac))
	see(n, n.Validators, ofac, 1, listed("v"), listed("w"))
	run(n, 2)
	require.Zero(t, status(t, n, ofac).Stored.Index)
	a := n.Validators[0].App
	params := types.DefaultParams()
	params.LocalNetwork = local
	res := n.Next(a.Tx(t, &types.MsgUpdateParams{Authority: voteexttest.Authority, Params: params}))
	require.Zero(t, res.TxResults[len(res.TxResults)-1].Code)
	run(n, settle)
	require.EqualValues(t, 2, status(t, n, ofac).Stored.Listed)
}

// Several long lists arrive over many blocks, no slot is too large, and none
// of the sources waits for another to finish.
func TestLongLists(t *testing.T) {
	var sources []types.Source
	for i := range types.MaxSources {
		s := source(fmt.Sprintf("test/%s%d", strings.Repeat("s", 50), i))
		s.StaleAfterBlocks, s.MaxReadAgeSeconds = 1000, 100_000
		sources = append(sources, s)
	}
	n := network(t, 3, func(g *types.GenesisState) { g.Params.MaxChanges = 32 }, sources...)
	const each = 30
	for i, s := range sources {
		var records []observe.Record
		for j := range each {
			records = append(records, observe.Record{Network: local, Address: address(fmt.Sprint(i, j)), ID: strings.Repeat("r", 60) + fmt.Sprint(j), Category: strings.Repeat("c", 60)})
		}
		see(n, n.Validators, s.Id, 1, records...)
	}
	run(n, 12)
	for _, s := range sources {
		require.NotZero(t, status(t, n, s.Id).Stored.Index, "%s waits", s.Id)
	}
	run(n, 60)
	for _, s := range sources {
		got := status(t, n, s.Id)
		require.EqualValues(t, each, got.Stored.Listed)
		require.Equal(t, complete, got.Coverage)
	}
	require.EqualValues(t, 3, n.Tally().Last.Verified)

	// The query pages stay inside one source.
	a := n.Validators[0].App
	q := keeper.NewQueryServerImpl(a.Lists)
	count, key := 0, []byte(nil)
	for {
		res, err := q.Memberships(a.Committed(t), &types.QueryMembershipsRequest{Source: sources[3].Id, Pagination: &query.PageRequest{Key: key, Limit: 7}})
		require.NoError(t, err)
		require.LessOrEqual(t, len(res.Memberships), 7)
		for _, m := range res.Memberships {
			require.Equal(t, sources[3].Id, m.Source)
		}
		count += len(res.Memberships)
		if key = res.Pagination.NextKey; key == nil {
			break
		}
	}
	require.Equal(t, each, count)
}

// The stored list follows random publications exactly, and validators that
// read different things never bring in what fewer than two thirds saw.
func TestRandomPublications(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	for range 8 {
		n := network(t, 4+r.Intn(4), nil, source(ofac))
		honest := n.Validators[len(n.Validators)/3-boolInt(len(n.Validators)%3 == 0):]
		for publication := uint64(1); publication <= 6; publication++ {
			var records []observe.Record
			want := map[string]bool{}
			for i := range 12 {
				if r.Intn(2) == 0 {
					record := listed(fmt.Sprint(i))
					record.Category = []string{"sanctioned", "watch"}[r.Intn(2)]
					records, want[record.ID] = append(records, record), true
				}
			}
			see(n, honest, ofac, publication, records...)
			for _, liar := range n.Validators[:len(n.Validators)-len(honest)] {
				see(n, []*voteexttest.Validator{liar}, ofac, publication+uint64(r.Intn(3)), listed(fmt.Sprint(r.Intn(20))))
			}
			run(n, 4)
			for i := range 20 {
				require.Equal(t, want[fmt.Sprintf("r-%d", i)], isListed(t, n, fmt.Sprint(i)))
			}
			require.EqualValues(t, len(records), status(t, n, ofac).Stored.Listed)
			require.Equal(t, complete, status(t, n, ofac).Coverage)
		}
		n.Replay()
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestGenesis(t *testing.T) {
	n := network(t, 4, nil, source(ofac), source(issuer))
	see(n, n.Validators, issuer, 3, listed("x"))
	for p, records := range [][]observe.Record{{listed("v"), listed("w")}, {listed("w")}, {listed("v")}} {
		see(n, n.Validators, ofac, uint64(p+1), records...)
		run(n, settle)
	}
	a := n.Validators[0].App
	g, err := a.Lists.ExportGenesis(a.Committed(t))
	require.NoError(t, err)
	require.NoError(t, g.Validate())
	require.Len(t, g.Memberships, 6)

	empty := network(t, 1, nil)
	run(empty, 1)
	b := empty.Validators[0].App
	ctx := b.Committed(t).WithBlockHeight(n.Height)
	require.NoError(t, b.Lists.InitGenesis(ctx, *g))
	again, err := b.Lists.ExportGenesis(ctx)
	require.NoError(t, err)
	require.Equal(t, g, again)
	require.ErrorIs(t, b.Lists.InitGenesis(ctx.WithBlockHeight(2), *g), pledgeway.ErrState)

	for name, change := range map[string]func(*types.GenesisState){
		"no source":        func(g *types.GenesisState) { g.Sources = g.Sources[:1] },
		"source twice":     func(g *types.GenesisState) { g.Sources[1] = g.Sources[0] },
		"order":            func(g *types.GenesisState) { g.Memberships[0], g.Memberships[5] = g.Memberships[5], g.Memberships[0] },
		"repeat":           func(g *types.GenesisState) { g.Memberships[1] = g.Memberships[0] },
		"missing removal":  func(g *types.GenesisState) { g.Memberships = slices.Delete(g.Memberships, 2, 3) },
		"no evidence":      func(g *types.GenesisState) { g.Memberships[0].Evidence = nil },
		"power":            func(g *types.GenesisState) { g.Memberships[0].Power = 0 },
		"index":            func(g *types.GenesisState) { g.Indexes[0].Index++ },
		"listed":           func(g *types.GenesisState) { g.Indexes[0].Listed++ },
		"no index":         func(g *types.GenesisState) { g.Indexes = nil },
		"checkpoint index": func(g *types.GenesisState) { g.Checkpoints[0].Index = 99 },
		"checkpoint order": func(g *types.GenesisState) { g.Checkpoints[0], g.Checkpoints[1] = g.Checkpoints[1], g.Checkpoints[0] },
		"unmarked changes": func(g *types.GenesisState) {
			g.Checkpoints = g.Checkpoints[:len(g.Checkpoints)-1]
			g.Checkpoints[len(g.Checkpoints)-1].Updating = false
		},
		"checkpoint time": func(g *types.GenesisState) { g.Checkpoints[0].ConfirmedAt = 0 },
		"late checkpoint": func(g *types.GenesisState) { g.Checkpoints[0].AppliedHeight++ },
		"load of a complete list": func(g *types.GenesisState) {
			hash := make([]byte, 32)
			g.Loads = []types.Load{{Source: ofac, Version: 1, Publication: 9, Evidence: hash, Hash: hash, Next: hash, Remaining: 1, SignedHeight: 1, Power: 3, TotalPower: 4}}
		},
		"params": func(g *types.GenesisState) { g.Params.LocalNetwork = "here" },
	} {
		bad := types.GenesisState{
			Params: g.Params, Sources: slices.Clone(g.Sources), Memberships: slices.Clone(g.Memberships),
			Indexes: slices.Clone(g.Indexes), Checkpoints: slices.Clone(g.Checkpoints),
		}
		change(&bad)
		require.Error(t, bad.Validate(), name)
	}
}

// x/policy decides with the validators' list in place of its own feed.
func TestPolicyUsesTheList(t *testing.T) {
	shadow := source("test/shadow")
	shadow.Shadow = true
	for reporters, agreed := range map[int]bool{4: false, 5: true} {
		n := network(t, 7, nil, source(ofac), shadow)
		some := n.Validators[:reporters]
		watched := listed("watched")
		watched.Category = "watch"
		see(n, some, ofac, 1, listed("bad"), watched)
		see(n, some, shadow.Id, 1, listed("bad"))
		run(n, settle)
		g, err := n.Validators[0].App.Lists.ExportGenesis(n.Validators[0].App.Committed(t))
		require.NoError(t, err)

		keys := storetypes.NewKVStoreKeys(types.StoreKey, policy.StoreKey)
		ctx := testutil.DefaultContextWithKeys(keys, storetypes.NewTransientStoreKeys("t"), nil).
			WithBlockHeight(n.Height).WithBlockTime(voteexttest.Time(n.Height))
		cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
		lists := keeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[types.StoreKey]), voteexttest.Authority)
		require.NoError(t, lists.InitGenesis(ctx, *g))
		k := policykeeper.NewKeeper(cdc, runtime.NewKVStoreService(keys[policy.StoreKey]), voteexttest.Authority)
		k.SetWalletFeeds(lists.WalletFeeds(storedOnly{}))
		require.NoError(t, k.InitGenesis(ctx, *policy.DefaultGenesis()))
		owner := sdk.AccAddress(address("owner"))
		_, err = policykeeper.NewMsgServerImpl(k).CreateNamespace(ctx, &policy.MsgCreateNamespace{Owner: owner.String(), Name: "acme"})
		require.NoError(t, err)

		decide := func(ctx sdk.Context, recipient string, feeds ...string) policy.Decision {
			ctx, _ = ctx.CacheContext()
			require.NoError(t, k.ClaimScope(ctx, "acme/vault", owner))
			_, err := policykeeper.NewMsgServerImpl(k).SetRules(ctx, &policy.MsgSetRules{Signer: owner.String(), Rules: policy.Rules{
				Scope: "acme/vault", Admin: owner.String(), RequiredFeeds: feeds,
				Grants:  []policy.Grant{{Principal: owner.String(), Actions: []string{expected.ActionConsume}, MaxAmount: sdkmath.ZeroInt()}},
				Budgets: []policy.Budget{{Denom: "uusd", Capacity: sdkmath.NewInt(1000), RefillPerBlock: sdkmath.OneInt()}},
			}})
			require.NoError(t, err)
			d, err := k.Evaluate(ctx, policy.Action{
				Scope: "acme/vault", Action: expected.ActionConsume, Principal: owner.String(), Signer: owner.String(),
				Denom: "uusd", Amount: sdkmath.OneInt(), Recipient: sdk.AccAddress(address(recipient)).String(), Operation: "op",
			})
			require.NoError(t, err)
			return d
		}
		if !agreed {
			require.Equal(t, policy.Outcome_OUTCOME_HOLD, decide(ctx, "good", ofac).Outcome, "four of seven agree on nothing")
			require.Equal(t, policy.Outcome_OUTCOME_HOLD, decide(ctx, "bad", ofac).Outcome)
			continue
		}
		require.Equal(t, policy.Outcome_OUTCOME_ALLOW, decide(ctx, "good", ofac).Outcome)
		require.Equal(t, policy.Outcome_OUTCOME_DENY, decide(ctx, "bad", ofac).Outcome)
		require.Equal(t, policy.Outcome_OUTCOME_HOLD, decide(ctx, "watched", ofac).Outcome, "a category without a verdict means review")
		require.Equal(t, policy.Outcome_OUTCOME_HOLD, decide(ctx, "good", shadow.Id).Outcome, "a shadow source is never enough")
		require.Equal(t, policy.Outcome_OUTCOME_DENY, decide(ctx, "bad", shadow.Id).Outcome)
		require.Equal(t, policy.Outcome_OUTCOME_ALLOW, decide(ctx, "good", "own/feed").Outcome, "feeds of x/policy still answer")
		later := ctx.WithBlockHeight(n.Height + 20)
		require.Equal(t, policy.Outcome_OUTCOME_HOLD, decide(later, "good", ofac).Outcome)
		require.Equal(t, policy.Outcome_OUTCOME_DENY, decide(later, "bad", ofac).Outcome)
	}
}

// storedOnly stands for x/policy's own feeds.
type storedOnly struct{}

func (storedOnly) Lookup(_ sdk.Context, feed, _ string) (policy.Finding, error) {
	if feed != "own/feed" {
		return policy.Finding{}, pledgeway.ErrNotFound
	}
	return policy.Finding{Fresh: true}, nil
}
