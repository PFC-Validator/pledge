package keeper_test

import (
	"errors"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/incentives/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// 700 at 60/40 is 420 and 280. In the first gauge 75/25 of the stake earns
// 315 and 105.
func TestWeightsAndSharesDivideTheEmission(t *testing.T) {
	f := newFixture(t)
	a, b := f.gauge("lp1"), f.gauge("lp2")
	f.schedule(plan("700uaa", 0, weight(a, 6_000, 1_000), weight(b, 4_000, 1_000)))
	f.fund("700uaa")
	f.stake(alice, a, 75)
	f.stake(bob, a, 25)
	f.stake(carol, b, 10)
	f.at(200)
	require.Equal(t, int64(315), f.claim(alice, a))
	require.Equal(t, int64(105), f.claim(bob, a))
	require.Equal(t, int64(280), f.claim(carol, b))
	require.Equal(t, int64(0), f.claim(carol, b))
}

// 75 are there from the start and 25 join half way: 367.5 and 52.5.
func TestJoiningHalfWayEarnsHalf(t *testing.T) {
	f := newFixture(t)
	a := f.gauge("lp1")
	f.schedule(plan("420uaa", 0, weight(a, 10_000, 1_000)))
	f.fund("420uaa")
	f.stake(alice, a, 75)
	f.at(150)
	f.stake(bob, a, 25)
	f.at(200)
	require.Equal(t, int64(367), f.claim(alice, a))
	require.Equal(t, int64(52), f.claim(bob, a))
	require.True(t, f.budget("uaa").Owed.Equal(types.Scale), "the two halves stay credited")
}

// TR02.
func TestShortfallPauseAndRefund(t *testing.T) {
	f := newFixture(t)
	a := f.gauge("lp1")
	f.schedule(plan("100uaa", 0, weight(a, 10_000, 1_000)))
	f.fund("100uaa")
	f.stake(alice, a, 10)
	f.at(150)
	f.unstake(alice, a, 10)
	f.stake(bob, a, 10)
	f.at(200)
	require.Equal(t, int64(50), f.claim(alice, a))
	require.Equal(t, int64(50), f.claim(bob, a))
	require.True(t, f.budget("uaa").Free.IsZero())
	f.unstake(bob, a, 10)

	f.at(290)
	f.fund("60uaa")
	f.at(300) // sets 60 of 100 aside
	f.fund("40uaa")
	f.ok(f.msg.SetPaused(f.ctx, &types.MsgSetPaused{Signer: admin, Program: program, Paused: true}))
	f.at(350)
	f.stake(alice, a, 10)
	f.at(400)
	require.Equal(t, int64(30), f.claim(alice, a))
	res, err := f.query.Receipts(f.ctx, &types.QueryReceiptsRequest{Program: program})
	require.NoError(t, err)
	third := res.Receipts[4] // the third epoch's uaa
	require.Equal(t, uint64(3), third.Epoch)
	require.Equal(t, "60 40 30", third.Reserved.String()+" "+third.Shortfall.String()+" "+third.Refunded.String())
	fourth := res.Receipts[6]
	require.Equal(t, "0 100", fourth.Reserved.String()+" "+fourth.Shortfall.String())
	require.Equal(t, int64(70), f.budget("uaa").Free.Int64())
}

// TR07.
func TestCapKeepsALoneStakerFromTakingAll(t *testing.T) {
	for stake, want := range map[int64]int64{1: 1, 100_000: 420} {
		f := newFixture(t)
		a := f.gauge("lp1")
		f.schedule(plan("420uaa", 0, weight(a, 10_000, 1)))
		f.fund("420uaa")
		f.stake(alice, a, stake)
		f.at(150)
		f.ok(f.msg.SetPaused(f.ctx, &types.MsgSetPaused{Signer: owner, Program: program, Paused: true}))
		f.at(200)
		require.Equal(t, want, f.claim(alice, a))
		require.Equal(t, 420-want, f.budget("uaa").Free.Int64())
	}
}

// TR11.
func TestPlansStayInsideTheirBands(t *testing.T) {
	f := newFixture(t)
	add := func(lp string, min, max uint32) func() (any, error) {
		return func() (any, error) {
			return f.msg.AddGauge(f.ctx, &types.MsgAddGauge{Owner: owner, Program: program, LpDenom: lp, MinBps: min, MaxBps: max})
		}
	}
	f.ok(add("lp1", 0, 8_000)())
	f.ok(add("lp2", 0, 8_000)())
	f.refused(pledgeway.ErrConflict, add("lp2", 0, 8_000))
	f.refused(nil, add("lp3", 9, 8))
	f.refused(nil, add("lp3", 0, 10_001))
	f.refused(pledgeway.ErrNotFound, add("lp9", 0, 1))
	try := func(p types.Plan) func() (any, error) {
		return func() (any, error) {
			return f.msg.SchedulePlan(f.ctx, &types.MsgSchedulePlan{Owner: owner, Program: program, Plan: p})
		}
	}
	f.refused(nil, try(plan("3uaa", 0, weight(1, 7_000, 9), weight(2, 7_000, 9))))
	f.refused(nil, try(plan("3uaa", 0, weight(1, 9_000, 9), weight(2, 1_000, 9))))
	f.refused(nil, try(plan("3uaa", 5_000, weight(1, 5_000, 9))))
	f.refused(nil, try(plan("3uaa", 0, weight(2, 5_000, 9), weight(1, 5_000, 9))))
	f.refused(nil, try(plan("3ucc", 0, weight(1, 5_000, 9), weight(2, 5_000, 9))))
	f.refused(nil, try(plan("3uaa", 0, weight(1, 5_000, 0), weight(2, 5_000, 9))))
	f.refused(nil, try(plan("3uaa", 1<<32-1, weight(1, 5_001, 9), weight(2, 5_000, 9))))

	reserved := func(p types.Plan) [3]int64 {
		f := newFixture(t)
		f.gauge("lp1")
		f.gauge("lp2")
		f.schedule(p)
		f.fund("1000uaa")
		f.at(100)
		f.stake(alice, 1, 1)
		res, err := f.query.Gauges(f.ctx, &types.QueryGaugesRequest{Program: program})
		require.NoError(t, err)
		return [3]int64{res.Gauges[0].Streams[0].Amount.Int64(), res.Gauges[1].Streams[0].Amount.Int64(), f.budget("uaa").Free.Int64()}
	}
	require.Equal(t, [3]int64{2, 1, 997}, reserved(plan("3uaa", 0, weight(1, 5_000, 9), weight(2, 5_000, 9))))
	require.Equal(t, [3]int64{4, 4, 992}, reserved(plan("10uaa", 2_000, weight(1, 4_000, 9), weight(2, 4_000, 9))))
	uncapped := weight(1, 5_000, 9)
	uncapped.Caps = nil
	require.Equal(t, [3]int64{0, 1, 999}, reserved(plan("3uaa", 0, uncapped, weight(2, 5_000, 9))))
}

// TR12: the number of claims changes nothing.
func TestClaimsDoNotChangeWhatIsEarned(t *testing.T) {
	setup := func(emission string) *fixture {
		f := bare(t)
		require.NoError(t, f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
		f.bank.Give(f.ctx, owner, coins("100uaa"))
		for _, who := range []string{alice, bob, carol} {
			f.bank.Give(f.ctx, who, coins("9lp1"))
		}
		msg := f.createMsg()
		msg.EpochBlocks = 4
		f.ok(f.msg.CreateProgram(f.ctx, msg))
		f.gauge("lp1")
		f.schedule(plan(emission, 0, weight(1, 10_000, 1_000)))
		f.fund(emission)
		return f
	}
	for _, often := range []bool{false, true} {
		f := setup("2uaa")
		f.stake(alice, 1, 1)
		total := int64(0)
		for h := int64(101); h <= 104; h++ {
			f.at(h)
			if often || h == 104 {
				total += f.claim(alice, 1)
			}
		}
		require.Equal(t, int64(2), total)
	}
	f := setup("2uaa")
	f.stake(alice, 1, 1)
	f.stake(bob, 1, 2)
	for h := int64(101); h <= 104; h++ {
		f.at(h)
		f.claim(alice, 1)
		f.claim(bob, 1)
	}
	require.Equal(t, int64(0), f.held(alice, "uaa"))
	require.Equal(t, int64(1), f.held(bob, "uaa"))
	b := f.budget("uaa")
	// 2/3 for each unit of stake, rounded down in its last place.
	require.True(t, b.Owed.Equal(types.Scale.SubRaw(2)), b.Owed)
	require.Equal(t, int64(2), b.Dust.Int64())
}

func TestStakingJustBeforeACutoffEarnsNothing(t *testing.T) {
	f := newFixture(t)
	a := f.gauge("lp1")
	f.schedule(plan("1000uaa", 0, weight(a, 10_000, 1_000)))
	f.fund("5000uaa")
	f.stake(alice, a, 100)
	f.at(199)
	f.stake(bob, a, 900) // nine tenths of the stake for one block of a hundred
	f.at(200)
	f.unstake(bob, a, 900)
	f.stake(carol, a, 1_000) // in and out in the block of the cutoff
	f.unstake(carol, a, 1_000)
	require.Equal(t, int64(9), f.claim(bob, a))
	require.Equal(t, int64(0), f.claim(carol, a))
	require.Equal(t, int64(991), f.claim(alice, a))
}

// One account of 90 against ten of 9, all with the same history.
func TestSplittingAStakeGainsNothing(t *testing.T) {
	f := newFixture(t)
	a := f.gauge("lp1")
	f.schedule(plan("999uaa", 0, weight(a, 10_000, 1_000)))
	f.fund("999uaa")
	f.stake(alice, a, 90)
	var many []string
	for i := range 10 {
		who := sdk.AccAddress(append([]byte("split-account------"), byte('a'+i))).String()
		f.bank.Give(f.ctx, who, coins("9lp1"))
		f.stake(who, a, 9)
		many = append(many, who)
	}
	f.at(200)
	split := int64(0)
	for _, who := range many {
		split += f.claim(who, a)
	}
	one := f.claim(alice, a)
	require.Equal(t, int64(499), one)
	require.LessOrEqual(t, split, one)
}

func TestExactlyOncePerClaim(t *testing.T) {
	f := newFixture(t)
	a := f.gauge("lp1")
	f.schedule(plan("100uaa,50ubb", 0, weight(a, 10_000, 1_000)))
	f.fund("100uaa,50ubb")
	f.stake(alice, a, 10)
	f.at(200)
	msg := &types.MsgClaim{Owner: alice, OperationId: "claim", Program: program, Gauge: a, Denom: "uaa"}
	first, err := f.msg.Claim(f.ctx, msg)
	f.ok(first, err)
	again, err := f.msg.Claim(f.ctx, msg)
	f.ok(again, err)
	require.Equal(t, first, again)
	require.Equal(t, int64(100), f.held(alice, "uaa"))
	other := *msg
	other.Denom = "ubb"
	f.refused(pledgeway.ErrConflict, func() (any, error) { return f.msg.Claim(f.ctx, &other) })
	other.OperationId = "second"
	// A payment that fails takes nothing off the credit.
	f.bank.Refuse = func(_, to sdk.AccAddress, _ sdk.Coins) error { return errors.New("no") }
	f.refused(nil, func() (any, error) { return f.msg.Claim(f.ctx, &other) })
	f.bank.Refuse = nil
	f.ok(f.msg.Claim(f.ctx, &other))
	require.Equal(t, int64(50), f.held(alice, "ubb"))
	other.OperationId, other.Denom = "third", ""
	f.refused(pledgeway.ErrInsufficient, func() (any, error) { return f.msg.Claim(f.ctx, &other) })
	other.Denom = "ucc"
	f.refused(nil, func() (any, error) { return f.msg.Claim(f.ctx, &other) })
}

func TestExitsWorkInEveryState(t *testing.T) {
	f := newFixture(t)
	a, b := f.gauge("lp1"), f.gauge("lp2")
	f.schedule(plan("1000uaa", 0, weight(a, 5_000, 1_000), weight(b, 5_000, 1_000)))
	f.fund("5000uaa")
	f.stake(alice, a, 10)
	f.stake(bob, b, 10)
	f.at(150)
	f.ok(f.msg.SetPaused(f.ctx, &types.MsgSetPaused{Signer: owner, Program: program, Paused: true}))
	f.unstake(alice, a, 1)
	f.ok(f.msg.RetireGauge(f.ctx, &types.MsgRetireGauge{Owner: owner, Program: program, Gauge: a}))
	f.refused(pledgeway.ErrState, func() (any, error) { return f.msg.Stake(f.ctx, f.stakeMsg(alice, a, 1)) })
	f.refused(pledgeway.ErrState, func() (any, error) {
		return f.msg.RetireGauge(f.ctx, &types.MsgRetireGauge{Owner: owner, Program: program, Gauge: a})
	})
	f.at(175)
	f.unstake(alice, a, 9)
	require.Equal(t, int64(250), f.claim(alice, a))
	require.Equal(t, int64(4_250), f.budget("uaa").Free.Int64(), "half of the first gauge's 500 came back")
	f.ok(f.msg.RetireProgram(f.ctx, &types.MsgRetireProgram{Owner: owner, Program: program}))
	f.at(1_000)
	require.Equal(t, int64(375), f.claim(bob, b))
	f.unstake(bob, b, 10)
	require.Equal(t, int64(1_000_000), f.held(bob, "lp2"))
	f.refused(pledgeway.ErrState, func() (any, error) {
		return f.msg.Fund(f.ctx, &types.MsgFund{Funder: owner, OperationId: "late", Program: program, Amount: coins("1uaa")})
	})
	f.refused(pledgeway.ErrState, func() (any, error) {
		return f.msg.SchedulePlan(f.ctx, &types.MsgSchedulePlan{Owner: owner, Program: program, Plan: plan("1uaa", 10_000)})
	})
	f.ok(f.msg.Withdraw(f.ctx, &types.MsgWithdraw{Signer: owner, OperationId: "rest", Program: program, Amount: coins("4375uaa")[0]}))
	require.Equal(t, int64(0), f.held(types.Address().String(), "uaa"))
	require.Equal(t, int64(4_375), f.held(treasury, "uaa"))
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Empty(t, g.Positions)
}

func TestPlanWaitsForItsNoticeAndACutoff(t *testing.T) {
	f := newFixture(t)
	a := f.gauge("lp1")
	f.schedule(plan("100uaa", 0, weight(a, 10_000, 1_000)))
	f.fund("10000uaa")
	f.stake(alice, a, 1)
	cutoff := func(at, want int64) {
		f.at(at)
		res, err := f.msg.SchedulePlan(f.ctx, &types.MsgSchedulePlan{Owner: owner, Program: program, Plan: plan("200uaa", 0, weight(a, 10_000, 1_000))})
		f.ok(res, err)
		require.Equal(t, want, res.Cutoff)
	}
	cutoff(190, 200) // the notice ends exactly at the cutoff
	cutoff(191, 300) // and this one replaces it
	f.at(300)
	require.Equal(t, int64(200), f.claim(alice, a))
	f.at(400)
	require.Equal(t, int64(200), f.claim(alice, a))
	cutoff(490, 500)
	f.at(491)
	f.refused(pledgeway.ErrExpired, func() (any, error) {
		return f.msg.SchedulePlan(f.ctx, &types.MsgSchedulePlan{Owner: owner, Program: program, Plan: plan("1uaa", 0, weight(a, 10_000, 1))})
	})
	// The term ends, whatever is left.
	f.at(10_000)
	require.Equal(t, int64(400), f.claim(alice, a))
	require.Equal(t, int64(9_200), f.budget("uaa").Free.Int64())
}

func TestOnlyRecordedMoneyIsBudget(t *testing.T) {
	f := newFixture(t)
	a := f.gauge("lp1")
	f.schedule(plan("100uaa", 0, weight(a, 10_000, 1_000)))
	f.stake(alice, a, 1)
	require.NoError(t, f.bank.SendCoins(f.ctx, sdk.MustAccAddressFromBech32(owner), types.Address(), coins("500uaa")))
	f.at(200)
	require.Equal(t, int64(0), f.claim(alice, a))
	fund := func(who string, pool bool, amount string) func() (any, error) {
		return func() (any, error) {
			return f.msg.Fund(f.ctx, &types.MsgFund{Funder: who, OperationId: "x", Program: program, Amount: coins(amount), CommunityPool: pool})
		}
	}
	f.refused(pledgeway.ErrUnauthorized, fund(alice, false, "1uaa"))
	f.refused(pledgeway.ErrUnauthorized, fund(owner, true, "1uaa"))
	f.refused(nil, fund(owner, false, "1ucc"))
	f.refused(nil, fund(owner, false, ""))
	f.bank.Disabled = true
	f.refused(nil, fund(owner, false, "1uaa"))
	f.bank.Disabled = false
	f.ok(fund(gov, true, "7uaa")())
	require.Equal(t, int64(7), f.budget("uaa").Funded.Int64())

	take := func(who, amount string) func() (any, error) {
		return func() (any, error) {
			return f.msg.Withdraw(f.ctx, &types.MsgWithdraw{Signer: who, OperationId: "w", Program: program, Amount: coins(amount)[0]})
		}
	}
	f.refused(pledgeway.ErrInsufficient, take(owner, "8uaa"))
	f.refused(pledgeway.ErrUnauthorized, take(admin, "7uaa"))
	f.ok(take(gov, "7uaa")())
	require.Equal(t, int64(7), f.held(treasury, "uaa"))
}

func TestHarvestLegIsReceivedOnce(t *testing.T) {
	f := newFixture(t)
	from := sdk.MustAccAddressFromBech32(owner)
	receive := func(leg, amount string) func() (any, error) {
		return func() (any, error) { return nil, f.k.ReceiveHarvest(f.ctx, from, program, leg, coins(amount)[0]) }
	}
	f.ok(receive("alliancelp/acme/main/1", "15uaa")())
	f.refused(pledgeway.ErrConflict, receive("alliancelp/acme/main/1", "15uaa"))
	f.refused(nil, receive("", "15uaa"))
	f.ok(receive("alliancelp/acme/main/2", "15ucc")())
	require.Equal(t, int64(15), f.budget("uaa").Free.Int64())
	f.ok(f.msg.RetireProgram(f.ctx, &types.MsgRetireProgram{Owner: owner, Program: program}))
	f.ok(receive("alliancelp/acme/main/3", "5uaa")())
	f.ok(f.msg.Withdraw(f.ctx, &types.MsgWithdraw{Signer: owner, OperationId: "w", Program: program, Amount: coins("20uaa")[0]}))
	f.ok(f.msg.Withdraw(f.ctx, &types.MsgWithdraw{Signer: owner, OperationId: "v", Program: program, Amount: coins("15ucc")[0]}))
}

func TestStakesAreMeasuredBoundedAndNotTheTreasurys(t *testing.T) {
	f := newFixture(t)
	a := f.gauge("lp1")
	stake := func(who string, n sdkmath.Int) func() (any, error) {
		m := f.stakeMsg(who, a, 1)
		m.Amount = n
		return func() (any, error) { return f.msg.Stake(f.ctx, m) }
	}
	f.refused(pledgeway.ErrNotAllowed, stake(custody, sdkmath.NewInt(5)))
	f.refused(nil, stake(alice, sdkmath.ZeroInt()))
	f.refused(nil, stake(alice, sdkmath.Int{}))
	f.refused(nil, stake(alice, sdkmath.NewInt(1_000_001)))
	f.bank.Give(f.ctx, alice, sdk.NewCoins(sdk.NewCoin("lp1", types.Scale)))
	f.refused(pledgeway.ErrLimit, stake(alice, types.Scale))
	f.ok(stake(alice, types.MaxStaked)())
	f.refused(pledgeway.ErrLimit, stake(bob, sdkmath.OneInt()))
	f.refused(pledgeway.ErrInsufficient, func() (any, error) {
		return f.msg.Unstake(f.ctx, &types.MsgUnstake{Owner: bob, OperationId: "u", Program: program, Gauge: a, Amount: sdkmath.OneInt()})
	})
}

func TestHookCannotReenter(t *testing.T) {
	f := newFixture(t)
	a := f.gauge("lp1")
	f.stake(alice, a, 10)
	calls := 0
	f.bank.Hook = func(ctx sdk.Context) error {
		calls++
		_, err := f.msg.Unstake(ctx, &types.MsgUnstake{Owner: alice, OperationId: "again", Program: program, Gauge: a, Amount: sdkmath.NewInt(10)})
		require.ErrorIs(t, err, pledgeway.ErrState)
		return nil
	}
	f.unstake(alice, a, 10)
	require.Equal(t, 1, calls)
}

// A long silence is caught up in steps, with the same result.
func TestBacklogIsProcessedInBoundedSteps(t *testing.T) {
	f := newFixture(t)
	msg := f.createMsg()
	msg.Id, msg.EpochBlocks, msg.Epochs = "acme/long", 1, 100
	f.ok(f.msg.CreateProgram(f.ctx, msg))
	f.at(10_000)
	withdraw := func() (any, error) {
		return f.msg.SetPaused(f.ctx, &types.MsgSetPaused{Signer: owner, Program: "acme/long", Paused: true})
	}
	f.refused(pledgeway.ErrState, withdraw)
	q, err := f.query.Program(f.ctx, &types.QueryProgramRequest{Id: "acme/long"})
	require.NoError(t, err)
	require.Equal(t, uint64(101-32), q.Backlog)
	require.Equal(t, int64(132), q.Height)
	for want := uint64(101 - 32); ; want -= min(want, 32) {
		res, err := f.msg.Advance(f.ctx, &types.MsgAdvance{Signer: stranger, Program: "acme/long"})
		f.ok(res, err)
		require.Equal(t, want, res.Backlog)
		if want == 0 {
			require.Equal(t, uint64(101), res.Epoch)
			break
		}
	}
	f.ok(withdraw())
}

func TestOwnersAndGovernance(t *testing.T) {
	f := newFixture(t)
	f.gauge("lp1")
	create := func(change func(*types.MsgCreateProgram)) func() (any, error) {
		m := f.createMsg()
		m.Id = "acme/two"
		change(m)
		return func() (any, error) { return f.msg.CreateProgram(f.ctx, m) }
	}
	f.refused(pledgeway.ErrConflict, create(func(m *types.MsgCreateProgram) { m.Id = program }))
	f.refused(pledgeway.ErrUnauthorized, create(func(m *types.MsgCreateProgram) { m.Owner = stranger }))
	f.refused(nil, create(func(m *types.MsgCreateProgram) { m.StartHeight = 10 }))
	f.refused(nil, create(func(m *types.MsgCreateProgram) { m.Denoms = []string{"ubb", "uaa"} }))
	f.refused(nil, create(func(m *types.MsgCreateProgram) { m.NoticeBlocks = 0 }))
	f.refused(pledgeway.ErrLimit, create(func(m *types.MsgCreateProgram) { m.Epochs = 1_001 }))
	f.bank.Blocked[treasury] = true
	f.refused(nil, create(func(*types.MsgCreateProgram) {}))
	for _, do := range []func() (any, error){
		func() (any, error) {
			return f.msg.AddGauge(f.ctx, &types.MsgAddGauge{Owner: admin, Program: program, LpDenom: "lp2"})
		},
		func() (any, error) {
			return f.msg.SchedulePlan(f.ctx, &types.MsgSchedulePlan{Owner: admin, Program: program})
		},
		func() (any, error) {
			return f.msg.RetireGauge(f.ctx, &types.MsgRetireGauge{Owner: admin, Program: program, Gauge: 1})
		},
		func() (any, error) {
			return f.msg.RetireProgram(f.ctx, &types.MsgRetireProgram{Owner: admin, Program: program})
		},
		func() (any, error) {
			return f.msg.SetPaused(f.ctx, &types.MsgSetPaused{Signer: admin, Program: program})
		},
		func() (any, error) {
			return f.msg.SetPaused(f.ctx, &types.MsgSetPaused{Signer: stranger, Program: program, Paused: true})
		},
	} {
		f.refused(pledgeway.ErrUnauthorized, do)
	}
	f.refused(govtypes.ErrInvalidSigner, func() (any, error) {
		return f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: owner, Params: types.DefaultParams()})
	})
	f.refused(nil, func() (any, error) { return f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov}) })
}

