package pledgeway_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmttypes "github.com/cometbft/cometbft/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	appparams "github.com/terra-money/core/v2/app/params"
	listkeeper "github.com/terra-money/core/v2/x/listoracle/keeper"
	listtypes "github.com/terra-money/core/v2/x/listoracle/types"
	policy "github.com/terra-money/core/v2/x/policy/types"
	pricetypes "github.com/terra-money/core/v2/x/priceoracle/types"
	"github.com/terra-money/core/v2/x/voteext/observe"
	voteext "github.com/terra-money/core/v2/x/voteext/types"
	"github.com/terra-money/core/v2/x/voteext/voteexttest"
)

const (
	eLocal = "cosmos:Pledgeway-1"
	eList  = "test/ofac"
)

func eFeed() pricetypes.Feed {
	return pricetypes.Feed{
		Id: "LUNA", Version: 1, Base: "LUNA", Quote: "USD", MinValue: sdkmath.NewInt(1), MaxValue: sdkmath.NewInt(1_000_000),
		MaxAgeSeconds: 60, MaxAheadSeconds: 5, StaleAfterBlocks: 4, StaleAfterSeconds: 30, ActivationHeight: 1, Source: "test", Simulated: true,
	}
}

func eSource() listtypes.Source {
	return listtypes.Source{
		Id: eList, Version: 1, Parser: "test/1", Networks: []string{eLocal},
		Verdicts:         []listtypes.CategoryVerdict{{Category: "sanctioned", Verdict: policy.Verdict_VERDICT_BLOCK}},
		StaleAfterBlocks: 40, ActivationHeight: 1, Simulated: true, MaxReadAgeSeconds: 60,
	}
}

// eAuthority signs the configuration. The SDK keeps the text of an address that
// it wrote once, also after the prefix changed, and voteexttest's own authority
// has the text from before New sets the prefix.
func eAuthority() string {
	appparams.RegisterAddressesConfig()
	return sdk.AccAddress("e-authority_________").String()
}

func eOracles(t *testing.T, powers []int64, feed pricetypes.Feed, source listtypes.Source) *voteexttest.Network {
	voteexttest.Authority = eAuthority()
	lists := listtypes.DefaultGenesis()
	lists.Params.LocalNetwork = eLocal
	lists.Sources = []listtypes.Source{source}
	return voteexttest.NewNetwork(t, voteexttest.Config{
		Powers: powers, EnableHeight: 1, Lists: lists,
		Prices: &pricetypes.GenesisState{Params: pricetypes.DefaultParams(), Feeds: []pricetypes.Feed{feed}},
	})
}

func eWallet(name string) sdk.AccAddress {
	b := sha256.Sum256([]byte(name))
	return b[:20]
}

func eQuote(price string, at int64) []observe.Quote {
	return []observe.Quote{{Source: "test", Base: "LUNA", Quote: "USD", Price: price, ObservedAt: at, Simulated: true}}
}

func eListed(n *voteexttest.Network, publication uint64, wallets ...string) []observe.List {
	l := observe.List{Source: eList, Parser: "test/1", Publication: publication, ReadAt: voteexttest.Time(n.Height + 1).Unix(), Simulated: true}
	for _, w := range wallets {
		l.Records = append(l.Records, observe.Record{Network: eLocal, Address: eWallet(w), ID: "r-" + w, Category: "sanctioned"})
	}
	slices.SortFunc(l.Records, func(a, b observe.Record) int { return bytes.Compare(a.Address, b.Address) })
	digest := sha256.Sum256(fmt.Append(nil, publication, l.Records))
	l.Digest = digest[:]
	return []observe.List{l}
}

func eFind(t *testing.T, n *voteexttest.Network, wallet string, after time.Duration) policy.Finding {
	a := n.Validators[0].App
	f, err := a.Lists.WalletFeeds(nil).Lookup(a.Committed(t).WithBlockTime(voteexttest.Time(n.Height).Add(after)), eList, eWallet(wallet).String())
	require.NoError(t, err)
	return f
}

func eNames(prefix string, n int) (out []string) {
	for i := range n {
		out = append(out, fmt.Sprint(prefix, i))
	}
	return out
}

