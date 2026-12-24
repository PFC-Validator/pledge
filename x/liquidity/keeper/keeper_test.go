package keeper_test

import (
	"errors"
	"testing"

	sdkmath "cosmossdk.io/math"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/alliancelp/testutil"
	lptypes "github.com/terra-money/core/v2/x/alliancelp/types"
	incentiveskeeper "github.com/terra-money/core/v2/x/incentives/keeper"
	incentivestypes "github.com/terra-money/core/v2/x/incentives/types"
	"github.com/terra-money/core/v2/x/liquidity/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

const (
	claimable = lptypes.FeeMode_FEE_MODE_CLAIMABLE
	embedded  = lptypes.FeeMode_FEE_MODE_EMBEDDED
	noMode    = lptypes.FeeMode_FEE_MODE_NONE
)

// 1,000 units of one asset at 25% take four epochs or more.
func TestOneAssetIsDeployedOverEpochs(t *testing.T) {
	f := newFixture(t, claimable)
	f.fund("1000000uaa")
	f.propose(5_000, 3_000, 2_000)
	f.skip(10)
	epochs := 0
	for ; epochs < 8; epochs++ {
		e := f.epoch()
		require.Empty(t, e.HeldReason)
		require.Zero(t, e.Failures)
		require.LessOrEqual(t, e.Turnover.Int64(), int64(250_000))
		if epochs < 3 {
			require.Greater(t, e.Turnover.Int64(), int64(240_000), "epoch %d stopped early", epochs)
		}
		require.True(t, e.Simulated)
		w := f.weights()
		if w[0]+w[1]+w[2] > 9_700 {
			break
		}
	}
	require.GreaterOrEqual(t, epochs, 3)
	f.near(5_000, 3_000, 2_000)
	a, err := f.book.GetAccount(f.ctx, mandate)
	require.NoError(t, err)
	require.Equal(t, lptypes.CustodyAddress(mandate).String(), a.Custody)
	// Nothing is left to do, so nothing is done.
	e := f.epoch()
	require.Zero(t, e.Effects)
	require.True(t, e.Turnover.IsZero())
}

func (f *fixture) deployed(ab, ac, bc uint32) *fixture {
	f.Helper()
	f.fund("400000uaa,300000ubb")
	f.fund("300000ucc")
	f.propose(ab, ac, bc)
	f.skip(10)
	for range 8 {
		f.epoch()
	}
	f.near(int64(ab), int64(ac), int64(bc))
	return f
}

func TestASecondPlanMovesBetweenPools(t *testing.T) {
	f := newFixture(t, claimable).deployed(4_000, 3_000, 2_000)
	before := f.shares(poolAC)
	f.propose(2_000, 3_050, 4_000)
	f.skip(10)
	for range 4 {
		e := f.epoch()
		require.LessOrEqual(t, e.Turnover.Int64(), int64(250_000))
	}
	f.near(2_000, 3_000, 4_000)
	require.Equal(t, before, f.shares(poolAC), "a position inside the tolerance was touched")
}

func TestPlansAreCancelledAndExpire(t *testing.T) {
	f := newFixture(t, claimable).deployed(4_000, 3_000, 2_000)
	next := f.propose(1_000, 1_000, 1_000)
	f.ok(f.msg.CancelPlan(f.ctx, &types.MsgCancelPlan{Signer: admin, Mandate: mandate, Plan: next}))
	f.epoch()
	f.near(4_000, 3_000, 2_000)

	f.skip(6_000)
	shares := f.shares(poolAB)
	f.trade("ab", "5000000uaa")
	e := f.epoch()
	require.Equal(t, types.HeldNoPlan, e.HeldReason)
	require.True(t, e.Value.IsPositive())
	require.Equal(t, shares, f.shares(poolAB))
	require.Positive(t, f.held(treasury, "uaa"), "fees are collected without a plan")
	require.Positive(t, f.held(treasury, "ubb"))

	// A plan waits for its notice, and an epoch keeps the one it opened with.
	f.propose(1_000, 1_000, 1_000)
	f.skip(max(f.mandate().NextEpochHeight-f.ctx.BlockHeight()-1, 0))
	f.tick()
	f.propose(0, 0, 0)
	f.finish()
	require.Equal(t, uint64(3), f.mandate().Plan.Id)
	require.Equal(t, uint64(4), f.mandate().NextPlan.Id)
	// A plan that is cancelled in the middle of an epoch moves nothing more.
	f.until(types.Phase_PHASE_REDUCE)
	f.ok(f.msg.CancelPlan(f.ctx, &types.MsgCancelPlan{Signer: owner, Mandate: mandate, Plan: 4}))
	require.Equal(t, types.HeldNoPlan, f.tick().HeldReason)
}

func TestRolesAreConfined(t *testing.T) {
	f := newFixture(t, claimable)
	f.fund("1000000uaa")
	propose := func(signer string, tt []types.Target) func() (any, error) {
		return func() (any, error) {
			return f.msg.ProposePlan(f.ctx, &types.MsgProposePlan{Strategist: signer, Mandate: mandate, Targets: tt, Blocks: 10})
		}
	}
	f.refused(pledgeway.ErrUnauthorized, propose(admin, targets(1, 1, 1)))
	f.refused(nil, propose(strategist, targets(8_001, 1, 1)))
	f.refused(nil, propose(strategist, targets(5_000, 5_000, 1)))
	f.refused(nil, propose(strategist, targets(5_000, 5_000, 0)[:2]))
	unknown := targets(1, 1, 1)
	unknown[2].Venue = "acme/zz"
	f.refused(nil, propose(strategist, unknown))
	f.refused(nil, func() (any, error) {
		return f.msg.ProposePlan(f.ctx, &types.MsgProposePlan{Strategist: strategist, Mandate: mandate, Targets: targets(1, 1, 1), Blocks: 10_001})
	})

	stop := func(signer string, stopped bool) func() (any, error) {
		return func() (any, error) {
			return f.msg.SetStopped(f.ctx, &types.MsgSetStopped{Signer: signer, Mandate: mandate, Stopped: stopped})
		}
	}
	f.ok(stop(strategist, true)())
	f.refused(pledgeway.ErrUnauthorized, stop(strategist, false))
	f.refused(pledgeway.ErrUnauthorized, stop(stranger, true))
	f.ok(stop(admin, false)())
	require.False(t, f.mandate().Stopped())
	f.ok(stop(owner, true)())
	f.ok(stop(admin, false)())
	require.True(t, f.mandate().Stopped(), "the admin lifted the owner's stop")
	f.ok(stop(owner, false)())

	for _, who := range []string{admin, strategist, stranger} {
		f.refused(pledgeway.ErrUnauthorized, func() (any, error) {
			return f.msg.ScheduleConfig(f.ctx, &types.MsgScheduleConfig{Owner: who, Mandate: mandate, Config: config()})
		})
	}
	f.refused(govtypes.ErrInvalidSigner, func() (any, error) {
		return f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: owner, Params: types.DefaultParams()})
	})
	f.refused(pledgeway.ErrUnauthorized, func() (any, error) {
		return f.lp.Unwind(f.ctx, &lptypes.MsgUnwind{Signer: strategist, Account: mandate, Venue: poolAB})
	})

	// The admin's withdrawal leaves the assets in the account.
	f.propose(5_000, 0, 0)
	f.skip(10)
	f.epoch()
	f.ok(stop(admin, true)())
	f.ok(f.lp.Unwind(f.ctx, &lptypes.MsgUnwind{Signer: admin, Account: mandate, Venue: poolAB}))
	require.True(t, f.shares(poolAB).IsZero())
	require.Zero(t, f.held(treasury, "uaa"))
	require.Greater(t, f.idle("uaa"), int64(800_000))
	require.Equal(t, types.HeldStopped, f.epoch().HeldReason)
	require.True(t, f.shares(poolAB).IsZero())
}

