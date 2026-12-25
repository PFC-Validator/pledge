package types_test

import (
	"encoding/json"
	"math/rand/v2"
	"os"
	"strings"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/alliancelp/testutil"
	liquidity "github.com/terra-money/core/v2/x/liquidity/types"
	"github.com/terra-money/core/v2/x/scoring/types"
)

func dec(s string) sdkmath.LegacyDec { return sdkmath.LegacyMustNewDecFromStr(s) }

func ptr(s string) *sdkmath.LegacyDec {
	v := dec(s)
	return &v
}

func TestMarks(t *testing.T) {
	more := types.Criterion{Floor: dec("0.90"), Target: dec("1")}
	less := types.Criterion{Floor: dec("0.10"), Target: dec("0.05")}
	for _, c := range []struct {
		x     types.Criterion
		value string
		want  uint32
	}{
		{more, "0", 0}, {more, "0.9", 0}, {more, "0.95", 5_000}, {more, "0.999999999999999999", 9_999}, {more, "1", 10_000}, {more, "2", 10_000},
		{less, "1", 0}, {less, "0.1", 0}, {less, "0.0625", 7_500}, {less, "0.05", 10_000}, {less, "0", 10_000},
	} {
		require.Equal(t, c.want, c.x.Bps(dec(c.value)), "%s from %s to %s", c.value, c.x.Floor, c.x.Target)
	}
}

func card() types.Scorecard {
	return types.Scorecard{
		Id: "validators", Kind: types.Kind_KIND_VALIDATORS, LookbackPeriods: 7, MinPeriods: 1, NeutralBps: 5_000,
		Criteria: []types.Criterion{
			{Metric: types.Metric_METRIC_SIGNING, Floor: dec("0.9"), Target: dec("1"), AtLeast: ptr("0.8"), WeightBps: 6_000, MinWeightBps: 5_000, MaxWeightBps: 9_000},
			{Metric: types.Metric_METRIC_GOVERNANCE, Floor: dec("0"), Target: dec("1"), WeightBps: 3_000, MaxWeightBps: 4_000},
			{Metric: types.Metric_METRIC_COMMISSION, Floor: dec("0.2"), Target: dec("0"), AtMost: ptr("0.1"), WeightBps: 1_000, MaxWeightBps: 10_000},
		},
	}
}

func TestEvaluate(t *testing.T) {
	score := func(refused string, values map[types.Metric]string) types.Score {
		return card().Evaluate("x", refused, func(m types.Metric) *sdkmath.LegacyDec {
			if v, ok := values[m]; ok {
				return ptr(v)
			}
			return nil
		})
	}
	full := map[types.Metric]string{types.Metric_METRIC_SIGNING: "0.95", types.Metric_METRIC_GOVERNANCE: "1", types.Metric_METRIC_COMMISSION: "0.05"}
	s := score("", full)
	// 0.6*5000 + 0.3*10000 + 0.1*7500
	require.Equal(t, uint32(6_750), s.Score)
	require.Len(t, s.Marks, 3)
	// Nothing to vote on is worth the neutral mark, and no refusal.
	delete(full, types.Metric_METRIC_GOVERNANCE)
	require.Equal(t, uint32(5_250), score("", full).Score)
	// A limit takes the score away, whatever the rest is. So does a limit on
	// something that nobody measured.
	full[types.Metric_METRIC_SIGNING] = "0.79"
	require.Zero(t, score("", full).Score)
	require.Contains(t, score("", full).Refused, "METRIC_SIGNING is below")
	full[types.Metric_METRIC_SIGNING] = "1"
	full[types.Metric_METRIC_COMMISSION] = "0.100000000000000001"
	require.Contains(t, score("", full).Refused, "METRIC_COMMISSION is above")
	delete(full, types.Metric_METRIC_COMMISSION)
	require.Contains(t, score("", full).Refused, "no history")
	s = score("jailed", full)
	require.Equal(t, "jailed", s.Refused)
	require.Zero(t, s.Score)
}