// While a long new publication arrives in parts, a wallet that is on it and not
// stored yet is not reported as "not listed, and the list is current".
func TestEPartialRefreshIsNotCurrent(t *testing.T) {
	n := eOracles(t, []int64{10, 10, 10, 10}, eFeed(), eSource())
	see := func(publication uint64, wallets ...string) {
		for _, v := range n.Validators {
			v.Observed.Observations.Lists = eListed(n, publication, wallets...)
		}
	}
	see(1, "old")
	for range 4 {
		n.Next()
	}
	require.True(t, eFind(t, n, "new0", 0).Fresh)
	wallets := append(eNames("new", 120), "old")
	see(2, wallets...)
	gap, parts := 0, 0
	for range 30 {
		n.Next()
		stored, missing := 0, 0
		for _, w := range wallets[:120] {
			switch f := eFind(t, n, w, 0); {
			case f.Verdict == policy.Verdict_VERDICT_BLOCK:
				stored++
			case f.Fresh:
				missing++
			}
		}
		if stored > 0 && missing > 0 {
			parts++
			gap = max(gap, missing)
		}
	}
	require.Equal(t, policy.Verdict_VERDICT_BLOCK, eFind(t, n, "new119", 0).Verdict)
	require.Zero(t, gap, "in %d blocks of a half-applied publication, listed wallets counted as checked and clear", parts)
}

// A confirmation is evidence of the time when it was signed. After the chain
// stood still for days, it says nothing about today.
func TestEListAfterALongHalt(t *testing.T) {
	n := eOracles(t, []int64{10, 10, 10, 10}, eFeed(), eSource())
	for _, v := range n.Validators {
		v.Observed.Observations.Lists = eListed(n, 1, "old")
		v.Observed.Observations.Quotes = eQuote("100", voteexttest.Time(1).Unix())
	}
	for range 4 {
		n.Next()
	}
	require.True(t, eFind(t, n, "someone", 0).Fresh)
	a := n.Validators[0].App
	_, state, err := a.Prices.Price(a.Committed(t).WithBlockTime(voteexttest.Time(n.Height).Add(72*time.Hour)), "LUNA")
	require.NoError(t, err)
	require.Equal(t, pricetypes.PriceState_PRICE_STATE_STALE, state, "a price notices the halt")
	require.False(t, eFind(t, n, "someone", 72*time.Hour).Fresh, "the list was last confirmed three days ago")
}

// One wrong publication number, such as a publisher's typing error in a date,
// must not end the source for good.
func TestEPublicationFromTheFuture(t *testing.T) {
	n := eOracles(t, []int64{10, 10, 10, 10}, eFeed(), eSource())
	see := func(publication uint64, wallets ...string) {
		for _, v := range n.Validators {
			v.Observed.Observations.Lists = eListed(n, publication, wallets...)
		}
		for range 4 {
			n.Next()
		}
	}
	see(20260101, "a")
	see(20620102, "a", "b")
	see(20260103, "a", "b", "c")
	require.NotEqual(t, policy.Verdict_VERDICT_BLOCK, eFind(t, n, "c", 0).Verdict, "the wrong number holds up the next publication")
	// Governance accepts the corrected publication under a new version.
	s := eSource()
	s.Version = 2
	a := n.Validators[0].App
	res := n.Next(a.Tx(t, &listtypes.MsgSetSource{Authority: voteexttest.Authority, Source: s}))
	require.Zero(t, res.TxResults[len(res.TxResults)-1].Code)
	see(20260103, "a", "b", "c")
	require.Equal(t, policy.Verdict_VERDICT_BLOCK, eFind(t, n, "c", 0).Verdict, "a new version cannot recover the source either")
}

// The price in force does not go back to an older observation than it had.
func TestEObservationTimeDoesNotGoBack(t *testing.T) {
	n := eOracles(t, []int64{10, 10, 10, 10}, eFeed(), eSource())
	last := int64(0)
	for h := int64(1); h <= 12; h++ {
		for i, v := range n.Validators {
			at := voteexttest.Time(h).Unix()
			if h > 6 && i > 0 {
				// Their sidecar restarts from a cache that is 40 seconds old.
				at -= 40
			}
			v.Observed.Observations.Quotes = eQuote(fmt.Sprint(100+h), at)
		}
		n.Next()
		a := n.Validators[0].App
		p, _, err := a.Prices.Price(a.Committed(t).WithBlockTime(voteexttest.Time(n.Height)), "LUNA")
		require.NoError(t, err)
		require.GreaterOrEqual(t, p.ObservedAt, last, "height %d replaced a newer observation with an older one", h)
		last = p.ObservedAt
	}
}