func TestAMissingPriceHoldsEveryMove(t *testing.T) {
	for _, mode := range []lptypes.FeeMode{claimable, embedded} {
		f := newFixture(t, mode).deployed(4_000, 3_000, 2_000)
		f.trade("ab", "5000000uaa")
		f.propose(1_000, 1_000, 6_000)
		price := f.feeds["usd/ucc"]
		delete(f.feeds, "usd/ucc")
		f.skip(10)
		shares := []sdkmath.Int{f.shares(poolAB), f.shares(poolAC), f.shares(poolBC)}
		e := f.epoch()
		require.Equal(t, types.HeldNoMark, e.HeldReason)
		require.Zero(t, e.Effects)
		require.Equal(t, shares, []sdkmath.Int{f.shares(poolAB), f.shares(poolAC), f.shares(poolBC)})
		require.Equal(t, mode == claimable, f.held(treasury, "uaa") > 0, "only a claim needs no price")
		// The next epoch goes on from there.
		f.feeds["usd/ucc"] = price
		require.Positive(t, f.epoch().Effects)
		require.Positive(t, f.held(treasury, "uaa"))
	}
}

// TR05: 60 and 40 at a price of 1, and then the second price doubles.
func TestANewPriceKeepsWhatWasSpent(t *testing.T) {
	f := newFixture(t, claimable, func(_ *types.Config, l limits) {
		l[expected.LimitTurnover] = [2]int64{10_000, 0}
		l[expected.LimitTrade] = [2]int64{10_000, 0}
		l[expected.LimitDivergence] = [2]int64{20_000, 0}
	})
	f.fund("600000uaa,400000ubb")
	f.propose(5_000, 0, 0)
	f.skip(10)
	f.until(types.Phase_PHASE_INCREASE)
	spent := f.tick().Turnover
	require.True(t, spent.IsPositive())
	delete(f.feeds, "usd/ubb")
	effects := f.mandate().Epoch.Effects
	require.Equal(t, uint32(1), f.tick().Attempts)
	require.Equal(t, effects, f.mandate().Epoch.Effects)
	f.feeds.set("ubb", 2_000_000)
	e := f.tick()
	require.True(t, e.Turnover.GT(spent), "spent capacity stays spent")
	require.InDelta(t, 1_000_000, e.Base.Int64(), 5, "a higher price does not raise the allowance")
	res, err := f.query.Valuation(f.ctx, &types.QueryValuationRequest{Mandate: mandate})
	require.NoError(t, err)
	require.InDelta(t, 1_400_000, res.Value.Int64(), 5_000)
}

