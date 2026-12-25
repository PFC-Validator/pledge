package keeper_test

import (
	"fmt"
	"math/big"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/alliancelp/testutil"
	lptypes "github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/liquidity/types"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// steps is the length of a random run. LIQUIDITY_STEPS makes it longer.
func steps(short int) int {
	if n, err := strconv.Atoi(os.Getenv("LIQUIDITY_STEPS")); err == nil {
		return n
	}
	return short
}

var denoms = []string{"uaa", "ubb", "ucc"}

// ledger is a second set of books, kept only from the events and from what the
// test itself paid in.
type ledger struct {
	idle map[string]int64
	// costRoom is what the budget for costs had left at the height last.
	costRoom, last int64
	// moved is what the epoch withdrew or bought and did not provide yet, and
	// turnover the value of all it moved, each coin once.
	moved    map[string]int64
	turnover int64
}

// The limits of a random run.
const (
	slippage int64 = 150
	turnover int64 = 2_000
	trade    int64 = 120_000
	room     int64 = 5_000
	refill   int64 = 3
	weight   int64 = 5_000
)

func attr(t *testing.T, e sdk.Event, key string) string {
	t.Helper()
	a, ok := e.GetAttribute(key)
	require.True(t, ok, "%s has no %s", e.Type, key)
	return a.Value
}

func (l *ledger) add(s string, sign int64) {
	for _, c := range coins(s) {
		l.idle[c.Denom] += sign * c.Amount.Int64()
	}
}

func (l *ledger) gain(s string) {
	for _, c := range coins(s) {
		l.moved[c.Denom] += c.Amount.Int64()
	}
}

// spend counts what the epoch had not moved before.
func (l *ledger) spend(s string, value func(string) int64) {
	for _, c := range coins(s) {
		used := min(c.Amount.Int64(), l.moved[c.Denom])
		l.moved[c.Denom] -= used
		if rest := c.Amount.Int64() - used; rest > 0 {
			l.turnover += value(fmt.Sprintf("%d%s", rest, c.Denom))
		}
	}
}

// worth is an amount at a price in units of 10^-6, rounded down.
func worth(amount, price int64) int64 {
	v := new(big.Int).Mul(big.NewInt(amount), big.NewInt(price))
	return v.Quo(v, big.NewInt(1_000_000)).Int64()
}

func TestRandomRunStaysInsideTheLimits(t *testing.T) {
	for i, mode := range []lptypes.FeeMode{claimable, embedded, noMode} {
		for seed := int64(1); seed <= 3; seed++ {
			t.Run(fmt.Sprint(mode, seed), func(t *testing.T) { runRandom(t, mode, seed+int64(10*i), steps(2_500)) })
		}
	}
}

func runRandom(t *testing.T, mode lptypes.FeeMode, seed int64, n int) {
	r := rand.New(rand.NewSource(seed))
	f := newFixture(t, mode, func(c *types.Config, l limits) {
		c.EpochBlocks, c.NoticeBlocks = 40, 5
		l[expected.LimitSlippage] = [2]int64{slippage, 0}
		l[expected.LimitTurnover] = [2]int64{turnover, 0}
		l[expected.LimitTrade] = [2]int64{trade, 0}
		l[expected.LimitCost] = [2]int64{room, refill}
	})
	for _, venue := range []string{poolAB, poolAC, poolBC} {
		require.NoError(t, testutil.SetRules(f.ctx, f.policy, positionRules(venue, weight, 1<<60)))
	}
	supply := map[string]sdkmath.Int{}
	for _, d := range denoms {
		supply[d] = f.bank.Supply(f.ctx, d)
	}
	l := &ledger{idle: map[string]int64{}, moved: map[string]int64{}, costRoom: room, last: f.ctx.BlockHeight()}
	fund := func(amount string) {
		f.fund(amount)
		l.add(amount, 1)
	}
	fund("1500000uaa,500000ubb")
	f.propose(3_000, 3_000, 3_000)
	done := map[string]int{}
	stopped, active := false, lptypes.SimulatedPoolState_SIMULATED_POOL_STATE_ACTIVE
	ab := active
	prices := map[string]int64{"uaa": 1_000_000, "ubb": 1_000_000, "ucc": 1_000_000}
	for i := range n {
		f.ctx = f.ctx.WithEventManager(sdk.NewEventManager())
		f.skip(1)
		switch r.Intn(14) {
		case 0:
			pool := []string{"ab", "ac", "bc"}[r.Intn(3)]
			if pool == "ab" && ab != active {
				continue
			}
			denom := "u" + strings.Repeat(string(pool[r.Intn(2)]), 2)
			out := f.swap(pool, fmt.Sprintf("%d%s", 1_000+r.Int63n([]int64{200_000, 200_000, 3_000_000}[r.Intn(3)]), denom))
			if r.Intn(8) > 0 {
				f.swap(pool, out.String())
			}
		case 1:
			d := denoms[r.Intn(3)]
			for _, other := range denoms {
				if _, ok := f.feeds["usd/"+other]; !ok {
					d = other
				}
			}
			prices[d] = 1_000_000 + r.Int63n(20_001) - 10_000
			if r.Intn(6) == 0 {
				delete(f.feeds, "usd/"+d)
				done["price lost"]++
			} else {
				f.feeds.set(d, prices[d])
			}
		case 2:
			if r.Intn(3) == 0 {
				var bps [3]uint32
				for i := range bps {
					bps[i] = uint32(r.Intn(3_334))
				}
				f.propose(bps[0], bps[1], bps[2])
			}
		case 3:
			if r.Intn(5) == 0 {
				stopped = !stopped
				f.ok(f.msg.SetStopped(f.ctx, &types.MsgSetStopped{Signer: owner, Mandate: mandate, Stopped: stopped}))
			}
		case 4:
			if r.Intn(6) == 0 {
				fund(fmt.Sprintf("%d%s", 1+r.Int63n(150_000), denoms[r.Intn(3)]))
			}
		case 5:
			if r.Intn(20) == 0 {
				venue := []string{poolAB, poolAC, poolBC}[r.Intn(3)]
				halted := venue == poolAB && ab == lptypes.SimulatedPoolState_SIMULATED_POOL_STATE_HALTED
				if f.shares(venue).IsPositive() && !halted {
					res, err := f.lp.Unwind(f.ctx, &lptypes.MsgUnwind{Signer: admin, Account: mandate, Venue: venue, Shares: sdkmath.ZeroInt()})
					f.ok(res, err)
					l.add(sdk.Coins(res.Received).String(), 1)
					done["unwind"]++
				}
			}
		case 6:
			if r.Intn(20) == 0 {
				ab = lptypes.SimulatedPoolState(1 + r.Intn(3))
				f.halt("ab", ab)
				done[ab.String()]++
			}
		case 7:
			if r.Intn(10) == 0 {
				f.reimport()
			}
		default:
			f.tickAgainst(l, prices, stopped, done)
		}
		l.check(f, supply)
		if i%(n/250) == 0 {
			f.sound()
		}
	}
	t.Log(done)
	for _, kind := range []string{"convert", "provide", "withdraw", "closed", "price lost", "unwind"} {
		require.Positive(t, done[kind], kind)
	}

	// Whatever state it ended in, the pools give everything back.
	f.halt("ab", lptypes.SimulatedPoolState_SIMULATED_POOL_STATE_EXIT_ONLY)
	for _, venue := range []string{poolAB, poolAC, poolBC} {
		if f.shares(venue).IsPositive() {
			res, err := f.lp.Unwind(f.ctx, &lptypes.MsgUnwind{Signer: owner, Account: mandate, Venue: venue, Shares: sdkmath.ZeroInt()})
			f.ok(res, err)
			l.add(sdk.Coins(res.Received).String(), 1)
		}
	}
	l.check(f, supply)
	f.sound()
}

// tickAgainst does one step and judges it with the test's own arithmetic.
func (f *fixture) tickAgainst(l *ledger, prices map[string]int64, stopped bool, done map[string]int) {
	f.Helper()
	res, err := f.msg.Tick(f.ctx, &types.MsgTick{Signer: stranger, Mandate: mandate})
	if err != nil {
		done["early"]++
		return
	}
	value := func(s string) int64 {
		total := int64(0)
		for _, c := range coins(s) {
			total += worth(c.Amount.Int64(), prices[c.Denom])
		}
		return total
	}
	effects := 0
	for _, e := range f.ctx.EventManager().Events() {
		switch e.Type {
		case types.EventEpochOpened:
			clear(l.moved)
			l.turnover = 0
		case types.EventEpochClosed:
			done["closed"]++
		case types.EventStepFailed:
			done["failed"]++
		case types.EventStepDeferred:
			done["deferred"]++
		case lptypes.EventCollected:
			done["harvest"]++
		case types.EventStepDone:
			effects++
			step := attr(f.T, e, "step")
			done[step]++
			switch step {
			case "convert":
				sold, bought := attr(f.T, e, "sold"), attr(f.T, e, "bought")
				l.add(sold, -1)
				l.add(bought, 1)
				l.spend(sold, value)
				l.gain(bought)
				paid := value(sold)
				lost := max(paid-value(bought), 0)
				require.Equal(f, strconv.FormatInt(lost, 10), attr(f.T, e, "cost"))
				require.LessOrEqual(f, lost*types.BasisPoints, slippage*paid)
				require.LessOrEqual(f, paid, trade)
				l.costRoom = min(l.costRoom+refill*(f.ctx.BlockHeight()-l.last), room)
				l.last = f.ctx.BlockHeight()
				l.costRoom -= lost
				require.GreaterOrEqual(f, l.costRoom, int64(0), "over the budget for costs")
			case "provide":
				l.add(attr(f.T, e, "provided"), -1)
				l.spend(attr(f.T, e, "provided"), value)
				require.LessOrEqual(f, value(attr(f.T, e, "provided")), trade*102/100)
				for i, v := range f.weights() {
					if []string{poolAB, poolAC, poolBC}[i] == attr(f.T, e, "venue") {
						require.LessOrEqual(f, v, weight+1)
					}
				}
			case "withdraw":
				l.add(attr(f.T, e, "received"), 1)
				l.gain(attr(f.T, e, "received"))
				l.turnover += value(attr(f.T, e, "received"))
				require.LessOrEqual(f, value(attr(f.T, e, "received")), trade*102/100)
			}
		}
	}
	require.LessOrEqual(f, effects, 1)
	if effects > 0 {
		require.False(f, stopped, "moved while it was stopped")
		require.Len(f, f.feeds, 3, "moved without every price")
		require.Positive(f, res.Epoch.Plan)
		// The pools stand up to three percent away from the prices of the oracle.
		require.LessOrEqual(f, l.turnover*types.BasisPoints*100, res.Epoch.Base.Int64()*turnover*102)
		require.True(f, res.Epoch.Turnover.MulRaw(types.BasisPoints).LTE(res.Epoch.Base.MulRaw(turnover)), res.Epoch.String())
	}
}

// check compares the second set of books with the first, with custody and with
// the supply.
func (l *ledger) check(f *fixture, supply map[string]sdkmath.Int) {
	f.Helper()
	for _, d := range denoms {
		require.Equal(f, l.idle[d], f.idle(d), d)
		require.Equal(f, l.idle[d], f.held(lptypes.CustodyAddress(mandate).String(), d), "custody of %s", d)
		require.Equal(f, supply[d], f.bank.Supply(f.ctx, d))
	}
}