func TestScorecardRefusals(t *testing.T) {
	require.NoError(t, card().Validate(types.DefaultParams()))
	for name, spoil := range map[string]func(*types.Scorecard){
		"id":              func(c *types.Scorecard) { c.Id = "a/b" },
		"no criteria":     func(c *types.Scorecard) { c.Criteria = nil },
		"a pool's metric": func(c *types.Scorecard) { c.Kind = types.Kind_KIND_POOLS },
		"no kind":         func(c *types.Scorecard) { c.Kind = 0 },
		"order":           func(c *types.Scorecard) { c.Criteria[0], c.Criteria[1] = c.Criteria[1], c.Criteria[0] },
		"twice":           func(c *types.Scorecard) { c.Criteria[1] = c.Criteria[0] },
		"sum":             func(c *types.Scorecard) { c.Criteria[0].WeightBps++ },
		"band":            func(c *types.Scorecard) { c.Criteria[0].MinWeightBps = 6_001 },
		"no band":         func(c *types.Scorecard) { c.Criteria[0].MaxWeightBps = 10_001 },
		"flat":            func(c *types.Scorecard) { c.Criteria[0].Floor = c.Criteria[0].Target },
		"negative":        func(c *types.Scorecard) { c.Criteria[0].Floor = dec("-1") },
		"missing":         func(c *types.Scorecard) { c.Criteria[0].Floor = sdkmath.LegacyDec{} },
		"huge":            func(c *types.Scorecard) { c.Criteria[0].AtMost = ptr("1000000000000000000000000000001") },
		"empty limits":    func(c *types.Scorecard) { c.Criteria[0].AtMost = ptr("0.7") },
		"lookback":        func(c *types.Scorecard) { c.LookbackPeriods = 91 },
		"no lookback":     func(c *types.Scorecard) { c.LookbackPeriods = 0 },
		"min periods":     func(c *types.Scorecard) { c.MinPeriods = 8 },
		"no min periods":  func(c *types.Scorecard) { c.MinPeriods = 0 },
		"neutral":         func(c *types.Scorecard) { c.NeutralBps = 10_001 },
		"steward":         func(c *types.Scorecard) { c.Steward, c.StewardUntilHeight = "x", 1 },
		"steward forever": func(c *types.Scorecard) { c.Steward = sdk.AccAddress(make([]byte, 20)).String() },
		"nobody":          func(c *types.Scorecard) { c.StewardUntilHeight = 1 },
		"notice":          func(c *types.Scorecard) { c.NoticeBlocks = 1 << 40 },
		"next weights":    func(c *types.Scorecard) { c.NextWeights = &types.PendingWeights{} },
	} {
		c := card()
		spoil(&c)
		require.Error(t, c.Validate(types.DefaultParams()), name)
	}
}

func total(v []sdkmath.Int) sdkmath.Int {
	sum := sdkmath.ZeroInt()
	for _, x := range v {
		sum = sum.Add(x)
	}
	return sum
}

func TestDivide(t *testing.T) {
	for _, c := range []struct {
		total uint32
		bands []types.Band
		want  []uint32
	}{
		{10_000, []types.Band{{1, 0, 10_000}, {3, 0, 10_000}}, []uint32{2_500, 7_500}},
		// One is over its most, and the others share the rest by their scores.
		{10_000, []types.Band{{8, 0, 4_000}, {1, 0, 10_000}, {1, 0, 10_000}}, []uint32{4_000, 3_000, 3_000}},
		// One is under its least.
		{10_000, []types.Band{{1, 2_000, 10_000}, {9, 0, 10_000}}, []uint32{2_000, 8_000}},
		// Without a score there is the least and no more.
		{10_000, []types.Band{{0, 500, 10_000}, {5, 0, 10_000}}, []uint32{500, 9_500}},
		// Nobody can take the rest.
		{10_000, []types.Band{{0, 0, 10_000}, {5, 0, 3_000}}, []uint32{0, 3_000}},
		// Fixing the most first would push the second below what it can have.
		{100, []types.Band{{70, 0, 50}, {20, 30, 100}, {10, 0, 100}}, []uint32{50, 33, 17}},
		{1, []types.Band{{1, 0, 1}, {1, 0, 1}, {1, 0, 1}}, []uint32{1, 0, 0}},
		{10, nil, []uint32{}},
	} {
		require.Equal(t, c.want, types.DivideBps(c.total, c.bands), "%v", c.bands)
	}
}