func TestGenesisRefusesInconsistentState(t *testing.T) {
	f := newFixture(t)
	a := f.gauge("lp1")
	f.schedule(plan("100uaa", 0, weight(a, 10_000, 1_000)))
	f.fund("170uaa")
	f.stake(alice, a, 3)
	f.stake(bob, a, 4)
	f.at(133)
	f.claim(alice, a)
	f.reimport()
	one := sdkmath.OneInt()
	for name, spoil := range map[string]func(*types.GenesisState){
		"free": func(g *types.GenesisState) { g.Budgets[0].Free = g.Budgets[0].Free.Add(one) },
		"funded": func(g *types.GenesisState) {
			g.Budgets[0].Funded = g.Budgets[0].Funded.Add(one)
			g.Budgets[0].Free = g.Budgets[0].Free.Add(one)
		},
		"credit": func(g *types.GenesisState) {
			g.Positions[0].Credits[0].Amount = g.Positions[0].Credits[0].Amount.Add(one)
		},
		"index":      func(g *types.GenesisState) { g.Positions[0].Credits[0].Index = g.Gauges[0].Streams[0].Index.Add(one) },
		"stake":      func(g *types.GenesisState) { g.Positions[0].Staked = g.Positions[0].Staked.Add(one) },
		"position":   func(g *types.GenesisState) { g.Positions = g.Positions[1:] },
		"twice":      func(g *types.GenesisState) { g.Positions = append(g.Positions, g.Positions[0]) },
		"earned":     func(g *types.GenesisState) { g.Gauges[0].Streams[0].Earned = g.Gauges[0].Streams[0].Earned.Add(one) },
		"remainder":  func(g *types.GenesisState) { g.Gauges[0].Streams[0].Remainder = sdkmath.NewInt(700) },
		"amount":     func(g *types.GenesisState) { g.Gauges[0].Streams[0].Amount = sdkmath.Int{} },
		"ahead":      func(g *types.GenesisState) { g.Gauges[0].Height = 201 },
		"no budget":  func(g *types.GenesisState) { g.Budgets = nil },
		"no funding": func(g *types.GenesisState) { g.Fundings = nil },
		"no receipt": func(g *types.GenesisState) { g.Receipts = g.Receipts[1:] },
		"epoch":      func(g *types.GenesisState) { g.Programs[0].Epoch = 2 },
		"plan":       func(g *types.GenesisState) { g.Programs[0].Plan.IdleBps = 1 },
		"gauge id":   func(g *types.GenesisState) { g.Programs[0].NextGauge = 5 },
		"params":     func(g *types.GenesisState) { g.Params.MaxAdvance = 0 },
	} {
		g, err := f.k.ExportGenesis(f.ctx)
		require.NoError(t, err)
		spoil(g)
		require.Error(t, f.load(*g, false), name)
	}
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.NoError(t, f.load(*g, false))
	require.NoError(t, f.bank.SendCoins(f.ctx, types.Address(), sdk.MustAccAddressFromBech32(stranger), coins("1lp1")))
	require.ErrorContains(t, f.load(*g, false), "holds")
}
