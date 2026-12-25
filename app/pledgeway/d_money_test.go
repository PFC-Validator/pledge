package pledgeway_test

import (
	"math/rand"
	"testing"
	"time"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	fees "github.com/terra-money/core/v2/x/fees/types"
	incentives "github.com/terra-money/core/v2/x/incentives/types"
	queue "github.com/terra-money/core/v2/x/liquidationqueue/types"
	lend "github.com/terra-money/core/v2/x/marketrisk/types"
	perps "github.com/terra-money/core/v2/x/perpetuals/types"
	poolguard "github.com/terra-money/core/v2/x/poolguard/types"
	vaults "github.com/terra-money/core/v2/x/vaults/types"
)

// Whatever one account does alone with a pool, at a reference that stands
// still, it does not end up with more than it had. A concentrated pool whose
// centre is off the reference is worth less for a while, up to dCentreLag of
// it, so eve may be ahead by that much until the centre is back.
const dCentreLag = 400 // Two basis points of a pool worth 2,000,000.

func TestDPoolCyclesNeverPay(t *testing.T) {
	for name, curve := range map[string]poolguard.Curve{
		"constant product": {Kind: poolguard.CurveKind_CURVE_KIND_CONSTANT_PRODUCT, FeeBps: 1},
		"concentrated": {Kind: poolguard.CurveKind_CURVE_KIND_PCL, FeeBps: 1, MaxFeeBps: 2, FeeGamma: 230_000_000_000_000, Amp: 4_000, Gamma: 145_000_000_000_000,
			HalfTimeSeconds: 10, MinStepBps: 1, MaxStepBps: 100, RetainedFeeBps: 5_000},
	} {
		t.Run(name, func(t *testing.T) {
			for seed := range int64(4) {
				w, rng := dNew(t), rand.New(rand.NewSource(seed))
				w.quote(dGold, 1_000)
				w.guarded("acme/pool", curve, 1_000_000)
				eve := w.who("eve")
				worth := func() int64 { return w.has(eve, dGold) + w.has(eve, Denom) }
				before, steps := worth(), map[string]int{}
				shares := func() int64 {
					s, err := w.App.Keepers.PoolGuardKeeper.Shares.Get(w.Ctx, collections.Join("acme/pool", eve))
					if err != nil {
						return 0
					}
					return s.Shares.Int64()
				}
				for range 250 {
					coin := sdk.NewInt64Coin([]string{dGold, Denom}[rng.Intn(2)], 1+rng.Int63n([]int64{5, 1_000, 90_000}[rng.Intn(3)]))
					var err error
					kind := []string{"swap", "add", "exit", "both", "leave"}[rng.Intn(5)]
					switch have := shares(); {
					case kind == "swap":
						err = w.send(&poolguard.MsgSwap{Trader: eve, OperationId: w.op(), Pool: "acme/pool", GuardVersion: 1, Amount: coin, MinReceived: dn(0)}, nil)
					case kind == "add":
						err = w.send(&poolguard.MsgAddOneSided{Owner: eve, OperationId: w.op(), Pool: "acme/pool", GuardVersion: 1, Amount: coin, MinShares: dn(0)}, nil)
					case kind == "both":
						err = w.send(&poolguard.MsgAddLiquidity{Owner: eve, OperationId: w.op(), Pool: "acme/pool", GuardVersion: 1, MaxAmounts: []sdkmath.Int{coin.Amount, coin.Amount}, MinShares: dn(0)}, nil)
					case have == 0:
						continue
					case kind == "exit":
						err = w.send(&poolguard.MsgExitOneSided{Owner: eve, OperationId: w.op(), Pool: "acme/pool", GuardVersion: 1, Shares: dn(1 + rng.Int63n(have)), Denom: coin.Denom, MinReceived: dn(0)}, nil)
					default:
						err = w.send(&poolguard.MsgExit{Owner: eve, OperationId: w.op(), Pool: "acme/pool", Shares: dn(1 + rng.Int63n(have)), MinAmounts: []sdkmath.Int{dn(0), dn(0)}}, nil)
					}
					if err == nil {
						steps[kind]++
					}
					if rng.Intn(4) == 0 {
						w.next(1)
					}
				}
				if have := shares(); have > 0 {
					w.do(&poolguard.MsgExit{Owner: eve, OperationId: w.op(), Pool: "acme/pool", Shares: dn(have), MinAmounts: []sdkmath.Int{dn(0), dn(0)}}, nil)
				}
				_ = w.send(&poolguard.MsgClaimFees{Owner: eve, OperationId: w.op(), Pool: "acme/pool"}, nil)
				p, err := w.App.Keepers.PoolGuardKeeper.Pools.Get(w.Ctx, "acme/pool")
				require.NoError(t, err)
				t.Logf("seed %d: %v; eve's result is %d and the pool has %s and %s", seed, steps, worth()-before, p.Reserves[0], p.Reserves[1])
				lag := int64(0)
				if curve.Amp > 0 {
					lag = dCentreLag
				}
				require.LessOrEqual(t, worth(), before+lag)
				w.sound()
			}
		})
	}
}

