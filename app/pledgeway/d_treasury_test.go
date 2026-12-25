package pledgeway_test

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	storetypes "cosmossdk.io/store/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	lp "github.com/terra-money/core/v2/x/alliancelp/types"
	incentives "github.com/terra-money/core/v2/x/incentives/types"
	liquidity "github.com/terra-money/core/v2/x/liquidity/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

const (
	dMoney = "acme/treasury"
	dVenue = "acme/ab"
	dDepth = 50_000_000
)

// dLimits are what the owner allows the strategist.
type dLimits struct{ slippage, divergence, turnover, trade, cost int64 }

var dUsual = dLimits{slippage: 200, divergence: 300, turnover: 5_000, trade: 50_000_000, cost: 2_000_000}

// dTreasury has a million gold, worth 100 each, and one pool to use.
type dTreasury struct{ *dWorld }

func newTreasury(t testing.TB, mode lp.FeeMode, limits dLimits, change ...func(*liquidity.Config)) *dTreasury {
	w := &dTreasury{dNew(t)}
	owner := w.who("owner")
	params := liquidity.DefaultParams()
	params.MinDelayBlocks = 2
	for _, d := range []string{"ab", "side"} {
		w.do(&lp.MsgCreateSimulatedPool{Authority: w.Gov(), Id: d, DenomA: dGold, DenomB: dSilver, FeeBps: 30, FeeMode: mode}, nil)
		w.do(&lp.MsgSimulatedProvide{Provider: w.who("lender"), Pool: d, Max: sdk.NewCoins(sdk.NewInt64Coin(dGold, dDepth), sdk.NewInt64Coin(dSilver, dDepth))}, nil)
		w.do(&lp.MsgRegisterVenue{Authority: w.Gov(), Id: "acme/" + d, Kind: lp.SimulatedKind, Pool: d}, nil)
	}
	w.do(&liquidity.MsgUpdateParams{Authority: w.Gov(), Params: params}, nil)
	w.do(&incentives.MsgCreateProgram{Owner: owner, Admin: owner, Id: "acme/rewards", Denoms: []string{dGold, dSilver}, StartHeight: w.Height() + 100_000, EpochBlocks: 10, Epochs: 2, NoticeBlocks: 1}, nil)
	c := liquidity.Config{
		Admin: w.who("riskauth"), Strategist: w.who("dave"), Unit: "USD", Routes: []string{dVenue},
		Assets:      []liquidity.Asset{{Denom: dGold, Base: "gold", Feed: "gold-usd"}, {Denom: dSilver, Base: "silver", Feed: "silver-usd"}},
		Positions:   []liquidity.Band{{Venue: dVenue, MaxBps: 8_000}},
		EpochBlocks: 12, NoticeBlocks: 1, MaxPlanBlocks: 100_000, ToleranceBps: 100, MinTrade: dn(10_000),
		Terms: lp.Terms{ReturnTo: w.who("safe"), TreasuryBps: 3_000, RetainedBps: 3_000, IncentiveBps: 4_000, IncentiveProgram: "acme/rewards"},
	}
	for _, f := range change {
		f(&c)
	}
	w.do(&liquidity.MsgCreateMandate{Owner: owner, Id: dMoney, Funders: []string{w.who("lender")}, DelayBlocks: 2, Config: c}, nil)
	rules := func(scope string, actions []string, budgets map[string]int64) {
		r := policy.Rules{Scope: scope, Admin: owner, Recovery: []string{w.who("rec1")}, RecoveryThreshold: 1, RelaxationDelayBlocks: 10,
			Grants: []policy.Grant{{Principal: w.who("dave"), Actions: actions, MaxAmount: dn(0)}}}
		for denom, capacity := range budgets {
			r.Budgets = append(r.Budgets, policy.Budget{Denom: denom, Capacity: dn(capacity), RefillPerBlock: dn(0)})
		}
		w.do(&policy.MsgSetRules{Signer: owner, Rules: r}, nil)
	}
	rules(dMoney, []string{expected.ActionRebalance, expected.ActionConvert}, map[string]int64{
		expected.LimitSlippage: limits.slippage, expected.LimitDivergence: limits.divergence, expected.LimitTurnover: limits.turnover,
		expected.LimitTrade: limits.trade, expected.LimitCost: limits.cost, dGold: dRich, dSilver: dRich,
	})
	rules(lp.PositionScope(dMoney, dVenue), []string{expected.ActionRebalance, expected.ActionProvide}, map[string]int64{expected.LimitWeight: 7_000, dGold: dRich, dSilver: dRich})
	w.gift(1_000_000)
	w.plan(6_000)
	w.next(3)
	return w
}

