package types_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/obligations/types"
)

func share(bps uint32) types.Tier   { return types.Tier{Bps: bps, Fixed: sdkmath.ZeroInt()} }
func fixed(amount int64) types.Tier { return types.Tier{Fixed: sdkmath.NewInt(amount)} }
func account(name string) string    { return sdk.AccAddress(bytes.Repeat([]byte(name[:1]), 20)).String() }
func ints(due []sdkmath.Int) (v []int64) {
	for _, d := range due {
		v = append(v, d.Int64())
	}
	return v
}

func TestDueExamples(t *testing.T) {
	rest := share(0)
	for _, c := range []struct {
		tiers     []types.Tier
		collected int64
		want      []int64
	}{
		{[]types.Tier{rest}, 100_000, []int64{100_000}},
		{[]types.Tier{share(100), rest}, 100_000, []int64{1_000, 99_000}},
		{[]types.Tier{share(250), rest}, 12_345, []int64{308, 12_037}},
		{[]types.Tier{share(100), fixed(96_000), rest}, 100_000, []int64{1_000, 96_000, 3_000}},
		{[]types.Tier{share(100), fixed(96_000), rest}, 50_000, []int64{500, 49_500, 0}},
		// The share is of everything collected, but the fixed tier comes first.
		{[]types.Tier{fixed(90), share(5_000), rest}, 100, []int64{90, 10, 0}},
		{[]types.Tier{share(5_000), share(5_000), rest}, 101, []int64{50, 51, 0}},
		{[]types.Tier{share(100), rest}, 0, []int64{0, 0}},
	} {
		require.Equal(t, c.want, ints(types.Due(c.tiers, sdkmath.NewInt(c.collected))))
	}
}

// One more unit collected always goes to exactly one tier.
func TestDueNeverFalls(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	waterfalls := [][]types.Tier{
		{share(5_000), share(4_000), share(0)}, {share(3_333), share(3_333), share(3_334), share(0)},
		{share(1), fixed(777), share(9_998), share(1), share(0)},
	}
	for range 60 {
		var tiers []types.Tier
		left := 10_000
		for range r.Intn(6) {
			if bps := r.Intn(left + 1); bps > 0 && r.Intn(3) > 0 {
				tiers, left = append(tiers, share(uint32(bps))), left-bps
			} else {
				tiers = append(tiers, fixed(1+r.Int63n(3_000)))
			}
		}
		waterfalls = append(waterfalls, append(tiers, share(0)))
	}
	for _, tiers := range waterfalls {
		before := ints(types.Due(tiers, sdkmath.ZeroInt()))
		for collected := int64(1); collected <= 11_000; collected++ {
			now, grew := ints(types.Due(tiers, sdkmath.NewInt(collected))), int64(0)
			for i := range now {
				if now[i] < before[i] {
					t.Fatalf("tier %d of %v fell from %d to %d at %d", i, tiers, before[i], now[i], collected)
				}
				grew += now[i] - before[i]
			}
			if grew != 1 {
				t.Fatalf("%v shared out %d of one unit at %d", tiers, grew, collected)
			}
			before = now
		}
	}
	// The largest amounts do not overflow.
	types.Due(waterfalls[1], types.MaxAmount.MulRaw(1<<40))
}

func goodTerms() types.Terms {
	return types.Terms{
		Supplier: account("supplier"), Funder: account("funder"), Servicer: account("collector"), Resolver: account("resolver"),
		BuyerIssuer: "ns/buyer", ServicerIssuer: "ns/servicer", Currency: "USD", Face: sdkmath.NewInt(100_000),
		SettlementDenom: "utest", Advance: sdkmath.NewInt(95_000), DueUnixTime: 1_800_000_000, TermsHash: make([]byte, 32),
		WaterfallVersion: 1, Waterfall: []types.Tier{{Recipient: account("funder"), Label: "funder"}}, SameUnit: true,
	}
}