// Eve pushes the price, waits until the curve has moved its centre after it,
// and trades back, again and again.
func TestDPushingTheCentreDoesNotPay(t *testing.T) {
	curve := poolguard.Curve{Kind: poolguard.CurveKind_CURVE_KIND_PCL, FeeBps: 1, MaxFeeBps: 2, FeeGamma: 230_000_000_000_000, Amp: 4_000, Gamma: 145_000_000_000_000,
		HalfTimeSeconds: 10, MinStepBps: 1, MaxStepBps: 100, RetainedFeeBps: 5_000}
	best, ahead := int64(-1<<62), int64(0)
	for _, size := range []int64{20_000, 40_000, 60_000, 80_000} {
		for _, wait := range []int{1, 5, 20} {
			w := dNew(t)
			w.quote(dGold, 1_000)
			w.guarded("acme/pool", curve, 1_000_000)
			eve := w.who("eve")
			swap := func(denom string, amount int64) int64 {
				other := map[string]string{Denom: dGold, dGold: Denom}[denom]
				before := w.has(eve, other)
				if w.send(&poolguard.MsgSwap{Trader: eve, OperationId: w.op(), Pool: "acme/pool", GuardVersion: 1, Amount: sdk.NewInt64Coin(denom, amount), MinReceived: dn(0)}, nil) != nil {
					return 0
				}
				return w.has(eve, other) - before
			}
			start, cycles, most := w.has(eve, dGold)+w.has(eve, Denom), 0, int64(0)
			for range 12 {
				gold := swap(Denom, size)
				if gold == 0 {
					break
				}
				w.next(wait)
				if swap(dGold, gold) == 0 {
					break
				}
				w.next(wait)
				cycles++
				most = max(most, w.has(eve, dGold)+w.has(eve, Denom)-start)
			}
			p, err := w.App.Keepers.PoolGuardKeeper.Pools.Get(w.Ctx, "acme/pool")
			require.NoError(t, err)
			gain := w.has(eve, dGold) + w.has(eve, Denom) - start
			t.Logf("size %d, wait %d: %d cycles, result %d, best on the way %d, reserves %s and %s", size, wait, cycles, gain, most, p.Reserves[0], p.Reserves[1])
			best, ahead = max(best, gain), max(ahead, most)
		}
	}
	require.LessOrEqual(t, best, int64(0))
	require.LessOrEqual(t, ahead, int64(dCentreLag))
}