func (w *dTreasury) gift(gold int64) {
	w.t.Helper()
	w.do(&lp.MsgFund{Funder: w.who("lender"), OperationId: w.op(), Account: dMoney, Amount: sdk.NewCoins(sdk.NewInt64Coin(dGold, gold))}, nil)
}

func (w *dTreasury) plan(bps uint32) {
	w.t.Helper()
	w.do(&liquidity.MsgProposePlan{Strategist: w.who("dave"), Mandate: dMoney, Targets: []liquidity.Target{{Venue: dVenue, Bps: bps}}, Blocks: 90_000}, nil)
}

func (w *dTreasury) mandate() liquidity.Mandate {
	w.t.Helper()
	m, err := w.App.Keepers.LiquidityKeeper.GetMandate(w.Ctx, dMoney)
	require.NoError(w.t, err)
	return m
}

func (w *dTreasury) tick(who string) error {
	return w.send(&liquidity.MsgTick{Signer: w.who(who), Mandate: dMoney}, nil)
}

func (w *dTreasury) swap(who, pool, in string, amount int64) (int64, error) {
	var res lp.MsgSimulatedSwapResponse
	err := w.send(&lp.MsgSimulatedSwap{Trader: w.who(who), Pool: pool, Input: sdk.NewInt64Coin(in, amount), MinOutput: dn(1)}, &res)
	if err != nil {
		return 0, err
	}
	return res.Output.Amount.Int64(), nil
}

func (w *dTreasury) idle(denom string) lp.Balance {
	w.t.Helper()
	b, err := w.App.Keepers.AllianceLPKeeper.GetBalance(w.Ctx, dMoney, denom)
	require.NoError(w.t, err)
	return b
}

func (w *dTreasury) lots() lp.Position {
	w.t.Helper()
	p, err := w.App.Keepers.AllianceLPKeeper.GetPosition(w.Ctx, dMoney, dVenue)
	require.NoError(w.t, err)
	return p
}

// worth is what the account has at the prices of the oracle, if it took its
// part of the pool out, and with fees that wait to be paid.
func (w *dTreasury) worth() int64 {
	w.t.Helper()
	pool, err := w.App.Keepers.AllianceLPKeeper.GetPool(w.Ctx, dVenue)
	require.NoError(w.t, err)
	part, v := pool.Part(w.lots().Shares), int64(0)
	for _, d := range []string{dGold, dSilver} {
		b := w.idle(d)
		v += (b.Idle.Int64() + b.Pending.Int64() + part.AmountOf(d).Int64()) * w.price[d] / 1_000
	}
	return v
}

// epochs ticks in every block until some epochs are over.
func (w *dTreasury) epochs(n uint64, around func(func())) {
	w.t.Helper()
	for until := w.mandate().Epoch.Number + n; w.mandate().Epoch.Number < until || w.mandate().Epoch.Phase != liquidity.Phase_PHASE_CLOSED; {
		around(func() { _ = w.tick("keeper") })
		w.next(1)
		w.sound()
	}
}

func plainly(do func()) { do() }

