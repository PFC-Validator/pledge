package keeper_test

import (
	"fmt"
	"math/big"
	"math/rand"
	"os"
	"strconv"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/alliancelp/testutil"
	"github.com/terra-money/core/v2/x/incentives/types"
)

// steps is the length of a random run. LIQUIDITY_STEPS makes it longer.
func steps(short int) int {
	if n, err := strconv.Atoi(os.Getenv("LIQUIDITY_STEPS")); err == nil {
		return n
	}
	return short
}

var unit = types.Scale.BigInt()

func z(v int64) *big.Int { return big.NewInt(v) }

// exactGauge is the model of a gauge with one reward.
type exactGauge struct {
	amount, limit int64 // set aside, and the cap in whole units
	total         int64
	stakes        map[string]int64
	earned        *big.Int            // in this epoch, scaled
	credit        map[string]*big.Int // scaled
	// blocks is how long the stake has not changed, and paid what one unit of
	// stake got in them.
	blocks int64
	paid   *big.Int
	ideal  map[string]*big.Rat // without any rounding
}

// exact is a second implementation of the distributor: it walks every block,
// and divides once for each stretch of blocks with the same stake.
type exact struct {
	start, length, epochs, epoch int64
	free                         int64
	dust                         *big.Int
	paused                       bool
	emission                     int64
	weights                      []int64 // then idle
	limits                       []int64
	next                         func()
	nextAt                       int64
	gauges                       []*exactGauge
	height                       int64
}

func (g *exactGauge) restart() { g.blocks, g.paid = 0, z(0) }

// tick is one block of streaming.
func (g *exactGauge) tick(length int64) {
	if g.total == 0 || g.amount == 0 {
		return
	}
	g.blocks++
	rate := min(g.amount, g.limit*g.total)
	// What one unit got in the whole stretch, rounded down once.
	got := new(big.Int).Mul(z(rate), unit)
	got.Mul(got, z(g.blocks)).Quo(got, z(length*g.total))
	step := new(big.Int).Sub(got, g.paid)
	g.paid = got
	for who, stake := range g.stakes {
		part := new(big.Int).Mul(step, z(stake))
		g.credit[who].Add(g.credit[who], part)
		g.earned.Add(g.earned, part)
		// The ideal has no index: a share of the rate for each block.
		g.ideal[who].Add(g.ideal[who], new(big.Rat).SetFrac(z(rate*stake), z(length*g.total)))
	}
}

func (m *exact) to(height int64) {
	for m.height < height {
		m.height++
		for _, g := range m.gauges {
			g.tick(m.length)
		}
		if m.height >= m.start && (m.height-m.start)%m.length == 0 && m.epoch <= m.epochs {
			m.cutoff()
		}
	}
}

func (m *exact) cutoff() {
	for _, g := range m.gauges {
		left := new(big.Int).Sub(new(big.Int).Mul(z(g.amount), unit), g.earned)
		m.dust.Add(m.dust, left)
		g.amount, g.earned = 0, z(0)
		g.restart()
	}
	whole := new(big.Int).Quo(m.dust, unit)
	m.dust.Sub(m.dust, new(big.Int).Mul(whole, unit))
	m.free += whole.Int64()
	m.epoch++
	if m.next != nil && m.nextAt <= m.height {
		m.next()
		m.next = nil
	}
	if m.epoch > m.epochs || m.paused {
		return
	}
	available := min(m.emission, m.free)
	parts, rest, left := make([]int64, len(m.weights)), make([]int64, len(m.weights)), available
	for i, w := range m.weights {
		parts[i], rest[i] = available*w/10_000, available*w%10_000
		left -= parts[i]
	}
	for ; left > 0; left-- {
		best := 0
		for i := range rest {
			if rest[i] > rest[best] {
				best = i
			}
		}
		parts[best]++
		rest[best] = -1
	}
	for i, g := range m.gauges {
		if i < len(m.limits) && m.limits[i] > 0 {
			g.amount, g.limit = parts[i], m.limits[i]
			m.free -= parts[i]
		}
	}
}

func (m *exact) stake(g int, who string, by int64) {
	x := m.gauges[g]
	x.stakes[who] += by
	x.total += by
	x.restart()
}

// claim takes the whole units.
func (m *exact) claim(g int, who string) int64 {
	c := m.gauges[g].credit[who]
	whole := new(big.Int).Quo(c, unit)
	c.Sub(c, new(big.Int).Mul(whole, unit))
	return whole.Int64()
}

func TestDistributorMatchesTheExactModel(t *testing.T) {
	for seed := int64(1); seed <= 8; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { runExact(t, seed, steps(1_500)) })
	}
}