// Rewards are for the blocks a stake was there, once, and never more than was
// set aside, with a restart in the middle of an epoch.
func TestDRewardsAreForTime(t *testing.T) {
	w := dNew(t)
	owner := w.who("owner")
	huge := sdkmath.NewInt(1_000_000).Mul(sdkmath.NewInt(1_000_000_000_000_000_000))
	start := w.Height() + 4
	w.do(&incentives.MsgCreateProgram{Owner: owner, Admin: owner, Id: "acme/rewards", Denoms: []string{Denom}, ReturnTo: w.who("treasury"), StartHeight: start, EpochBlocks: 10, Epochs: 3, NoticeBlocks: 1}, nil)
	w.do(&incentives.MsgAddGauge{Owner: owner, Program: "acme/rewards", LpDenom: dSilver, MaxBps: 10_000}, nil)
	w.do(&incentives.MsgFund{Funder: owner, OperationId: w.op(), Program: "acme/rewards", Amount: sdk.NewCoins(dusd(300))}, nil)
	w.do(&incentives.MsgSchedulePlan{Owner: owner, Program: "acme/rewards", Plan: incentives.Plan{Emissions: sdk.NewCoins(dusd(100)),
		Weights: []incentives.Weight{{Gauge: 1, Bps: 10_000, Caps: []incentives.Cap{{Denom: Denom, Amount: huge}}}}}}, nil)
	change := func(name string, amount int64) {
		if amount > 0 {
			w.do(&incentives.MsgStake{Owner: w.who(name), OperationId: w.op(), Program: "acme/rewards", Gauge: 1, Amount: dn(amount)}, nil)
		} else {
			w.do(&incentives.MsgUnstake{Owner: w.who(name), OperationId: w.op(), Program: "acme/rewards", Gauge: 1, Amount: dn(-amount)}, nil)
		}
	}
	claim := func(name string) int64 {
		var res incentives.MsgClaimResponse
		if w.send(&incentives.MsgClaim{Owner: w.who(name), OperationId: w.op(), Program: "acme/rewards", Gauge: 1}, &res) != nil {
			return 0
		}
		return sdk.Coins(res.Paid).AmountOf(Denom).Int64()
	}
	to := func(height int64) { w.next(int(height - w.Height())) }
	change("alice", 7)
	to(start + 3)
	w.reborn()
	to(start + 5)
	change("alice", -7)
	change("bob", 7)
	// Eve stakes a thousand times as much for no time at all, on both sides of
	// a cutoff.
	change("eve", 7_000)
	change("eve", -7_000)
	to(start + 9)
	change("eve", 7_000)
	change("eve", -7_000)
	require.Zero(t, claim("eve"))
	to(start + 10)
	change("eve", 7_000)
	change("eve", -7_000)
	require.Zero(t, claim("eve"))
	total := claim("alice")
	require.InDelta(t, 50, total, 1)
	bob := claim("bob")
	require.InDelta(t, 50, bob, 1)
	require.Zero(t, claim("bob"))
	total += bob
	w.reborn()
	// Nobody touches the program until long after its end.
	to(start + 60)
	bob = claim("bob")
	require.InDelta(t, 200, bob, 1)
	total += bob + claim("alice")
	require.LessOrEqual(t, total, int64(300))
	change("bob", -7)
	require.Zero(t, w.has(incentives.Address().String(), dSilver))
	require.LessOrEqual(t, w.has(incentives.Address().String(), Denom), 300-total)
	w.sound()
}