// Eve trades before and after every step of the treasury, one way or the
// other. What that costs the treasury stays within the owner's limits.
func TestDTreasurySandwich(t *testing.T) {
	for _, mode := range []lp.FeeMode{lp.FeeMode_FEE_MODE_CLAIMABLE, lp.FeeMode_FEE_MODE_EMBEDDED} {
		for _, first := range []string{dGold, dSilver} {
			for _, size := range []int64{100_000, 400_000, 700_000, 1_500_000} {
				w := newTreasury(t, mode, dUsual)
				start, gold, silver := w.worth(), w.has(w.who("eve"), dGold), w.has(w.who("eve"), dSilver)
				other := map[string]string{dGold: dSilver, dSilver: dGold}[first]
				w.epochs(5, func(do func()) {
					out, err := w.swap("eve", "ab", first, size)
					require.NoError(t, err)
					do()
					_, err = w.swap("eve", "ab", other, out)
					require.NoError(t, err)
				})
				cost, turnover := int64(0), int64(0)
				receipts, err := market.Values(w.Ctx, w.App.Keepers.LiquidityKeeper.Receipts)
				require.NoError(t, err)
				for _, r := range receipts {
					cost, turnover = cost+r.Epoch.Cost.Int64(), turnover+r.Epoch.Turnover.Int64()
					require.LessOrEqual(t, r.Epoch.Turnover.MulRaw(10_000).Int64(), (r.Epoch.Base.Int64()+1)*(dUsual.turnover+1))
				}
				lost := start - w.worth()
				gain := (w.has(w.who("eve"), dGold) - gold + w.has(w.who("eve"), dSilver) - silver) * 100
				t.Logf("%s, %s first, %d: position %s, the treasury lost %d of %d (cost %d, turnover %d) and eve won %d", mode, first, size, w.lots().Shares, lost, start, cost, turnover, gain)
				require.LessOrEqual(t, cost, dUsual.cost)
				require.LessOrEqual(t, lost, turnover*dUsual.slippage/10_000+10_000)
			}
		}
	}
}

// Without a good price nothing is bought or provided. The way home needs none.
func TestDTreasuryNeedsAPriceAndItsExitDoesNot(t *testing.T) {
	for name, break_ := range map[string]func(*dTreasury){
		"stale": func(w *dTreasury) {
			w.SkipTime(25 * time.Hour)
			w.NextBlock(1)
		},
		"diverged": func(w *dTreasury) { _, err := w.swap("eve", "ab", dGold, 2_000_000); require.NoError(t, err) },
		"halted": func(w *dTreasury) {
			w.do(&lp.MsgSetSimulatedPoolState{Authority: w.Gov(), Id: "ab", State: lp.SimulatedPoolState_SIMULATED_POOL_STATE_EXIT_ONLY}, nil)
		},
		"retired": func(w *dTreasury) { w.do(&lp.MsgRetireVenue{Authority: w.Gov(), Id: dVenue}, nil) },
	} {
		w := newTreasury(t, lp.FeeMode_FEE_MODE_EMBEDDED, dUsual)
		w.epochs(2, plainly)
		require.True(t, w.lots().Shares.IsPositive())
		w.gift(3_000_000)
		break_(w)
		had, idle := w.lots().Shares, w.idle(dGold)
		for range 40 {
			_ = w.tick("eve")
			if name == "stale" {
				w.NextBlock(1)
			} else {
				w.next(1)
			}
		}
		require.True(t, w.lots().Shares.LTE(had), name)
		require.Equal(t, idle.Sold, w.idle(dGold).Sold, name)

		unwind := &lp.MsgUnwind{Signer: w.who("eve"), Account: dMoney, Venue: dVenue, Shares: dn(0)}
		require.ErrorIs(t, w.send(unwind, nil), pledgeway.ErrUnauthorized)
		require.ErrorIs(t, w.send(&lp.MsgWindDown{Signer: w.who("dave"), Account: dMoney}, nil), pledgeway.ErrUnauthorized)
		w.do(&lp.MsgWindDown{Signer: w.who("riskauth"), Account: dMoney}, nil)
		w.do(unwind, nil)
		require.True(t, w.lots().Shares.IsZero())
		for _, d := range []string{dGold, dSilver} {
			_ = w.send(&lp.MsgReturn{Signer: w.who("eve"), Account: dMoney, Denom: d}, nil)
			require.True(t, w.idle(d).Idle.IsZero(), "%s: %s stays behind", name, d)
		}
		require.Positive(t, w.has(w.who("safe"), dGold))
		w.sound()
	}
}