func TestADivergentPoolIsLeftAlone(t *testing.T) {
	f := newFixture(t, embedded).deployed(4_000, 3_000, 2_000)
	f.trade("ab", "1000000uaa")
	f.swap("ab", "3000000uaa") // moves the price by six percent
	f.propose(1_000, 1_000, 6_000)
	f.skip(10)
	ab, ac := f.shares(poolAB), f.shares(poolAC)
	e := f.epoch()
	require.GreaterOrEqual(t, e.Failures, uint32(2), "the burn and the withdrawal are refused")
	require.Equal(t, ab, f.shares(poolAB))
	require.True(t, f.shares(poolAC).LT(ac), "the other pools go on")
	require.Zero(t, f.held(treasury, "uaa"))
	// The owner's exit asks nobody.
	f.ok(f.lp.Unwind(f.ctx, &lptypes.MsgUnwind{Signer: owner, Account: mandate, Venue: poolAB, Return: true}))
	require.True(t, f.shares(poolAB).IsZero())
	require.Positive(t, f.held(treasury, "uaa"))
}

func TestAHaltedPoolDoesNotStopTheOthers(t *testing.T) {
	f := newFixture(t, claimable).deployed(4_000, 3_000, 2_000)
	f.halt("ab", lptypes.SimulatedPoolState_SIMULATED_POOL_STATE_HALTED)
	f.trade("ac", "1000000uaa")
	f.propose(1_000, 1_000, 6_000)
	f.skip(10)
	ab, ac := f.shares(poolAB), f.shares(poolAC)
	e := f.epoch()
	require.GreaterOrEqual(t, e.Failures, uint32(2))
	require.Equal(t, ab, f.shares(poolAB))
	require.True(t, f.shares(poolAC).LT(ac))
	require.Positive(t, f.held(treasury, "ucc"))
}

func TestOneStepInABlockAndNoneEarly(t *testing.T) {
	f := newFixture(t, claimable)
	f.fund("1000000uaa")
	f.propose(5_000, 0, 0)
	f.skip(10)
	tick := func() (any, error) { return f.msg.Tick(f.ctx, &types.MsgTick{Signer: stranger, Mandate: mandate}) }
	f.tick()
	f.refused(pledgeway.ErrState, tick)
	f.reimport()
	f.refused(pledgeway.ErrState, tick)
	f.finish()
	f.skip(1)
	f.refused(pledgeway.ErrState, tick)
	f.refused(pledgeway.ErrNotFound, func() (any, error) {
		return f.msg.Tick(f.ctx, &types.MsgTick{Signer: stranger, Mandate: "acme/none"})
	})
}

func TestUnrecordedTransfersChangeNothing(t *testing.T) {
	f := newFixture(t, claimable).deployed(4_000, 3_000, 2_000)
	weights := f.weights()
	require.NoError(t, f.bank.SendCoins(f.ctx, sdk.MustAccAddressFromBech32(stranger), lptypes.CustodyAddress(mandate), coins("9000000uaa")))
	require.Equal(t, weights, f.weights())
	require.Zero(t, f.epoch().Effects)
}

func ruleBudget(f *fixture, scope, denom string, capacity int64) policytypes.Rules {
	f.Helper()
	res, err := policykeeper.NewQueryServerImpl(f.policy).Rules(f.ctx, &policytypes.QueryRulesRequest{Scope: scope})
	require.NoError(f, err)
	rules := res.Rules
	for i := range rules.Budgets {
		if rules.Budgets[i].Denom == denom {
			rules.Budgets[i].Capacity = sdkmath.NewInt(capacity)
		}
	}
	return rules
}