// eForge encodes an envelope with these slots.
func eForge(t *testing.T, height int64, slots ...voteext.SlotData) []byte {
	b, err := (&voteext.Envelope{Version: 1, Height: height, Slots: slots}).Marshal()
	require.NoError(t, err)
	return b
}

// Validators with less than a third of the power work together, know what the
// others say, and also propose blocks. They may stop an update, and nothing
// else.
func TestEColludingMinority(t *testing.T) {
	counts := map[string]int{}
	for seed := range int64(25) {
		r := rand.New(rand.NewSource(seed))
		powers := make([]int64, 4+r.Intn(6))
		total := int64(0)
		for i := range powers {
			powers[i] = 1 + r.Int63n(100)
			total += powers[i]
		}
		bad, badPower := map[int]bool{}, int64(0)
		for _, i := range r.Perm(len(powers)) {
			if (badPower+powers[i])*3 < total {
				bad[i], badPower = true, badPower+powers[i]
			}
		}
		n := eOracles(t, powers, eFeed(), eSource())
		var past [][]byte
		evil := map[string]bool{}
		for i := range bad {
			evil[string(n.Validators[i].Address())] = true
			n.Validators[i].Forge = func(h int64, honest []byte) []byte {
				past = append(past, honest)
				counts["forged"]++
				switch r.Intn(8) {
				case 0:
					return past[r.Intn(len(past))]
				case 1:
					return nil
				case 2:
					b := make([]byte, r.Intn(voteext.MaxExtensionBytes*2))
					r.Read(b)
					return b
				}
				value := []int64{1, 1_000_000, 100, 90, 110}[r.Intn(5)]
				prices, err := (&pricetypes.PriceSlot{Reports: []pricetypes.Report{{
					Feed: "LUNA", Version: 1, Value: sdkmath.NewInt(value), ObservedAt: voteexttest.Time(h).Unix() + int64(r.Intn(80)) - 65,
				}}}).Marshal()
				require.NoError(t, err)
				report := listtypes.SourceReport{Source: eList, Version: 1, Publication: 2 + uint64(r.Intn(5)), Evidence: make([]byte, 32)}
				if r.Intn(2) == 0 {
					report.Complete, report.ConfirmedIndex = true, uint64(r.Intn(3))
				} else {
					report.Changes = []listtypes.Change{{Network: eLocal, Address: eWallet("victim"), Record: "x", Category: "sanctioned", Operation: listtypes.Operation_OPERATION_ADD}}
				}
				wallets, err := (&listtypes.WalletSlot{Reports: []listtypes.SourceReport{report}}).Marshal()
				require.NoError(t, err)
				return eForge(t, h, voteext.SlotData{Slot: voteext.SlotPrices, Version: 1, Data: prices}, voteext.SlotData{Slot: voteext.SlotWallets, Version: 1, Data: wallets})
			}
		}
		n.Tamper = func(proposer *voteexttest.Validator, txs [][]byte) [][]byte {
			if !evil[string(proposer.Address())] || len(txs) == 0 || !voteext.IsCommitted(txs[0]) {
				return txs
			}
			c, err := voteext.DecodeCommitted(txs[0], len(powers))
			require.NoError(t, err)
			switch r.Intn(5) {
			case 0:
				counts["dropped"]++
				return txs[1:]
			case 1:
				// It leaves out the votes that it does not like.
				counts["omitted"]++
				for i := range c.Votes {
					if r.Intn(2) == 0 {
						c.Votes[i] = voteext.CommittedExtension{}
					}
				}
			case 2:
				counts["swapped"]++
				i, j := r.Intn(len(c.Votes)), r.Intn(len(c.Votes))
				c.Votes[i], c.Votes[j] = c.Votes[j], c.Votes[i]
			case 3:
				counts["replayed"]++
				old := n.Blocks[r.Intn(len(n.Blocks))].Txs
				if len(old) > 0 {
					return append([][]byte{old[0]}, txs[1:]...)
				}
			case 4:
				counts["doubled"]++
				return append([][]byte{txs[0]}, txs...)
			}
			tx, err := voteext.EncodeCommitted(c)
			require.NoError(t, err)
			return append([][]byte{tx}, txs[1:]...)
		}
		type said struct{ low, high, first, last int64 }
		honest := map[int64]said{}
		for h := int64(1); h <= 25; h++ {
			s := said{low: 1 << 60, first: 1 << 60}
			for i, v := range n.Validators {
				value, at := 95+r.Int63n(11), voteexttest.Time(h).Unix()-r.Int63n(20)
				v.Observed.Observations = observe.Observations{Quotes: eQuote(fmt.Sprint(value), at), Lists: eListed(n, 1, "listed")}
				if !bad[i] {
					s = said{min(s.low, value), max(s.high, value), min(s.first, at), max(s.last, at)}
				}
			}
			honest[h] = s
			n.Next()
			a := n.Validators[0].App
			ctx := a.Committed(t).WithBlockTime(voteexttest.Time(n.Height))
			p, state, err := a.Prices.Price(ctx, "LUNA")
			require.NoError(t, err)
			if state == pricetypes.PriceState_PRICE_STATE_FRESH {
				counts["fresh"]++
			}
			if p.AppliedHeight == h {
				counts["updates"]++
				range_ := honest[p.SignedHeight]
				require.True(t, p.Value.Int64() >= range_.low && p.Value.Int64() <= range_.high, "seed %d: price %s is outside %v", seed, p.Value, range_)
				require.True(t, p.ObservedAt >= range_.first && p.ObservedAt <= range_.last, "seed %d: time %d is outside %v", seed, p.ObservedAt, range_)
				require.Greater(t, p.Power*3, p.TotalPower*2)
			}
			require.Equal(t, policy.Verdict_VERDICT_UNSPECIFIED, eFind(t, n, "victim", 0).Verdict)
			last, err := listkeeper.NewQueryServerImpl(a.Lists).GetSourceStatus(ctx, &listtypes.QueryGetSourceStatusRequest{Source: eList})
			require.NoError(t, err)
			require.LessOrEqual(t, last.Stored.Index, uint64(1))
			if last.LastComplete != nil {
				require.EqualValues(t, 1, last.LastComplete.Publication)
			}
		}
		counts["refused"] += n.Refused
		n.Replay()
	}
	t.Log(counts)
	for _, k := range []string{"dropped", "omitted", "swapped", "replayed", "doubled", "refused", "updates", "fresh"} {
		require.NotZero(t, counts[k], k)
	}
}