// A transfer that fails takes everything with it that came before.
func TestDFailedTransfersChangeNothing(t *testing.T) {
	w := dNew(t)
	w.perp("acme/gold", dGold, 100_000_000)
	w.lending("owner", "acme/loans", dGold, 50_000_000)
	w.pool("acme/fund")
	w.invest("alice", "acme/fund", 1_000)
	w.invest("bob", "acme/fund", 1_000)
	w.loan("alice", "acme/loans", 10_000, 600_000)
	_, err := w.bid("bidder", "acme/loans-queue", 0, 10_000_000)
	require.NoError(t, err)
	// Alice must have something left at 7,500. A position that has nothing pays
	// no fee, and then nothing goes to the keeper.
	for name, amount := range map[string]int64{"alice": 235_000_000, "bob": 100_000_000, "carol": 100_000_000} {
		w.margin(name, "acme/gold", amount)
	}
	require.NoError(t, w.trade("alice", "bob", "acme/gold", 9_000, 10_000))
	w.next(5)
	w.quote(dGold, 75_000)
	w.quote(dSilver, 75_000)
	loans, err := w.App.Keepers.MarketRiskKeeper.Markets.Get(w.Ctx, "acme/loans")
	require.NoError(t, err)
	q, err := w.App.Keepers.LiquidationQueueKeeper.Queues.Get(w.Ctx, "acme/loans-queue")
	require.NoError(t, err)
	state := []string{"marketrisk", "liquidationqueue", "perpetuals", "fees", "bank", "operationalrisk", "vaults"}
	for _, to := range []string{loans.Custody, q.Custody, w.who("keeper")} {
		before, restore := w.State(state...), w.FailTransfers(sdk.MustAccAddressFromBech32(to))
		_, err := w.seize("alice", "acme/loans")
		restore()
		require.Error(t, err)
		require.Equal(t, before, w.State(state...))
	}
	order := w.perpOrder("carol", "acme/gold", perps.Side_SIDE_BUY, 1_000, 7_500, false)
	sale := &perps.MsgLiquidate{Liquidator: w.who("keeper"), OperationId: w.op(), Market: "acme/gold", Trader: w.who("alice"), OrderId: order, Lots: 1_000, Price: 7_500}
	for _, to := range []string{authtypes.NewModuleAddress("distribution").String(), w.who("keeper")} {
		before, restore := w.State(state...), w.FailTransfers(sdk.MustAccAddressFromBech32(to))
		err := w.send(sale, nil)
		restore()
		require.Error(t, err, to)
		require.Equal(t, before, w.State(state...))
	}
	w.do(sale, nil)
	_, err = w.seize("alice", "acme/loans")
	require.NoError(t, err)

	// One owner who cannot be paid does not hold up the next one.
	alice, bob := w.has(w.who("alice"), Denom), w.has(w.who("bob"), Denom)
	restore := w.FailTransfers(newActor("d alice"))
	for _, name := range []string{"alice", "bob"} {
		w.do(&vaults.MsgRedeem{Owner: w.who(name), OperationId: w.op(), Pool: "acme/fund", Shares: w.shares(name, "acme/fund"), MinAmount: dn(0)}, nil)
	}
	w.next(4)
	restore()
	require.InDelta(t, 1_000, w.has(w.who("bob"), Denom)-bob, 1)
	require.Zero(t, w.has(w.who("alice"), Denom)-alice)
	w.reborn()
	requests := &vaults.MsgClaim{Signer: w.who("eve"), Pool: "acme/fund", Request: w.fundState("acme/fund").LastRequest - 1}
	w.do(requests, nil)
	_ = w.send(requests, nil)
	require.InDelta(t, 1_000, w.has(w.who("alice"), Denom)-alice, 1)
	w.sound()
}

// A schedule that forgets a market's money, or a new rate, must not keep a
// failing position open.
func TestDFeeScheduleDoesNotStopLiquidations(t *testing.T) {
	w := dNew(t)
	w.perp("acme/gold", dGold, 100_000_000)
	for _, name := range []string{"alice", "bob", "carol"} {
		w.margin(name, "acme/gold", 100_000_000)
	}
	require.NoError(t, w.trade("alice", "bob", "acme/gold", 9_000, 10_000))
	revision, _, err := w.App.Keepers.FeesKeeper.TradeFees().TradeFee(w.Ctx, "acme/gold")
	require.NoError(t, err)
	w.do(&fees.MsgSetSchedule{Authority: w.Gov(), Schedule: fees.Schedule{Predecessor: revision, EffectiveHeight: w.Height() + 2, Reference: "proposal/2",
		Rules: []fees.Rule{{Module: "marketexecution", Action: "trade", Formula: fees.Formula_FORMULA_SHARE, RateBps: 10, Denoms: []string{"uluna"}}}}}, nil)
	w.next(3)
	w.quote(dGold, 90_000)
	_, err = w.closeOut("alice", "carol", "acme/gold", 1_000, 9_000)
	require.NoError(t, err)
}