// A limit tightens at once and in the middle of an epoch. Loosening it takes
// the recovery quorum and its delay.
func TestLimitsTightenAtOnceAndLoosenLate(t *testing.T) {
	f := newFixture(t, claimable, func(_ *types.Config, l limits) { l[expected.LimitTrade] = [2]int64{50_000, 0} })
	f.fund("500000uaa,500000ubb")
	f.propose(8_000, 0, 0)
	f.skip(10)
	f.until(types.Phase_PHASE_INCREASE)
	require.Equal(t, int64(50_000), f.tick().Turnover.Int64())
	require.NoError(t, testutil.SetRules(f.ctx, f.policy, ruleBudget(f, mandate, expected.LimitTurnover, 700)))
	require.Equal(t, int64(70_000), f.finish().Turnover.Int64())

	loose := ruleBudget(f, mandate, expected.LimitTurnover, 2_000)
	require.Error(t, testutil.SetRules(f.ctx, f.policy, loose))
	require.Equal(t, int64(70_000), f.epoch().Turnover.Int64())
	policy := policykeeper.NewMsgServerImpl(f.policy)
	loose.Version, loose.EffectiveHeight = 0, 0
	res, err := policy.RequestRelaxation(f.ctx, &policytypes.MsgRequestRelaxation{Signer: owner, Scope: mandate, Relaxation: policytypes.Relaxation{Rules: &loose}})
	require.NoError(t, err)
	approve := func() bool {
		res, err := policy.ApproveRelaxation(f.ctx, &policytypes.MsgApproveRelaxation{Signer: testutil.Addr("recovery"), ChangeId: res.ChangeId})
		require.NoError(t, err)
		return res.Applied
	}
	require.False(t, approve(), "the delay is not over")
	require.Equal(t, int64(70_000), f.epoch().Turnover.Int64())
	require.True(t, approve())
	require.Equal(t, int64(200_000), f.epoch().Turnover.Int64())
}

func TestEachLimitBinds(t *testing.T) {
	deploy := func(change func(*types.Config, limits)) (*fixture, types.Epoch) {
		f := newFixture(t, claimable, change)
		f.fund("1000000uaa")
		f.propose(5_000, 0, 0)
		f.skip(10)
		return f, f.epoch()
	}
	for _, unit := range []string{
		expected.LimitSlippage, expected.LimitDivergence, expected.LimitTurnover, expected.LimitTrade, expected.LimitCost, "uaa",
	} {
		f, e := deploy(func(_ *types.Config, l limits) { delete(l, unit) })
		require.Zero(t, e.Effects, "%s has no limit, and that allows nothing", unit)
		require.Equal(t, int64(1_000_000), f.idle("uaa"))
	}
	// The fee alone is 30 basis points.
	_, e := deploy(func(_ *types.Config, l limits) { l[expected.LimitSlippage] = [2]int64{29, 0} })
	require.Zero(t, e.Effects)
	// A conversion budget cuts the trade, and refills.
	f, _ := deploy(func(_ *types.Config, l limits) { l["uaa"] = [2]int64{30_000, 0} })
	require.InDelta(t, 30_000, f.held(lptypes.SimulatedPoolAddress("ab").String(), "uaa")-100_000_000, 30_100)
	require.GreaterOrEqual(t, f.idle("uaa"), int64(940_000))

	// The weight limit holds whatever the target is.
	f = newFixture(t, claimable)
	require.NoError(t, testutil.SetRules(f.ctx, f.policy, positionRules(poolAB, 1_500, 1<<60)))
	f.fund("500000uaa,500000ubb")
	f.propose(5_000, 0, 0)
	f.skip(10)
	f.epoch()
	f.epoch()
	require.InDelta(t, 1_500, f.weights()[0], 1)

	// Lowering a cap below what is used stops increases and allows exits.
	require.NoError(t, testutil.SetRules(f.ctx, f.policy, ruleBudget(f, lptypes.PositionScope(mandate, poolAB), "uaa", 10)))
	before := f.shares(poolAB)
	f.epoch()
	require.Equal(t, before, f.shares(poolAB))
	f.propose(0, 0, 0)
	f.skip(10)
	f.epoch()
	f.epoch()
	require.Less(t, f.weights()[0], int64(101))
}

// TR13: the budget for trading costs spans epochs and routes.
func TestTradingCostsUseUpABudget(t *testing.T) {
	f := newFixture(t, claimable, func(_ *types.Config, l limits) { l[expected.LimitCost] = [2]int64{900, 0} })
	f.fund("1000000uaa")
	f.propose(3_000, 3_000, 3_000)
	f.skip(10)
	total := int64(0)
	for range 8 {
		total += f.epoch().Cost.Int64()
	}
	require.LessOrEqual(t, total, int64(900))
	require.Greater(t, total, int64(850))
}