// Validators with exactly a third can stop updates. They cannot make the last
// price look younger than it is.
func TestEThirdCannotKeepAPriceFresh(t *testing.T) {
	n := eOracles(t, []int64{10, 10, 10}, eFeed(), eSource())
	for h := int64(1); h <= 2; h++ {
		for _, v := range n.Validators {
			v.Observed.Observations.Quotes = eQuote("100", voteexttest.Time(h).Unix())
		}
		n.Next()
	}
	n.Next()
	n.Validators[0].Forge = func(int64, []byte) []byte { return nil }
	states := []string{}
	for range 6 {
		h := n.Height + 1
		for _, v := range n.Validators {
			v.Observed.Observations.Quotes = eQuote("50", voteexttest.Time(h).Unix())
		}
		n.Next()
		a := n.Validators[0].App
		p, state, err := a.Prices.Price(a.Committed(t).WithBlockTime(voteexttest.Time(n.Height)), "LUNA")
		require.NoError(t, err)
		require.Equal(t, "100", strings.TrimSpace(p.Value.String()))
		states = append(states, state.String())
	}
	require.Equal(t, pricetypes.PriceState_PRICE_STATE_STALE.String(), states[len(states)-1])
	require.Equal(t, hex.EncodeToString(n.Validators[0].App.LastCommitID().Hash), hex.EncodeToString(n.Replay().LastCommitID().Hash))
}

// A feed that allows no clock difference gets no price, because the time of a
// block is the median of the votes before it and so always behind.
func TestENoClockAllowance(t *testing.T) {
	f := eFeed()
	f.MaxAheadSeconds = 0
	if f.Validate() != nil {
		return
	}
	n := eOracles(t, []int64{10, 10, 10, 10}, f, eSource())
	for range 4 {
		for _, v := range n.Validators {
			// The quote is as new as the vote, one second after the block time.
			v.Observed.Observations.Quotes = eQuote("100", voteexttest.Time(n.Height+1).Unix()+1)
		}
		n.Next()
	}
	a := n.Validators[0].App
	_, state, err := a.Prices.Price(a.Committed(t).WithBlockTime(voteexttest.Time(n.Height)), "LUNA")
	require.NoError(t, err)
	require.Equal(t, pricetypes.PriceState_PRICE_STATE_FRESH, state, "the feed is valid and can never have a price while the readers are quick")
}