// Fees that a position earned belong to the treasury, also when the position
// is taken out before anyone collected them.
func TestDUnwindingLeavesNoFeesBehind(t *testing.T) {
	w := newTreasury(t, lp.FeeMode_FEE_MODE_CLAIMABLE, dUsual)
	w.epochs(3, plainly)
	for range 10 {
		out, err := w.swap("eve", "ab", dGold, 5_000_000)
		require.NoError(t, err)
		_, err = w.swap("eve", "ab", dSilver, out)
		require.NoError(t, err)
	}
	w.do(&lp.MsgWindDown{Signer: w.who("riskauth"), Account: dMoney}, nil)
	w.do(&lp.MsgUnwind{Signer: w.who("eve"), Account: dMoney, Venue: dVenue, Shares: dn(0)}, nil)
	w.epochs(3, plainly)
	custody := sdk.AccAddress(lp.CustodyAddress(dMoney)).String()
	h, err := w.App.Keepers.AllianceLPKeeper.SimulatedHolders.Get(w.Ctx, collections.Join("ab", custody))
	require.NoError(t, err)
	left := []int64{h.CreditA.Quo(sdkmath.NewIntFromBigInt(lp.Scale)).Int64(), h.CreditB.Quo(sdkmath.NewIntFromBigInt(lp.Scale)).Int64()}
	t.Logf("the pool still owes the treasury %v", left)
	require.Equal(t, []int64{0, 0}, left)
}

// A leg that cannot be paid waits, is paid once, and nobody else's money pays
// for it. Coins that somebody sends in are never counted as the book's.
func TestDTheBookClaimsOnlyWhatItHas(t *testing.T) {
	for _, mode := range []lp.FeeMode{lp.FeeMode_FEE_MODE_CLAIMABLE, lp.FeeMode_FEE_MODE_EMBEDDED} {
		w := newTreasury(t, mode, dUsual, func(c *liquidity.Config) { c.Terms.IncentiveProgram = "acme/later" })
		w.epochs(3, plainly)
		custody := sdk.AccAddress(lp.CustodyAddress(dMoney))
		require.NoError(t, w.App.Keepers.BankKeeper.SendCoins(w.Ctx, newActor("d eve").Acc(), custody, sdk.NewCoins(sdk.NewInt64Coin(dGold, 777), sdk.NewInt64Coin(dSilver, 55))))
		for range 6 {
			out, err := w.swap("eve", "ab", dGold, 5_000_000)
			require.NoError(t, err)
			_, err = w.swap("eve", "ab", dSilver, out)
			require.NoError(t, err)
			w.epochs(1, plainly)
		}
		pending := w.idle(dGold).Pending.Int64()
		require.Positive(t, pending, "%s: the program does not exist yet", mode)
		w.reborn()
		harvests, err := market.Values(w.Ctx, w.App.Keepers.AllianceLPKeeper.Harvests)
		require.NoError(t, err)
		settle := func() {
			for _, h := range harvests {
				w.do(&lp.MsgSettleHarvest{Signer: w.who("eve"), Account: dMoney, Sequence: h.Sequence}, nil)
			}
		}
		settle()
		require.Equal(t, pending, w.idle(dGold).Pending.Int64())
		// Everything else leaves, and the pending part stays paid for.
		w.do(&lp.MsgWindDown{Signer: w.who("riskauth"), Account: dMoney}, nil)
		w.do(&lp.MsgUnwind{Signer: w.who("eve"), Account: dMoney, Venue: dVenue, Shares: dn(0)}, nil)
		_ = w.send(&lp.MsgReturn{Signer: w.who("eve"), Account: dMoney, Denom: dGold}, nil)
		require.ErrorIs(t, w.send(&lp.MsgSweepUnrecognized{Signer: w.who("eve"), Account: dMoney, Denom: dGold}, nil), pledgeway.ErrUnauthorized)
		var swept lp.MsgSweepUnrecognizedResponse
		w.do(&lp.MsgSweepUnrecognized{Signer: w.who("riskauth"), Account: dMoney, Denom: dGold}, &swept)
		require.EqualValues(t, 777, swept.Amount.Int64())
		require.Error(t, w.send(&lp.MsgSweepUnrecognized{Signer: w.who("riskauth"), Account: dMoney, Denom: dGold}, nil))
		require.Equal(t, pending, w.has(custody.String(), dGold))
		w.do(&incentives.MsgCreateProgram{Owner: w.who("owner"), Admin: w.who("owner"), Id: "acme/later", Denoms: []string{dGold, dSilver}, StartHeight: w.Height() + 1_000, EpochBlocks: 10, Epochs: 2, NoticeBlocks: 1}, nil)
		held := w.has(incentives.Address().String(), dGold)
		settle()
		settle()
		require.Equal(t, pending, w.has(incentives.Address().String(), dGold)-held)
		require.Zero(t, w.has(custody.String(), dGold))
		require.True(t, w.idle(dGold).Pending.IsZero())
		w.sound()
	}
}