func TestRelatedVenuesNeedDisclosureAndApproval(t *testing.T) {
	f := newFixture(t, claimable, func(c *types.Config, _ limits) {
		c.Routes, c.Related = []string{poolAB, poolAC}, []string{poolBC}
	})
	f.fund("500000uaa,500000ubb")
	plan := func(bc uint32, disclosure string) func() (any, error) {
		return func() (any, error) {
			return f.msg.ProposePlan(f.ctx, &types.MsgProposePlan{
				Strategist: strategist, Mandate: mandate, Targets: targets(5_000, 0, bc), Blocks: 1_000, Disclosure: disclosure,
			})
		}
	}
	f.ok(plan(0, "")())
	f.refused(nil, plan(10, ""))
	f.ok(plan(10, "owns a part of the pool")())
	f.skip(10)
	require.Equal(t, types.HeldNoPlan, f.epoch().HeldReason)
	for _, who := range []string{strategist, admin} {
		f.refused(pledgeway.ErrUnauthorized, func() (any, error) {
			return f.msg.ApprovePlan(f.ctx, &types.MsgApprovePlan{Owner: who, Mandate: mandate, Plan: 2})
		})
	}
	f.refused(pledgeway.ErrNotFound, func() (any, error) {
		return f.msg.ApprovePlan(f.ctx, &types.MsgApprovePlan{Owner: owner, Mandate: mandate, Plan: 1})
	})
	f.ok(f.msg.ApprovePlan(f.ctx, &types.MsgApprovePlan{Owner: owner, Mandate: mandate, Plan: 2}))
	require.Positive(t, f.epoch().Effects)
}

func TestConfigurationWaitsAndKeepsPositionsInSight(t *testing.T) {
	f := newFixture(t, claimable).deployed(4_000, 3_000, 2_000)
	c := config()
	c.Positions, c.Admin, c.Strategist = c.Positions[:2], stranger, trader
	schedule := func() int64 {
		res, err := f.msg.ScheduleConfig(f.ctx, &types.MsgScheduleConfig{Owner: owner, Mandate: mandate, Config: c})
		f.ok(res, err)
		return res.EffectiveHeight
	}
	require.Equal(t, f.ctx.BlockHeight()+20, schedule())
	f.refused(pledgeway.ErrUnauthorized, func() (any, error) {
		return f.msg.CancelConfig(f.ctx, &types.MsgCancelConfig{Signer: strategist, Mandate: mandate})
	})
	f.ok(f.msg.CancelConfig(f.ctx, &types.MsgCancelConfig{Signer: admin, Mandate: mandate}))
	schedule()
	f.epoch()
	require.NotNil(t, f.mandate().Pending, "it would lose sight of a position")
	f.ok(f.lp.Unwind(f.ctx, &lptypes.MsgUnwind{Signer: owner, Account: mandate, Venue: poolBC}))
	f.epoch()
	m := f.mandate()
	require.Nil(t, m.Pending)
	require.Nil(t, m.Plan, "the plan was made for the other configuration")
	require.Equal(t, stranger, m.Config.Admin)
	a, err := f.book.GetAccount(f.ctx, mandate)
	require.NoError(t, err)
	require.Equal(t, stranger, a.Admin)
	f.reimport()

	bad := config()
	bad.Assets = bad.Assets[:2]
	f.refused(nil, func() (any, error) {
		return f.msg.ScheduleConfig(f.ctx, &types.MsgScheduleConfig{Owner: owner, Mandate: mandate, Config: bad})
	})
}

// The fees go where the terms say, and the distributor gets its part once.
func TestHarvestsReachTheTreasuryAndTheDistributor(t *testing.T) {
	f := newFixture(t, claimable, func(c *types.Config, _ limits) {
		c.Terms = lptypes.Terms{ReturnTo: treasury, TreasuryBps: 6_000, RetainedBps: 2_500, IncentiveBps: 1_500, IncentiveProgram: "acme/rewards"}
	})
	msg := incentiveskeeper.NewMsgServerImpl(f.incentives)
	f.ok(msg.CreateProgram(f.ctx, &incentivestypes.MsgCreateProgram{
		Owner: owner, Admin: admin, Id: "acme/rewards", Denoms: []string{"uaa", "ubb"}, ReturnTo: treasury,
		StartHeight: 5_000, EpochBlocks: 100, Epochs: 2, NoticeBlocks: 10,
	}))
	f.deployed(4_000, 3_000, 2_000)
	f.trade("ab", "5000000uaa")
	f.ok(f.msg.SetStopped(f.ctx, &types.MsgSetStopped{Signer: owner, Mandate: mandate, Stopped: true}))
	idle := f.idle("uaa")
	f.epoch()
	treasuryPart, retained := f.held(treasury, "uaa"), f.idle("uaa")-idle
	incentive := f.held(incentivestypes.Address().String(), "uaa")
	total := treasuryPart + retained + incentive
	require.Positive(t, total)
	require.InDelta(t, total*6/10, treasuryPart, 1)
	require.InDelta(t, total*15/100, incentive, 1)
	q, err := incentiveskeeper.NewQueryServerImpl(f.incentives).Program(f.ctx, &incentivestypes.QueryProgramRequest{Id: "acme/rewards"})
	require.NoError(t, err)
	require.Equal(t, incentive, q.Budgets[0].Free.Int64())

	// The treasury's own shares earn nothing there.
	f.refused(pledgeway.ErrNotAllowed, func() (any, error) {
		return msg.Stake(f.ctx, &incentivestypes.MsgStake{Owner: lptypes.CustodyAddress(mandate).String(), OperationId: "s", Program: "acme/rewards", Gauge: 1, Amount: sdkmath.OneInt()})
	})
}