// The commitment is rebuilt here from the rule in the proto comment, the way
// a client in another language would.
func TestCommitmentRule(t *testing.T) {
	terms := goodTerms()
	field := func(n int, b []byte) []byte {
		out := binary.AppendUvarint(nil, uint64(n<<3|2))
		return append(binary.AppendUvarint(out, uint64(len(b))), b...)
	}
	number := func(n int, v uint64) []byte {
		return binary.AppendUvarint(binary.AppendUvarint(nil, uint64(n<<3)), v)
	}
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	tier := join(field(1, []byte(terms.Waterfall[0].Recipient)), field(3, []byte("0")), field(4, []byte("funder")))
	encoded := join(
		field(1, []byte(terms.Supplier)), field(2, []byte(terms.Funder)), field(3, []byte(terms.Servicer)), field(4, []byte(terms.Resolver)),
		field(5, []byte("ns/buyer")), field(6, []byte("ns/servicer")), field(7, []byte("USD")), field(8, []byte("100000")),
		field(9, []byte("utest")), field(10, []byte("95000")), number(11, 1_800_000_000), field(12, make([]byte, 32)),
		number(13, 1), field(14, tier), number(15, 1))
	want := sha256.Sum256(join([]byte("pledge.obligations.v1.Terms\x00"), field(1, []byte("Pledgeway-1")), field(2, []byte("ns/R1")), field(3, encoded)))

	got, err := terms.Commitment("Pledgeway-1", "ns/R1")
	require.NoError(t, err)
	require.Equal(t, want[:], got)
	for _, other := range [][2]string{{"Pledgeway-2", "ns/R1"}, {"Pledgeway-1", "ns/R2"}} {
		c, err := terms.Commitment(other[0], other[1])
		require.NoError(t, err)
		require.NotEqual(t, got, c)
	}
}

func TestTermsValidate(t *testing.T) {
	require.NoError(t, goodTerms().Normalize().Validate("ns/R1"))
	for name, change := range map[string]func(*types.Terms){
		"supplier funds itself": func(t *types.Terms) { t.Funder = t.Supplier },
		"supplier resolves":     func(t *types.Terms) { t.Resolver = t.Supplier },
		"no servicer":           func(t *types.Terms) { t.Servicer = "" },
		"issuer elsewhere":      func(t *types.Terms) { t.BuyerIssuer = "other/buyer" },
		"no currency":           func(t *types.Terms) { t.Currency = "" },
		"bad denom":             func(t *types.Terms) { t.SettlementDenom = "!" },
		"no face":               func(t *types.Terms) { t.Face = sdkmath.Int{} },
		"huge face":             func(t *types.Terms) { t.Face = types.MaxAmount.AddRaw(1) },
		"zero advance":          func(t *types.Terms) { t.Advance = sdkmath.ZeroInt() },
		"advance over face":     func(t *types.Terms) { t.Advance = sdkmath.NewInt(100_001) },
		"no due date":           func(t *types.Terms) { t.DueUnixTime = 0 },
		"short hash":            func(t *types.Terms) { t.TermsHash = []byte{1} },
		"no version":            func(t *types.Terms) { t.WaterfallVersion = 0 },
		"no waterfall":          func(t *types.Terms) { t.Waterfall = nil },
		"last tier has a share": func(t *types.Terms) { t.Waterfall[0].Bps = 1 },
		"two remainder tiers":   func(t *types.Terms) { t.Waterfall = append(t.Waterfall, t.Waterfall[0]) },
		"share and fixed": func(t *types.Terms) {
			x := t.Waterfall[0]
			x.Bps, x.Fixed = 1, sdkmath.OneInt()
			t.Waterfall = append([]types.Tier{x}, t.Waterfall...)
		},
		"negative fixed": func(t *types.Terms) {
			x := t.Waterfall[0]
			x.Fixed = sdkmath.NewInt(-1)
			t.Waterfall = append([]types.Tier{x}, t.Waterfall...)
		},
		"over 10000 basis points": func(t *types.Terms) {
			x := t.Waterfall[0]
			x.Bps = 5_001
			t.Waterfall = append([]types.Tier{x, x}, t.Waterfall...)
		},
		"basis points that wrap": func(t *types.Terms) {
			x := t.Waterfall[0]
			x.Bps = 1 << 31
			t.Waterfall = append([]types.Tier{x, x}, t.Waterfall...)
		},
	} {
		terms := goodTerms()
		change(&terms)
		require.Error(t, terms.Normalize().Validate("ns/R1"), name)
	}
	// Different units cannot be compared, so the advance may be the larger.
	terms := goodTerms()
	terms.SameUnit, terms.Advance = false, sdkmath.NewInt(200_000)
	require.NoError(t, terms.Normalize().Validate("ns/R1"))
}