// Whoever sends a tick chooses its gas. Too little fails the whole call and
// skips no step.
func TestDALowGasTickSkipsNothing(t *testing.T) {
	w := newTreasury(t, lp.FeeMode_FEE_MODE_CLAIMABLE, dUsual)
	for steps := 0; steps < 12; steps++ {
		if m := w.mandate(); m.Epoch.Phase == liquidity.Phase_PHASE_CLOSED && w.Height() < m.NextEpochHeight {
			w.next(1)
			continue
		}
		msg := &liquidity.MsgTick{Signer: w.who("eve"), Mandate: dMoney}
		run := func(gas uint64) (state string, used uint64) {
			ctx, _ := w.Ctx.CacheContext()
			ctx = ctx.WithGasMeter(storetypes.NewGasMeter(gas)).WithTxBytes([]byte("gas"))
			defer func() {
				if r := recover(); r != nil {
					state, used = "", ctx.GasMeter().GasConsumed()
				}
			}()
			if _, err := w.App.MsgServiceRouter().Handler(msg)(ctx, msg); err != nil {
				return "", 0
			}
			used = ctx.GasMeter().GasConsumed()
			m, err := w.App.Keepers.LiquidityKeeper.GetMandate(ctx, dMoney)
			require.NoError(t, err)
			return m.String(), used
		}
		whole, used := run(100_000_000)
		require.NotEmpty(t, whole)
		for part := uint64(1); part <= 40; part++ {
			if got, _ := run(used * part / 40); got != "" {
				require.Equal(t, whole, got, "a tick with %d of %d gas did something else", used*part/40, used)
			}
		}
		require.NoError(t, w.tick("keeper"))
		w.next(1)
	}
	require.True(t, w.lots().Shares.IsPositive())
}