// Whatever the scores and bounds are, nobody is outside the bounds, nothing is
// lost, a better score never gets less than a worse one with the same bounds,
// and it does not matter who is named first.
func TestDivideProperties(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 20_000 {
		n := 1 + r.IntN(8)
		parts := make([]types.Part, n)
		least, most, scoreless := sdkmath.ZeroInt(), sdkmath.ZeroInt(), sdkmath.ZeroInt()
		for i := range parts {
			low := r.Int64N(1_000)
			parts[i] = types.Part{Score: uint32(r.IntN(10_001) * r.IntN(2)), Min: sdkmath.NewInt(low), Max: sdkmath.NewInt(low + r.Int64N(5_000))}
			least = least.Add(parts[i].Min)
			if parts[i].Score == 0 {
				scoreless = scoreless.Add(parts[i].Min)
				most = most.Add(parts[i].Min)
			} else {
				most = most.Add(parts[i].Max)
			}
		}
		amount := least.AddRaw(r.Int64N(20_000))
		got := types.Divide(amount, parts)
		require.Equal(t, sdkmath.MinInt(amount, most).String(), total(got).String(), "%v of %s", parts, amount)
		for i, p := range parts {
			require.True(t, got[i].GTE(p.Min) && got[i].LTE(p.Max), "%v of %s gave %v", parts, amount, got)
			for j, q := range parts {
				if p.Score > q.Score && p.Min.Equal(q.Min) && p.Max.Equal(q.Max) {
					require.True(t, got[i].GTE(got[j]), "%v of %s gave %v", parts, amount, got)
				}
			}
		}
		// Rounding aside, the parts that are inside their bounds are in
		// proportion to their scores.
		for i, p := range parts {
			for j, q := range parts {
				inside := func(k int) bool { return got[k].GT(parts[k].Min.AddRaw(1)) && got[k].LT(parts[k].Max.SubRaw(1)) }
				if p.Score > 0 && q.Score > 0 && inside(i) && inside(j) {
					difference := got[i].MulRaw(int64(q.Score)).Sub(got[j].MulRaw(int64(p.Score))).Abs()
					require.True(t, difference.LTE(sdkmath.NewInt(int64(p.Score)+int64(q.Score))), "%v of %s gave %v", parts, amount, got)
				}
			}
		}
	}
}

func TestPoolSetRefusals(t *testing.T) {
	set := func() types.PoolSet {
		return types.PoolSet{
			Unit: "USD", UnitExponent: 6,
			Assets: []liquidity.Asset{{Denom: "uaa", Base: "AA", Feed: "aa/usd", Exponent: 6}, {Denom: "uusd", Base: "USD", Exponent: 6}},
			Pools:  []types.Pool{{Id: "acme/a", LpDenom: "lpa"}, {Id: "acme/b"}},
		}
	}
	require.NoError(t, types.PoolSet{}.Validate(types.DefaultParams()))
	require.NoError(t, set().Validate(types.DefaultParams()))
	for name, spoil := range map[string]func(*types.PoolSet){
		"unit":          func(s *types.PoolSet) { s.Unit = "" },
		"exponent":      func(s *types.PoolSet) { s.UnitExponent = 19 },
		"asset order":   func(s *types.PoolSet) { s.Assets[0], s.Assets[1] = s.Assets[1], s.Assets[0] },
		"no feed":       func(s *types.PoolSet) { s.Assets[0].Feed = "" },
		"feed for unit": func(s *types.PoolSet) { s.Assets[1].Feed = "usd/usd" },
		"pool id":       func(s *types.PoolSet) { s.Pools[0].Id = "a" },
		"pool order":    func(s *types.PoolSet) { s.Pools[0].Id = "acme/z" },
		"contract":      func(s *types.PoolSet) { s.Pools[0].Contract = "x" },
		"LP denom":      func(s *types.PoolSet) { s.Pools[1].LpDenom = "lpa" },
	} {
		s := set()
		spoil(&s)
		require.Error(t, s.Validate(types.DefaultParams()), name)
	}
	small := types.DefaultParams()
	small.MaxPools = 1
	require.Error(t, set().Validate(small))
}

// The example in the documentation is a proposal that the chain takes once its
// words in capitals are filled in.
func TestTheExampleIsValid(t *testing.T) {
	raw, err := os.ReadFile("../examples/proposal.json")
	require.NoError(t, err)
	filled := strings.NewReplacer("STEWARD_ADDRESS", testutil.Addr("steward"), "STEWARD_UNTIL_HEIGHT", "20000000").Replace(string(raw))
	var proposal struct {
		Messages []json.RawMessage `json:"messages"`
	}
	require.NoError(t, json.Unmarshal([]byte(filled), &proposal))
	registry := codectypes.NewInterfaceRegistry()
	types.RegisterInterfaces(registry)
	cdc := codec.NewProtoCodec(registry)
	require.Len(t, proposal.Messages, 2)
	for _, raw := range proposal.Messages {
		var msg sdk.Msg
		require.NoError(t, cdc.UnmarshalInterfaceJSON(raw, &msg))
		require.NoError(t, msg.(*types.MsgSetScorecard).Scorecard.Validate(types.DefaultParams()))
	}
}