// A small position that is under water stops new loans only until it is sold.
func TestDSmallImpairmentIsCleared(t *testing.T) {
	w := dNew(t)
	w.lending("owner", "acme/loans", dGold, 50_000_000)
	w.loan("eve", "acme/loans", 2, 110)
	w.loan("alice", "acme/loans", 100_000, 1_000)
	w.next(1)
	w.quote(dGold, 40_000)
	w.do(&lend.MsgMarkPosition{Signer: w.who("eve"), Market: "acme/loans", Borrower: w.who("eve")}, nil)
	borrow := &lend.MsgBorrow{Borrower: w.who("alice"), OperationId: w.op(), Market: "acme/loans", Amount: dn(1_000)}
	require.Error(t, w.send(borrow, nil))
	_, err := w.bid("alice", "acme/loans-queue", 0, 1_000)
	require.NoError(t, err)
	w.next(5)
	_, err = w.seize("eve", "acme/loans")
	require.NoError(t, err)
	// The loss of 30 stays open until someone pays it, which anyone may do.
	require.Error(t, w.send(borrow, nil))
	m, err := w.App.Keepers.MarketRiskKeeper.Markets.Get(w.Ctx, "acme/loans")
	require.NoError(t, err)
	t.Logf("the open loss is %s", m.Deficit)
	w.do(&lend.MsgCoverDeficit{Payer: w.who("alice"), OperationId: w.op(), Market: "acme/loans", Amount: m.Deficit}, nil)
	require.NoError(t, w.send(borrow, nil))
	w.sound()
}

// The rest of a round that was used up is still its bidders', whatever the
// queue does afterwards, and nobody is paid twice.
func TestDLQ3RolloverOnTheApp(t *testing.T) {
	w := dNew(t)
	w.lending("owner", "acme/loans", dGold, 50_000_000)
	first, err := w.bid("alice", "acme/loans-queue", 0, 333_333)
	require.NoError(t, err)
	second, err := w.bid("bob", "acme/loans-queue", 0, 100_001)
	require.NoError(t, err)
	w.loan("dave", "acme/loans", 10_000, 600_000)
	w.next(5)
	w.quote(dGold, 61_000)
	_, err = w.seize("dave", "acme/loans")
	require.NoError(t, err)
	third, err := w.bid("carol", "acme/loans-queue", 0, 1_000_000)
	require.NoError(t, err)
	w.next(5)
	w.reborn()
	_, err = w.seize("dave", "acme/loans")
	require.NoError(t, err)
	got := func(name string) (int64, int64) {
		return w.has(w.who(name), dGold) - dRich, w.has(w.who(name), Denom) - dRich
	}
	for round := range 2 {
		for i, bid := range []uint64{first, second, third} {
			name := []string{"alice", "bob", "carol"}[i]
			_ = w.send(&queue.MsgClaimCollateral{Signer: w.who("eve"), Queue: "acme/loans-queue", Bid: bid}, nil)
			_ = w.send(&queue.MsgRetractBid{Bidder: w.who(name), OperationId: w.op(), Queue: "acme/loans-queue", Bid: bid, Amount: dn(0)}, nil)
			gold, usd := got(name)
			t.Logf("round %d: %s has %d gold for %d", round, name, gold, -usd)
			require.LessOrEqual(t, gold*61, -usd+61, "nobody gets more than was paid for")
			require.GreaterOrEqual(t, (gold+1)*61+61, -usd)
		}
		w.SkipTime(time.Second)
		w.reborn()
	}
	q, err := w.App.Keepers.LiquidationQueueKeeper.Queues.Get(w.Ctx, "acme/loans-queue")
	require.NoError(t, err)
	require.LessOrEqual(t, w.has(q.Custody, Denom)+w.has(q.Custody, dGold), int64(6))
}