// Trades, prices, funding, plans, donations, low and high targets, restarts and
// a stop at any time. The limits hold in every epoch, the book agrees with its
// custody, and in the end everything comes home.
func TestDTreasuryRandomRuns(t *testing.T) {
	for i := range int64(*dRuns) {
		seed := *dSeed + i
		r := rand.New(rand.NewPCG(uint64(seed), 11))
		mode := []lp.FeeMode{lp.FeeMode_FEE_MODE_CLAIMABLE, lp.FeeMode_FEE_MODE_EMBEDDED}[seed%2]
		w := newTreasury(t, mode, dUsual)
		moves := 0
		for step := range *dSteps {
			switch n := r.IntN(100); {
			case n < 12:
				in := []string{dGold, dSilver}[r.IntN(2)]
				if out, err := w.swap("eve", "ab", in, 1+r.Int64N(4_000_000)); err == nil && r.IntN(10) > 0 {
					_, _ = w.swap("eve", "ab", map[string]string{dGold: dSilver, dSilver: dGold}[in], out)
				}
			case n < 15:
				w.gift(1 + r.Int64N(500_000))
			case n < 18:
				d := []string{dGold, dSilver}[r.IntN(2)]
				w.quote(d, max(50_000, w.price[d]*(970+r.Int64N(61))/1_000))
				// Somebody brings the pool back to the price.
				pool, err := w.App.Keepers.AllianceLPKeeper.GetPool(w.Ctx, dVenue)
				require.NoError(t, err)
				a, b := pool.Reserves[0].Amount.Int64()*(w.price[dGold]/1_000), pool.Reserves[1].Amount.Int64()*(w.price[dSilver]/1_000)
				if a < b {
					_, _ = w.swap("bob", "ab", dGold, max(1, (b-a)/2/(w.price[dGold]/1_000)))
				} else {
					_, _ = w.swap("bob", "ab", dSilver, max(1, (a-b)/2/(w.price[dSilver]/1_000)))
				}
			case n < 22:
				w.plan(uint32(r.IntN(8_001)))
			case n < 24:
				require.NoError(t, w.App.Keepers.BankKeeper.SendCoins(w.Ctx, newActor("d eve").Acc(), lp.CustodyAddress(dMoney), sdk.NewCoins(sdk.NewInt64Coin(dGold, 1+r.Int64N(1_000)))))
			case n < 25:
				w.do(&liquidity.MsgSetStopped{Signer: w.who("riskauth"), Mandate: dMoney, Stopped: r.IntN(5) == 0}, nil)
			case n < 27:
				if s := w.lots().Shares; s.IsPositive() {
					w.do(&lp.MsgUnwind{Signer: w.who("riskauth"), Account: dMoney, Venue: dVenue, Shares: dn(1 + r.Int64N(s.Int64())), Return: r.IntN(2) == 0}, nil)
				}
			case n < 28 && step%4 == 0:
				w.reborn()
			case n < 66:
				before, worth, shares := w.mandate().Epoch, w.worth(), w.lots().Shares
				if w.tick("eve") != nil {
					break
				}
				e := w.mandate().Epoch
				if e.Number != before.Number || e.Effects == before.Effects {
					break
				}
				moves++
				cost := e.Cost.Sub(before.Cost).Int64()
				require.LessOrEqual(t, worth-w.worth(), cost+1_000, "seed %d, step %d: a move cost more than its receipt says", seed, step)
				// Turnover leaves out what already moved in the epoch, so each trade
				// is judged by its own value.
				told := int64(0)
				for _, x := range w.told {
					if x.Type != liquidity.EventStepDone {
						continue
					}
					spent, value := int64(0), int64(0)
					for _, a := range x.Attributes {
						switch a.Key {
						case "cost":
							_, _ = fmt.Sscan(a.Value, &spent)
						case "value":
							_, _ = fmt.Sscan(a.Value, &value)
						}
					}
					told += spent
					require.LessOrEqual(t, spent*10_000, value*int64(dUsual.slippage), "seed %d, step %d: %s", seed, step, x)
				}
				require.Equal(t, cost, told, "seed %d, step %d", seed, step)
				require.LessOrEqual(t, e.Turnover.Int64()*10_000, (e.Base.Int64()+1)*(dUsual.turnover+1), "seed %d, step %d", seed, step)
				if share := w.positionValue() * 10_000 / max(1, w.worth()); share > 7_100 {
					require.True(t, w.lots().Shares.LTE(shares), "seed %d, step %d: provided up to %d bps", seed, step, share)
				}
			default:
				w.next(1)
			}
			w.sound()
		}
		require.Positive(t, moves)
		cost := sdkmath.ZeroInt()
		receipts, err := market.Values(w.Ctx, w.App.Keepers.LiquidityKeeper.Receipts)
		require.NoError(t, err)
		for _, e := range receipts {
			cost = cost.Add(e.Epoch.Cost)
		}
		require.LessOrEqual(t, cost.Int64(), dUsual.cost)
		w.do(&lp.MsgWindDown{Signer: w.who("riskauth"), Account: dMoney}, nil)
		_ = w.send(&lp.MsgUnwind{Signer: w.who("eve"), Account: dMoney, Venue: dVenue, Shares: dn(0)}, nil)
		custody := sdk.AccAddress(lp.CustodyAddress(dMoney)).String()
		for _, d := range []string{dGold, dSilver} {
			_ = w.send(&lp.MsgReturn{Signer: w.who("eve"), Account: dMoney, Denom: d}, nil)
			_ = w.send(&lp.MsgSweepUnrecognized{Signer: w.who("riskauth"), Account: dMoney, Denom: d}, nil)
			require.Zero(t, w.has(custody, d), "seed %d: %s stays behind", seed, d)
		}
		w.sound()
		t.Logf("seed %d (%s): %d moves in %d epochs, cost %s", seed, mode, moves, len(receipts), cost)
	}
}

func (w *dTreasury) positionValue() int64 {
	pool, err := w.App.Keepers.AllianceLPKeeper.GetPool(w.Ctx, dVenue)
	require.NoError(w.t, err)
	part := pool.Part(w.lots().Shares)
	return part.AmountOf(dGold).Int64()*w.price[dGold]/1_000 + part.AmountOf(dSilver).Int64()*w.price[dSilver]/1_000
}