func TestSmallHarvestsWait(t *testing.T) {
	f := newFixture(t, claimable, func(c *types.Config, _ limits) { c.MinHarvest = coins("1000000uaa,1000000ubb") }).deployed(4_000, 3_000, 2_000)
	f.trade("ab", "5000000uaa")
	require.Zero(t, f.epoch().Failures)
	require.Zero(t, f.held(treasury, "uaa"))
}

// Fees that a withdrawal could not collect are collected by a later epoch,
// however small they are, and the position stays in sight until then.
func TestFeesLeftBehindAreCollectedLater(t *testing.T) {
	f := newFixture(t, claimable, func(c *types.Config, _ limits) { c.MinHarvest = coins("1000000uaa,1000000ubb") }).deployed(4_000, 3_000, 2_000)
	f.trade("bc", "5000000ubb")
	pool, down := lptypes.SimulatedPoolAddress("bc"), true
	paid := 0
	f.bank.Refuse = func(from, _ sdk.AccAddress, _ sdk.Coins) error {
		if !from.Equals(pool) {
			return nil
		}
		// The first payment of the withdrawal is that of the fees.
		if paid++; down && paid != 2 {
			return errors.New("no")
		}
		return nil
	}
	f.ok(f.lp.Unwind(f.ctx, &lptypes.MsgUnwind{Signer: owner, Account: mandate, Venue: poolBC}))
	require.True(t, f.shares(poolBC).IsZero())
	c := config()
	c.Positions = c.Positions[:2]
	f.ok(f.msg.ScheduleConfig(f.ctx, &types.MsgScheduleConfig{Owner: owner, Mandate: mandate, Config: c}))
	f.ok(f.msg.SetStopped(f.ctx, &types.MsgSetStopped{Signer: owner, Mandate: mandate, Stopped: true}))
	f.skip(20)
	require.Positive(t, f.epoch().Failures)
	require.NotNil(t, f.mandate().Pending, "it would lose sight of the fees")
	require.Zero(t, f.held(treasury, "ubb"))

	down = false
	require.Zero(t, f.epoch().Failures)
	require.Positive(t, f.held(treasury, "ubb"))
	p, err := f.book.GetPosition(f.ctx, mandate, poolBC)
	require.NoError(t, err)
	require.False(t, p.FeesOwed)
	f.epoch()
	require.Nil(t, f.mandate().Pending)
}

func TestAPriceMoveIsNoFee(t *testing.T) {
	f := newFixture(t, embedded).deployed(4_000, 3_000, 2_000)
	f.epoch()
	before := f.held(treasury, "uaa")
	f.bank.Give(f.ctx, lptypes.SimulatedPoolAddress("ab").String(), coins("1000000uaa"))
	f.feeds.set("uaa", 1_010_000)
	f.epoch()
	require.Equal(t, before, f.held(treasury, "uaa"))
}

// Everything comes home without a price, a plan, a strategist or a policy.
func TestTheOwnerCanAlwaysUnwind(t *testing.T) {
	for _, mode := range []lptypes.FeeMode{claimable, embedded, noMode} {
		f := newFixture(t, mode).deployed(4_000, 3_000, 2_000)
		clear(f.feeds)
		f.ok(f.msg.SetStopped(f.ctx, &types.MsgSetStopped{Signer: strategist, Mandate: mandate, Stopped: true}))
		_, err := policykeeper.NewMsgServerImpl(f.policy).Pause(f.ctx, &policytypes.MsgPause{Signer: testutil.Addr("guardian"), Scope: mandate, Action: "*"})
		require.NoError(t, err)
		for _, pool := range []string{"ab", "ac", "bc"} {
			f.halt(pool, lptypes.SimulatedPoolState_SIMULATED_POOL_STATE_EXIT_ONLY)
		}
		f.ok(f.lp.WindDown(f.ctx, &lptypes.MsgWindDown{Signer: admin, Account: mandate}))
		for _, venue := range []string{poolAB, poolAC, poolBC} {
			f.ok(f.lp.Unwind(f.ctx, &lptypes.MsgUnwind{Signer: stranger, Account: mandate, Venue: venue}))
		}
		for _, denom := range []string{"uaa", "ubb", "ucc"} {
			if f.idle(denom) > 0 {
				f.ok(f.lp.Return(f.ctx, &lptypes.MsgReturn{Signer: owner, Account: mandate, Denom: denom}))
			}
		}
		total := f.held(treasury, "uaa") + f.held(treasury, "ubb") + f.held(treasury, "ucc")
		require.InDelta(t, 1_000_000, total, 5_000)
		require.Zero(t, f.idle("uaa")+f.idle("ubb")+f.idle("ucc"))
		require.Equal(t, uint64(0), f.epoch().Effects)
	}
}