func runExact(t *testing.T, seed int64, n int) {
	r := rand.New(rand.NewSource(seed))
	f := bare(t)
	require.NoError(t, f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	f.ok(f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: types.Ceilings()}))
	f.bank.Give(f.ctx, owner, coins("1000000000000uaa"))
	users := []string{alice, bob, carol, stranger, testutil.Addr("dave")}
	const purse = int64(1_000_000)
	for _, who := range users {
		f.bank.Give(f.ctx, who, sdk.NewCoins(sdk.NewInt64Coin("lp1", purse), sdk.NewInt64Coin("lp2", purse), sdk.NewInt64Coin("lp3", purse)))
	}
	create := f.createMsg()
	create.Denoms, create.EpochBlocks, create.Epochs = []string{"uaa"}, uint64(7+r.Int63n(20)), 10_000
	f.ok(f.msg.CreateProgram(f.ctx, create))
	m := &exact{start: 100, length: int64(create.EpochBlocks), epochs: 10_000, height: 10, dust: z(0)}
	for i := range 3 {
		f.gauge(fmt.Sprintf("lp%d", i+1))
		g := &exactGauge{stakes: map[string]int64{}, credit: map[string]*big.Int{}, ideal: map[string]*big.Rat{}, earned: z(0), paid: z(0)}
		for _, who := range users {
			g.credit[who], g.ideal[who] = z(0), new(big.Rat)
		}
		m.gauges = append(m.gauges, g)
	}
	funded, withdrawn, paid := int64(0), int64(0), map[string]int64{}
	total := int64(0)
	done := map[string]int{}
	for i := range n {
		if r.Intn(3) > 0 {
			f.at(f.ctx.BlockHeight() + 1 + r.Int63n(m.length)*r.Int63n(3))
		}
		m.to(f.ctx.BlockHeight())
		g, who := r.Intn(3), users[r.Intn(len(users))]
		op, want := "", true
		var err error
		switch r.Intn(12) {
		case 0, 1:
			op = "stake"
			v := 1 + r.Int63n([]int64{3, 1_000, purse}[r.Intn(3)])
			want = f.held(who, fmt.Sprintf("lp%d", g+1)) >= v
			if _, err = f.msg.Stake(f.ctx, f.stakeMsg(who, uint64(g+1), v)); err == nil {
				m.stake(g, who, v)
			}
		case 2, 3, 4:
			op = "unstake"
			v := 1 + r.Int63n(m.gauges[g].stakes[who]+1)
			want = v <= m.gauges[g].stakes[who]
			if _, err = f.msg.Unstake(f.ctx, &types.MsgUnstake{Owner: who, OperationId: f.op(), Program: program, Gauge: uint64(g + 1), Amount: sdkmath.NewInt(v)}); err == nil {
				m.stake(g, who, -v)
			}
		case 5, 6, 7:
			op = "claim"
			v := m.claim(g, who)
			want = v > 0
			var res *types.MsgClaimResponse
			if res, err = f.msg.Claim(f.ctx, &types.MsgClaim{Owner: who, OperationId: f.op(), Program: program, Gauge: uint64(g + 1)}); err == nil {
				require.Equal(t, v, res.Paid.AmountOf("uaa").Int64())
				paid[who] += v
				total += v
			}
		case 8:
			op = "fund"
			v := 1 + r.Int63n(3_000)
			f.fund(sdk.NewInt64Coin("uaa", v).String())
			m.free += v
			funded += v
		case 9:
			op = "withdraw"
			v := 1 + r.Int63n(m.free+m.free/4+1)
			if r.Intn(4) > 0 {
				continue
			}
			want = v <= m.free
			if _, err = f.msg.Withdraw(f.ctx, &types.MsgWithdraw{Signer: owner, OperationId: f.op(), Program: program, Amount: sdk.NewInt64Coin("uaa", v)}); err == nil {
				m.free -= v
				withdrawn += v
			}
		case 10:
			op = "plan"
			a := r.Int63n(10_001)
			b := r.Int63n(10_001 - a)
			c := r.Int63n(10_001 - a - b)
			weights := []int64{a, b, c, 10_000 - a - b - c}
			limits := []int64{r.Int63n(3), r.Int63n(100), r.Int63n(2_000)}
			emission := 1 + r.Int63n(2_000)
			p := types.Plan{Emissions: sdk.NewCoins(sdk.NewInt64Coin("uaa", emission)), IdleBps: uint32(weights[3])}
			for j := range 3 {
				w := types.Weight{Gauge: uint64(j + 1), Bps: uint32(weights[j])}
				if limits[j] > 0 {
					w.Caps = []types.Cap{{Denom: "uaa", Amount: types.Scale.MulRaw(limits[j])}}
				}
				p.Weights = append(p.Weights, w)
			}
			f.schedule(p)
			m.next, m.nextAt = func() { m.weights, m.limits, m.emission = weights, limits, emission }, f.ctx.BlockHeight()+10
		default:
			op = "pause"
			m.paused = r.Intn(4) == 0
			f.ok(f.msg.SetPaused(f.ctx, &types.MsgSetPaused{Signer: owner, Program: program, Paused: m.paused}))
			if r.Intn(n/75) == 0 {
				f.reimport()
			}
		}
		require.Equal(t, want, err == nil, "%d %s: %v", i, op, err)
		if err != nil {
			op += " refused"
		}
		done[op]++

		if i%(n/150) != 0 {
			continue
		}
		f.sound()
		b := f.budget("uaa")
		require.Equal(t, m.free, b.Free.Int64(), "%d %s", i, op)
		require.Equal(t, m.dust.String(), b.Dust.String(), "%d %s", i, op)
		require.Equal(t, []int64{funded, withdrawn, total}, []int64{b.Funded.Int64(), b.Withdrawn.Int64(), b.Paid.Int64()})
		require.LessOrEqual(t, total+withdrawn, funded, "paid more than was funded")
		require.Equal(t, funded-withdrawn-total, f.held(types.Address().String(), "uaa"))
		owed, streaming := z(0), z(0)
		for j, x := range m.gauges {
			for _, who := range users {
				owed.Add(owed, x.credit[who])
				require.Equal(t, purse-x.stakes[who], f.held(who, fmt.Sprintf("lp%d", j+1)))
			}
			streaming.Add(streaming, new(big.Int).Sub(new(big.Int).Mul(z(x.amount), unit), x.earned))
		}
		require.Equal(t, owed.String(), b.Owed.String(), "%d %s", i, op)
		require.Equal(t, streaming.String(), b.Streaming.String(), "%d %s", i, op)
	}
	t.Log(done)
	for _, op := range []string{"stake", "unstake", "claim", "claim refused", "fund", "withdraw", "plan", "pause"} {
		require.Positive(t, done[op], op)
	}

	// Everyone leaves. Each got their time-weighted share, never more, and less
	// only by what the rounding of the index can take.
	for _, who := range users {
		ideal, credit := new(big.Rat), z(0)
		for j, x := range m.gauges {
			if v := x.stakes[who]; v > 0 {
				f.unstake(who, uint64(j+1), v)
				m.stake(j, who, -v)
			}
			v := m.claim(j, who)
			require.Equal(t, v, f.claim(who, uint64(j+1)))
			paid[who] += v
			ideal.Add(ideal, x.ideal[who])
			credit.Add(credit, x.credit[who])
		}
		require.Equal(t, paid[who], f.held(who, "uaa"))
		got := new(big.Rat).SetFrac(credit, unit)
		got.Add(got, new(big.Rat).SetInt64(paid[who]))
		short := new(big.Rat).Sub(ideal, got)
		require.True(t, short.Sign() >= 0, "%s got more than their share", who)
		// Each stretch loses less than one step of the index per unit of stake.
		bound := new(big.Rat).SetFrac(z(3*purse*int64(n+1)*3), unit)
		require.True(t, short.Cmp(bound) <= 0, "%s lost %s", who, short.FloatString(18))
	}
	f.sound()
}