func TestServicingFee(t *testing.T) {
	p := types.DefaultParams()
	require.NoError(t, p.Validate())
	require.Equal(t, types.CommunityPoolAddress().String(), p.ServicingFeeRecipient)
	require.Zero(t, p.ServicingFeeBps)
	p.ServicingFeeBps, p.ServicingFeeRecipient = 100, account("treasury")
	require.NoError(t, p.Validate())
	terms := goodTerms()
	require.Error(t, terms.ValidateNew(p))
	fee := types.Tier{Recipient: account("treasury"), Bps: 100}
	terms.Waterfall = append([]types.Tier{fee}, terms.Waterfall...)
	require.NoError(t, terms.ValidateNew(p))
	for _, change := range []func(*types.Tier){func(t *types.Tier) { t.Bps = 99 }, func(t *types.Tier) { t.Recipient = account("funder") }} {
		bad := fee
		change(&bad)
		terms.Waterfall[0] = bad
		require.Error(t, terms.ValidateNew(p))
	}
	p.ServicingFeeRecipient = ""
	require.Error(t, p.Validate())
}

func TestFoldRefusesABrokenJournal(t *testing.T) {
	terms := goodTerms()
	n := sdkmath.NewInt
	entry := func(seq uint64, kind types.EntryKind, unit string, amount, settled int64, ref string) types.JournalEntry {
		return types.JournalEntry{Obligation: "ns/R1", Sequence: seq, Kind: kind, Unit: unit, Amount: n(amount), SettlementAmount: n(settled), Reference: ref}
	}
	good := []types.JournalEntry{
		entry(1, types.EntryKind_ENTRY_KIND_OPENED, "", 0, 0, ""), entry(2, types.EntryKind_ENTRY_KIND_APPROVED, "", 0, 0, "a"),
		entry(3, types.EntryKind_ENTRY_KIND_FUNDED, "utest", 95_000, 0, "a"), entry(4, types.EntryKind_ENTRY_KIND_COLLECTED, "USD", 60_000, 60_000, "r"),
		entry(5, types.EntryKind_ENTRY_KIND_REMITTED, "utest", 1_000, 0, "t"), entry(6, types.EntryKind_ENTRY_KIND_REVERSED, "USD", -60_000, -60_000, "4"),
	}
	totals, err := types.Fold(terms, good)
	require.NoError(t, err)
	require.Equal(t, "0 1000", totals.Cleared.String()+" "+totals.Paid[0].String())
	for name, change := range map[string]func([]types.JournalEntry) []types.JournalEntry{
		"gap": func(e []types.JournalEntry) []types.JournalEntry { e[4].Sequence = 9; return e },
		"funded unapproved": func(e []types.JournalEntry) []types.JournalEntry {
			e[1].Kind = types.EntryKind_ENTRY_KIND_EXCEPTION
			return e
		},
		"wrong advance":    func(e []types.JournalEntry) []types.JournalEntry { e[2].Amount = n(94_999); return e },
		"wrong unit":       func(e []types.JournalEntry) []types.JournalEntry { e[3].Unit = "utest"; return e },
		"unequal reversal": func(e []types.JournalEntry) []types.JournalEntry { e[5].Amount = n(-1); return e },
		"reversed twice": func(e []types.JournalEntry) []types.JournalEntry {
			again := e[5]
			again.Sequence = 7
			return append(e, again)
		},
		"reversed a payment": func(e []types.JournalEntry) []types.JournalEntry { e[5].Reference = "5"; return e },
		"resolved nothing": func(e []types.JournalEntry) []types.JournalEntry {
			e[5].Kind = types.EntryKind_ENTRY_KIND_RESOLVED
			return e
		},
		"paid an unknown tier": func(e []types.JournalEntry) []types.JournalEntry { e[4].Tier = 1; return e },
	} {
		_, err := types.Fold(terms, change(append([]types.JournalEntry(nil), good...)))
		require.Error(t, err, name)
	}
}