// With no fees and no price move the account is worth what it held, less the
// cost of the trades.
func TestReceiptsCompareWithHolding(t *testing.T) {
	f := newFixture(t, claimable)
	f.fund("1000000uaa")
	f.propose(5_000, 0, 0)
	f.skip(10)
	first := f.epoch()
	require.Equal(t, first.Value, first.Held)
	second := f.epoch()
	require.InDelta(t, 1_000_000-first.Cost.Int64(), second.Value.Int64(), 10)
	require.InDelta(t, second.Value.Int64(), second.Held.Int64(), 10)
	f.fund("50000ubb")
	f.feeds.set("uaa", 1_010_000)
	third := f.epoch()
	require.InDelta(t, third.Value.Int64(), third.Held.Int64(), 100)
	res, err := f.query.Receipts(f.ctx, &types.QueryReceiptsRequest{Mandate: mandate})
	require.NoError(t, err)
	require.Len(t, res.Receipts, 3)
	require.Equal(t, second, res.Receipts[1].Epoch)
}

func TestPricesMustBeForTheAssetAndForRealMoney(t *testing.T) {
	f := newFixture(t, claimable)
	value := func() error {
		_, err := f.query.Valuation(f.ctx, &types.QueryValuationRequest{Mandate: mandate})
		return err
	}
	require.NoError(t, value())
	price := f.feeds["usd/uaa"]
	for _, spoil := range []func(){
		func() { price.Base = "ubb" },
		func() { price.Quote = "EUR" },
		func() { price.Decimals = 99 },
		func() { price.Value = sdkmath.ZeroInt() },
		func() { price.Value = sdkmath.Int{} },
	} {
		price = f.feeds["usd/uaa"]
		spoil()
		good := f.feeds["usd/uaa"]
		f.feeds["usd/uaa"] = price
		require.ErrorIs(t, value(), pledgeway.ErrHeld)
		f.feeds["usd/uaa"] = good
	}
}

func TestGenesisRefusesInconsistentState(t *testing.T) {
	f := newFixture(t, claimable).deployed(4_000, 3_000, 2_000)
	f.propose(1, 1, 1)
	f.until(types.Phase_PHASE_REDUCE)
	f.reimport()
	for name, spoil := range map[string]func(*types.GenesisState){
		"params":    func(g *types.GenesisState) { g.Params.MaxStepGas = 0 },
		"twice":     func(g *types.GenesisState) { g.Mandates = append(g.Mandates, g.Mandates[0]) },
		"owner":     func(g *types.GenesisState) { g.Mandates[0].Owner = stranger },
		"admin":     func(g *types.GenesisState) { g.Mandates[0].Config.Admin = stranger },
		"delay":     func(g *types.GenesisState) { g.Mandates[0].DelayBlocks = 0 },
		"venue":     func(g *types.GenesisState) { g.Mandates[0].Config.Routes = []string{"acme/none"} },
		"account":   func(g *types.GenesisState) { g.Mandates[0].Id = "acme/none"; g.Receipts = nil },
		"plan":      func(g *types.GenesisState) { g.Mandates[0].Plan.Targets[0].Bps = 9_000 },
		"plan id":   func(g *types.GenesisState) { g.Mandates[0].NextPlanId = 1 },
		"phase":     func(g *types.GenesisState) { g.Mandates[0].Epoch.Phase = 0 },
		"cursor":    func(g *types.GenesisState) { g.Mandates[0].Epoch.Cursor = 9 },
		"turnover":  func(g *types.GenesisState) { g.Mandates[0].Epoch.Turnover = sdkmath.Int{} },
		"receipt":   func(g *types.GenesisState) { g.Receipts[0].Epoch.Number = 99 },
		"receipts":  func(g *types.GenesisState) { g.Receipts = append(g.Receipts, g.Receipts[0]) },
		"unmanaged": func(g *types.GenesisState) { g.Mandates = nil },
	} {
		g, err := f.k.ExportGenesis(f.ctx)
		require.NoError(t, err)
		spoil(g)
		require.Error(t, f.load(*g, false), name)
	}
}

// real is a venue that is no simulation. Nobody uses it.
type real struct{ expected.LiquidityVenue }