// The same total stake, over the same random history, earns no more when it
// is split into accounts, and no more when it is claimed often.
func TestSplittingNeverGains(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	for range 5_000 {
		one, parts := types.Credit{Index: sdkmath.ZeroInt(), Amount: sdkmath.ZeroInt()}, []types.Credit{}
		stakes := make([]sdkmath.Int, 1+r.Intn(5))
		total := sdkmath.ZeroInt()
		for i := range stakes {
			stakes[i] = sdkmath.NewInt(1 + r.Int63n(1_000))
			total = total.Add(stakes[i])
			parts = append(parts, one)
		}
		s, others := types.NewStream(), sdkmath.NewInt(r.Int63n(5_000))
		s.Open(sdkmath.NewInt(1+r.Int63n(10_000)), types.Scale.MulRaw(1+r.Int63n(20)))
		split := sdkmath.ZeroInt()
		for range 1 + r.Intn(6) {
			s.Accrue(total.Add(others), uint64(r.Int63n(15)), 100)
			for i := range parts {
				parts[i].Settle(stakes[i], s.Index)
				whole := parts[i].Whole()
				parts[i].Amount = parts[i].Amount.Sub(whole.Mul(types.Scale))
				split = split.Add(whole)
			}
		}
		one.Settle(total, s.Index)
		require.True(t, split.LTE(one.Whole()))
	}
}