// A list as long as the limit allows arrives in parts. How many blocks that
// takes, and how long a validator works for each of them at the end.
func TestELongListTakesItsTime(t *testing.T) {
	n := eOracles(t, []int64{10}, eFeed(), eSource())
	size := int(listtypes.DefaultParams().MaxListed)
	wallets := eNames("w", size)
	list := eListed(n, 1, wallets...)
	var slowest, last time.Duration
	n.Next()
	blocks := 0
	for ; blocks < 2000 && !eFind(t, n, wallets[0], 0).Fresh; blocks++ {
		list[0].ReadAt = voteexttest.Time(n.Height + 1).Unix()
		n.Validators[0].Observed.Observations.Lists = list
		start := time.Now()
		n.Next()
		last = time.Since(start)
		slowest = max(slowest, last)
	}
	t.Logf("%d wallets took %d blocks, the slowest %s and the last %s", size, blocks, slowest, last)
	require.Less(t, slowest, 2*time.Second)
	for _, w := range wallets {
		require.Equal(t, policy.Verdict_VERDICT_BLOCK, eFind(t, n, w, 0).Verdict)
	}
}

// Every validator really signed the observations that the proposer shows, but
// for another chain, height or round. The block is refused and no price moves.
func TestEObservationsSignedForSomethingElse(t *testing.T) {
	for name, c := range map[string]struct {
		chain         string
		height, round int64
		counts        bool
	}{
		"this chain":     {chain: voteexttest.ChainID, counts: true},
		"another chain":  {chain: "Pledgeway-1"},
		"no chain":       {},
		"another height": {chain: voteexttest.ChainID, height: -1},
		"another round":  {chain: voteexttest.ChainID, round: 1},
	} {
		n := eOracles(t, []int64{10, 10, 10, 10}, eFeed(), eSource())
		keys := map[string]*voteexttest.Validator{}
		for _, v := range n.Validators {
			keys[string(v.Address())] = v
			v.Observed.Observations.Quotes = eQuote("100", voteexttest.Time(1).Unix())
		}
		n.Next()
		order := slices.Clone(n.Validators)
		slices.SortFunc(order, func(a, b *voteexttest.Validator) int { return bytes.Compare(a.Address(), b.Address()) })
		n.Tamper = func(_ *voteexttest.Validator, txs [][]byte) [][]byte {
			prices, err := (&pricetypes.PriceSlot{Reports: []pricetypes.Report{{Feed: "LUNA", Version: 1, Value: sdkmath.NewInt(777), ObservedAt: voteexttest.Time(1).Unix()}}}).Marshal()
			require.NoError(t, err)
			data := eForge(t, 1, voteext.SlotData{Slot: voteext.SlotPrices, Version: 1, Data: prices})
			shown, err := voteext.DecodeCommitted(txs[0], len(order))
			require.NoError(t, err)
			for i, v := range order {
				sig, err := v.Key.Sign(cmttypes.VoteExtensionSignBytes(c.chain, &cmtproto.Vote{
					Type: cmtproto.PrecommitType, Height: 1 + c.height, Round: int32(c.round), Extension: data,
				}))
				require.NoError(t, err)
				shown.Votes[i] = voteext.CommittedExtension{Extension: data, Signature: sig}
			}
			tx, err := voteext.EncodeCommitted(shown)
			require.NoError(t, err)
			return append([][]byte{tx}, txs[1:]...)
		}
		if !c.counts {
			honest := n.Tamper
			n.Tamper = func(p *voteexttest.Validator, txs [][]byte) [][]byte {
				// The next proposer is honest, or the height would never end.
				defer func() { n.Tamper = nil }()
				return honest(p, txs)
			}
		}
		n.Next()
		a := n.Validators[0].App
		p, _, err := a.Prices.Price(a.Committed(t), "LUNA")
		require.NoError(t, err)
		require.Equal(t, c.counts, p.Value.Int64() == 777, name)
		require.Equal(t, c.counts, n.Refused == 0, name)
	}
}