func (real) Pool(sdk.Context, string) (lptypes.Pool, error) {
	return lptypes.Pool{
		Address: lptypes.SimulatedPoolAddress("real"), ShareDenom: "real/shares", FeeMode: noMode, Open: true,
		Reserves: [2]sdk.Coin{sdk.NewInt64Coin("uaa", 100), sdk.NewInt64Coin("ubb", 100)}, Shares: sdkmath.NewInt(100), FeeIndex: sdkmath.ZeroInt(),
	}, nil
}

func (real) Shares(sdk.Context, sdk.AccAddress, string) (sdkmath.Int, error) {
	return sdkmath.ZeroInt(), nil
}

func TestRealMoneyNeedsRealPrices(t *testing.T) {
	f := newFixture(t, claimable)
	f.book.RegisterVenueKind("real", real{})
	f.ok(f.lp.RegisterVenue(f.ctx, &lptypes.MsgRegisterVenue{Authority: gov, Id: "acme/real", Kind: "real", Pool: "real"}))
	c := config()
	c.Assets, c.Positions, c.Routes = c.Assets[:2], []types.Band{{Venue: "acme/real", MaxBps: 5_000}}, nil
	f.ok(f.msg.CreateMandate(f.ctx, &types.MsgCreateMandate{Owner: owner, Id: "acme/second", DelayBlocks: 20, Config: c}))
	value := func() (*types.QueryValuationResponse, error) {
		return f.query.Valuation(f.ctx, &types.QueryValuationRequest{Mandate: "acme/second"})
	}
	_, err := value()
	require.ErrorIs(t, err, pledgeway.ErrHeld)
	for _, denom := range []string{"usd/uaa", "usd/ubb"} {
		p := f.feeds[denom]
		p.Simulated, p.Shadow = false, true
		f.feeds[denom] = p
	}
	_, err = value()
	require.ErrorIs(t, err, pledgeway.ErrHeld)
	for _, denom := range []string{"usd/uaa", "usd/ubb"} {
		p := f.feeds[denom]
		p.Shadow = false
		f.feeds[denom] = p
	}
	res, err := value()
	require.NoError(t, err)
	require.False(t, res.Simulated)
}

// TR06: a cap of the whole namespace counts what every account has in pools.
func TestAccountsShareTheNamespacesCap(t *testing.T) {
	for _, first := range []string{mandate, "acme/second"} {
		f := newFixture(t, claimable)
		c := config()
		f.ok(f.msg.CreateMandate(f.ctx, &types.MsgCreateMandate{Owner: owner, Id: "acme/second", DelayBlocks: 20, Config: c}))
		rules := positionRules(poolAB, 9_000, 1<<60)
		rules.Scope = lptypes.PositionScope("acme/second", poolAB)
		require.NoError(t, testutil.SetRules(f.ctx, f.policy, rules))
		require.NoError(t, testutil.SetRules(f.ctx, f.policy, testutil.Rules("acme", owner, strategist,
			[]string{expected.ActionProvide}, map[string][2]int64{"uaa": {100_000, 0}})))
		provide := func(account, amount string) error {
			f.ok(f.lp.Fund(f.ctx, &lptypes.MsgFund{Funder: owner, OperationId: f.op(), Account: account, Amount: coins(amount)}))
			_, err := f.book.Provide(f.ctx, expected.LiquidityMove{Account: account, Venue: poolAB, Operation: f.op(), Principal: strategist, Signer: strategist}, coins(amount))
			return err
		}
		second := "acme/second"
		if first == second {
			second = mandate
		}
		require.NoError(t, provide(first, "60000uaa,60000ubb"))
		require.ErrorIs(t, provide(second, "50000uaa,50000ubb"), pledgeway.ErrHeld)
		// A lower cap allows no more, and lets go of what is there.
		require.NoError(t, testutil.SetRules(f.ctx, f.policy, ruleBudget(f, "acme", "uaa", 30_000)))
		require.Error(t, provide(second, "1000uaa,1000ubb"))
		f.ok(f.lp.Unwind(f.ctx, &lptypes.MsgUnwind{Signer: owner, Account: first, Venue: poolAB}))
		require.NoError(t, provide(second, "30000uaa,30000ubb"))
	}
}

func TestAStepIsCheap(t *testing.T) {
	f := newFixture(t, claimable)
	f.fund("1000000uaa")
	f.propose(5_000, 3_000, 2_000)
	f.skip(10)
	most := uint64(0)
	for range 12 {
		f.ctx = f.ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
		if m := f.mandate(); m.Epoch.Phase == types.Phase_PHASE_CLOSED {
			f.skip(max(m.NextEpochHeight-f.ctx.BlockHeight()-1, 0))
		}
		f.skip(1)
		_, err := f.msg.Tick(f.ctx, &types.MsgTick{Signer: stranger, Mandate: mandate})
		require.NoError(t, err)
		most = max(most, f.ctx.GasMeter().GasConsumed())
	}
	t.Log("gas", most)
	require.Less(t, most, types.DefaultParams().MaxStepGas/2)
}
