package keeper_test

import (
	"errors"
	"testing"

	sdkmath "cosmossdk.io/math"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/alliancelp/keeper"
	"github.com/terra-money/core/v2/x/alliancelp/testutil"
	"github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

const (
	claimable = types.FeeMode_FEE_MODE_CLAIMABLE
	embedded  = types.FeeMode_FEE_MODE_EMBEDDED
	none      = types.FeeMode_FEE_MODE_NONE
)

func TestLotRecordsWhoWhereAndUnderWhichTerms(t *testing.T) {
	f := newFixture(t, claimable)
	lot := f.provide("10000uaa,50000ubb")
	require.Equal(t, uint64(1), lot.TermsVersion)
	require.Equal(t, manager, lot.Principal)
	require.Equal(t, coins("10000uaa,40000ubb"), lot.Provided, "only what the ratio needs is used")
	require.Equal(t, int64(20_000), lot.Shares.Int64())

	f.ok(nil, f.k.SetTerms(f.ctx, account, splitTerms()))
	f.ok(nil, f.k.SetTerms(f.ctx, account, splitTerms())) // the same terms make no version
	require.Equal(t, uint64(2), f.provide("1000uaa,4000ubb").TermsVersion)

	res, err := f.query.Lots(f.ctx, &types.QueryLotsRequest{Account: account, Venue: book})
	require.NoError(t, err)
	require.Len(t, res.Lots, 2)
	require.Equal(t, uint64(1), res.Lots[0].TermsVersion)
	view, err := f.query.Account(f.ctx, &types.QueryAccountRequest{Id: account})
	require.NoError(t, err)
	require.True(t, view.Positions[0].Simulated)
	require.Equal(t, coins("11000uaa,44000ubb"), view.Positions[0].Underlying)
	fundings, err := f.query.Fundings(f.ctx, &types.QueryFundingsRequest{Account: account})
	require.NoError(t, err)
	require.Equal(t, funder, fundings.Fundings[0].Funder)
	custody, err := f.k.IsCustody(f.ctx, view.Account.Custody)
	require.NoError(t, err)
	require.True(t, custody)
}

func TestFundingIsMeasuredAuthorizedAndOnce(t *testing.T) {
	f := newFixture(t, claimable)
	msg := &types.MsgFund{Funder: funder, OperationId: "once", Account: account, Amount: coins("5uaa")}
	f.ok(f.msg.Fund(f.ctx, msg))
	f.ok(f.msg.Fund(f.ctx, msg))
	require.Equal(t, int64(100_005), f.balance("uaa").Idle.Int64())

	try := func(change func(*types.MsgFund)) func() (any, error) {
		m := *msg
		m.OperationId = "other"
		change(&m)
		return func() (any, error) { return f.msg.Fund(f.ctx, &m) }
	}
	f.refused(pledgeway.ErrConflict, try(func(m *types.MsgFund) { m.OperationId, m.Amount = "once", coins("6uaa") }))
	f.refused(pledgeway.ErrConflict, try(func(m *types.MsgFund) {
		m.OperationId, m.Funder = "once", owner
		f.bank.Give(f.ctx, owner, coins("5uaa"))
	}))
	f.refused(pledgeway.ErrUnauthorized, try(func(m *types.MsgFund) { m.Funder = stranger }))
	f.refused(pledgeway.ErrUnauthorized, try(func(m *types.MsgFund) { m.CommunityPool = true }))
	f.refused(pledgeway.ErrNotFound, try(func(m *types.MsgFund) { m.Account = "acme/none" }))
	f.refused(nil, try(func(m *types.MsgFund) { m.Amount = nil }))
	f.bank.Disabled = true
	f.refused(nil, try(func(*types.MsgFund) {}))
	f.bank.Disabled = false

	// Governance can spend from the community pool, and both happen or neither.
	gift := try(func(m *types.MsgFund) { m.Funder, m.CommunityPool, m.Amount = gov, true, coins("70uaa") })
	f.pool.Fail = errors.New("no")
	f.refused(nil, gift)
	f.pool.Fail = nil
	f.ok(gift())
	require.Equal(t, int64(100_075), f.balance("uaa").Idle.Int64())
	f.ok(f.msg.WindDown(f.ctx, &types.MsgWindDown{Signer: admin, Account: account}))
	f.refused(pledgeway.ErrState, try(func(m *types.MsgFund) { m.OperationId = "late" }))
}

func TestUnrecognizedCoinsAreNeverDeployable(t *testing.T) {
	f := newFixture(t, claimable)
	custody := types.CustodyAddress(account)
	require.NoError(t, f.bank.SendCoins(f.ctx, sdk.MustAccAddressFromBech32(stranger), custody, coins("77uaa")))
	require.Equal(t, int64(100_000), f.balance("uaa").Idle.Int64())
	res, err := f.query.Unrecognized(f.ctx, &types.QueryUnrecognizedRequest{Account: account, Denom: "uaa"})
	require.NoError(t, err)
	require.Equal(t, int64(77), res.Amount.Int64())
	sweep := func(who string) func() (any, error) {
		return func() (any, error) {
			return f.msg.SweepUnrecognized(f.ctx, &types.MsgSweepUnrecognized{Signer: who, Account: account, Denom: "uaa"})
		}
	}
	f.refused(pledgeway.ErrUnauthorized, sweep(stranger))
	f.ok(sweep(admin)())
	require.Equal(t, int64(77), f.held(treasury, "uaa"))
	f.refused(pledgeway.ErrInsufficient, sweep(admin))
}

func TestDeployingNeedsAGrantAndALimit(t *testing.T) {
	f := newFixture(t, claimable)
	provide := func(change func(*expected.LiquidityMove), max string) func() (any, error) {
		m := f.move(book)
		change(&m)
		return func() (any, error) { return f.k.Provide(f.ctx, m, coins(max)) }
	}
	same := func(*expected.LiquidityMove) {}
	// Not even the owner may without a grant.
	f.refused(pledgeway.ErrDenied, provide(func(m *expected.LiquidityMove) { m.Principal = owner }, "1000uaa,4000ubb"))
	f.refused(pledgeway.ErrDenied, provide(func(m *expected.LiquidityMove) { m.Principal = stranger }, "1000uaa,4000ubb"))
	f.refused(pledgeway.ErrHeld, provide(same, "50001uaa,300000ubb"))
	f.refused(nil, provide(func(m *expected.LiquidityMove) { m.Operation = "" }, "1000uaa,4000ubb"))
	f.risk.Fail = pledgeway.ErrHeld
	f.refused(pledgeway.ErrHeld, provide(same, "1000uaa,4000ubb"))
	f.risk.Fail = nil

	// A position whose rules set no budget for a coin allows none of it.
	f.venue("two", claimable)
	f.position("acme/two", map[string][2]int64{"uaa": {50_000, 0}})
	f.refused(pledgeway.ErrDenied, provide(func(m *expected.LiquidityMove) { m.Venue = "acme/two" }, "1000uaa,4000ubb"))
	// One without rules allows nothing.
	f.venue("three", claimable)
	f.ok(f.k.OpenPosition(f.ctx, account, "acme/three"))
	f.refused(pledgeway.ErrDenied, provide(func(m *expected.LiquidityMove) { m.Venue = "acme/three" }, "1000uaa,4000ubb"))
	f.refused(pledgeway.ErrNotFound, provide(func(m *expected.LiquidityMove) { m.Venue = "acme/four" }, "1000uaa,4000ubb"))

	// More than is idle is refused, whatever the policy says.
	f.ok(f.msg.Return(f.ctx, &types.MsgReturn{Signer: owner, Account: account, Denom: "uaa"}))
	f.refused(pledgeway.ErrInsufficient, provide(same, "1000uaa,4000ubb"))
}

// The budget caps what is in the pool, because it comes back with the lot.
func TestExposureLimitFreesWithTheLot(t *testing.T) {
	f := newFixture(t, claimable)
	f.provide("30000uaa,120000ubb")
	f.provide("20000uaa,80000ubb")
	f.refused(pledgeway.ErrHeld, func() (any, error) { return f.k.Provide(f.ctx, f.move(book), coins("10uaa,40ubb")) })
	// Part of the first lot frees nothing yet. All of it does.
	f.ok(f.k.Withdraw(f.ctx, account, book, sdkmath.NewInt(59_999)))
	f.refused(pledgeway.ErrHeld, func() (any, error) { return f.k.Provide(f.ctx, f.move(book), coins("10uaa,40ubb")) })
	f.ok(f.k.Withdraw(f.ctx, account, book, sdkmath.OneInt()))
	f.provide("30000uaa,120000ubb")
}

func TestLoosingALimitWaits(t *testing.T) {
	f := newFixture(t, claimable)
	msg := policykeeper.NewMsgServerImpl(f.policy)
	scope := f.pos().Scope
	actions := []string{expected.ActionProvide}
	wider := testutil.Rules(scope, owner, manager, actions, map[string][2]int64{"uaa": {90_000, 0}, "ubb": {360_000, 0}})
	require.Error(t, testutil.SetRules(f.ctx, f.policy, wider), "no one can loosen at once")
	req, err := msg.RequestRelaxation(f.ctx, &policytypes.MsgRequestRelaxation{Signer: owner, Scope: scope, Relaxation: policytypes.Relaxation{Rules: &wider}})
	require.NoError(t, err)
	approve := func() bool {
		res, err := msg.ApproveRelaxation(f.ctx, &policytypes.MsgApproveRelaxation{Signer: testutil.Addr("recovery"), ChangeId: req.ChangeId})
		require.NoError(t, err)
		return res.Applied
	}
	require.False(t, approve())
	big := func() (any, error) { return f.k.Provide(f.ctx, f.move(book), coins("80000uaa,320000ubb")) }
	f.refused(pledgeway.ErrHeld, big)
	f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + testutil.RelaxationDelay)
	require.True(t, approve())
	f.ok(big())
	// Tightening is immediate, and what is out can still come home.
	require.NoError(t, testutil.SetRules(f.ctx, f.policy, testutil.Rules(scope, owner, manager, actions, map[string][2]int64{"uaa": {1, 0}, "ubb": {1, 0}})))
	f.refused(pledgeway.ErrHeld, func() (any, error) { return f.k.Provide(f.ctx, f.move(book), coins("10uaa,40ubb")) })
	f.ok(f.k.Withdraw(f.ctx, account, book, f.pos().Shares))
}

// Nothing but the pool itself can keep the capital in.
func TestUnwindAlwaysWorks(t *testing.T) {
	f := newFixture(t, claimable)
	f.provide("10000uaa,40000ubb")
	pause := func(scope string) {
		_, err := policykeeper.NewMsgServerImpl(f.policy).Pause(f.ctx, &policytypes.MsgPause{Signer: testutil.Addr("guardian"), Scope: scope, Action: "*", Reason: "stop"})
		require.NoError(t, err)
	}
	pause(f.pos().Scope)
	f.risk.Fail = pledgeway.ErrHeld
	f.refused(pledgeway.ErrHeld, func() (any, error) { return f.k.Provide(f.ctx, f.move(book), coins("10uaa,40ubb")) })
	f.ok(f.msg.RetireVenue(f.ctx, &types.MsgRetireVenue{Authority: gov, Id: book}))
	state := func(s types.SimulatedPoolState) {
		f.ok(f.msg.SetSimulatedPoolState(f.ctx, &types.MsgSetSimulatedPoolState{Authority: gov, Id: "book", State: s}))
	}
	unwind := func(who string, shares int64, back bool) func() (any, error) {
		return func() (any, error) {
			return f.msg.Unwind(f.ctx, &types.MsgUnwind{Signer: who, Account: account, Venue: book, Shares: sdkmath.NewInt(shares), Return: back})
		}
	}
	state(types.SimulatedPoolState_SIMULATED_POOL_STATE_HALTED)
	f.refused(pledgeway.ErrHeld, unwind(admin, 1_000, false))
	state(types.SimulatedPoolState_SIMULATED_POOL_STATE_EXIT_ONLY)
	f.refused(pledgeway.ErrUnauthorized, unwind(stranger, 1_000, false))
	f.refused(pledgeway.ErrInsufficient, unwind(admin, 1_000_000, false))
	f.ok(unwind(admin, 1_000, false)())
	require.Equal(t, int64(0), f.held(treasury, "uaa"))
	f.ok(unwind(owner, 1_000, true)())
	require.Equal(t, int64(500), f.held(treasury, "uaa"))

	// A destination that refuses leaves the funds idle, out of the pool.
	f.ok(f.msg.WindDown(f.ctx, &types.MsgWindDown{Signer: admin, Account: account}))
	f.bank.Blocked[treasury] = true
	res, err := unwind(stranger, 0, false)()
	f.ok(res, err)
	require.False(t, res.(*types.MsgUnwindResponse).Returned)
	require.True(t, f.pos().Shares.IsZero())
	require.Equal(t, int64(99_500), f.balance("uaa").Idle.Int64())
	delete(f.bank.Blocked, treasury)
	for _, denom := range []string{"uaa", "ubb"} {
		f.ok(f.msg.Return(f.ctx, &types.MsgReturn{Signer: stranger, Account: account, Denom: denom}))
	}
	require.Equal(t, int64(100_000), f.held(treasury, "uaa"))
	require.Equal(t, int64(400_000), f.held(treasury, "ubb"))
	f.refused(pledgeway.ErrState, func() (any, error) { return f.msg.WindDown(f.ctx, &types.MsgWindDown{Signer: admin, Account: account}) })
	f.refused(pledgeway.ErrState, func() (any, error) { return f.k.Provide(f.ctx, f.move(book), coins("10uaa,40ubb")) })
}

// TR03: 60/25/15 of 100, with an incentive module that fails.
func TestHarvestLegsSettleAloneUnderTheirOwnTerms(t *testing.T) {
	f := newFixture(t, claimable)
	f.ok(nil, f.k.SetTerms(f.ctx, account, splitTerms()))
	f.provide("10000uaa,40000ubb") // one share in a hundred and one
	collect := func(amount int64) types.Harvest {
		// The fee of 1% on 100 times 101 times the wanted amount.
		f.swap(sdk.NewInt64Coin("uaa", amount*101*100).String())
		h, err := f.k.Collect(f.ctx, account, book)
		f.ok(h, err)
		require.Len(t, h, 1)
		require.Equal(t, amount, h[0].Amount.Int64())
		return h[0]
	}
	f.incentives.fail = errors.New("not now")
	idle := f.balance("uaa").Idle
	first := collect(100)
	require.Equal(t, types.LegState_LEG_STATE_PENDING, first.Incentive.State)
	require.Equal(t, int64(60), f.held(treasury, "uaa"))
	require.Equal(t, int64(25), f.balance("uaa").Idle.Sub(idle).Int64())
	require.Equal(t, int64(15), f.balance("uaa").Pending.Int64())
	require.Equal(t, int64(0), f.held(incentiveAddress.String(), "uaa"))

	f.ok(nil, f.k.SetTerms(f.ctx, account, returnAll()))
	collect(100)
	f.reimport()
	f.incentives.fail = nil
	settle := func() (any, error) {
		return f.msg.SettleHarvest(f.ctx, &types.MsgSettleHarvest{Signer: stranger, Account: account, Sequence: first.Sequence})
	}
	f.incentives.take = 1
	f.ok(settle()) // the module took more than its leg, so the leg stays
	require.Equal(t, int64(15), f.balance("uaa").Pending.Int64())
	f.incentives.take = 0
	f.incentives.legs = map[string]sdk.Coin{}
	f.ok(settle())
	f.ok(settle())
	require.Equal(t, int64(160), f.held(treasury, "uaa"))
	require.Equal(t, int64(25), f.balance("uaa").Idle.Sub(idle).Int64())
	require.Equal(t, int64(15), f.held(incentiveAddress.String(), "uaa"))
	require.True(t, f.balance("uaa").Pending.IsZero())
	require.Equal(t, map[string]sdk.Coin{keeper.LegID(account, first.Sequence): sdk.NewInt64Coin("uaa", 15)}, f.incentives.legs)
}

// The default destination is the community pool, and a claim in two coins
// either reaches the book whole or not at all.
func TestCommunityPoolGetsAllOfTheFees(t *testing.T) {
	f := newFixture(t, claimable)
	f.ok(nil, f.k.SetTerms(f.ctx, account, types.Terms{TreasuryBps: 10_000}))
	f.provide("10000uaa,40000ubb")
	pool := f.pool.Address().String()
	a, b := f.held(pool, "uaa"), f.held(pool, "ubb")
	f.trade(2)
	f.bank.Refuse = func(from, _ sdk.AccAddress, _ sdk.Coins) error {
		if from.Equals(types.SimulatedPoolAddress("book")) {
			return errors.New("no")
		}
		return nil
	}
	f.refused(nil, func() (any, error) { return f.k.Collect(f.ctx, account, book) })
	f.bank.Refuse = nil
	h, err := f.k.Collect(f.ctx, account, book)
	f.ok(h, err)
	require.Len(t, h, 2)
	require.Equal(t, h[0].Amount.Int64(), f.held(pool, "uaa")-a)
	require.Equal(t, h[1].Amount.Int64(), f.held(pool, "ubb")-b)
	again, err := f.k.Collect(f.ctx, account, book)
	f.ok(again, err)
	require.Empty(t, again)
}

func TestEmbeddedFeesKeepTheCapital(t *testing.T) {
	f := newFixture(t, embedded)
	f.provide("50000uaa,200000ubb")
	h, err := f.k.Collect(f.ctx, account, book)
	f.ok(h, err)
	require.Empty(t, h)
	// A donation is no fee: the pool does not even see it.
	require.NoError(t, f.bank.SendCoins(f.ctx, sdk.MustAccAddressFromBech32(stranger), types.SimulatedPoolAddress("book"), coins("999uaa")))
	f.trade(20)
	before := f.pos().Shares
	h, err = f.k.Collect(f.ctx, account, book)
	f.ok(h, err)
	require.Len(t, h, 2)
	require.True(t, f.pos().Shares.LT(before))
	pool, err := f.k.GetPool(f.ctx, book)
	require.NoError(t, err)
	left := pool.Part(f.pos().Shares)
	value := types.Invariant(left.AmountOf("uaa"), left.AmountOf("ubb"))
	capital := types.Invariant(sdkmath.NewInt(49_999), sdkmath.NewInt(199_999))
	require.True(t, value.Cmp(capital) >= 0, "%s of the capital is left", left)
	// The price move alone earns nothing more.
	h, err = f.k.Collect(f.ctx, account, book)
	f.ok(h, err)
	require.Empty(t, h)
}

func TestVenueWithoutProvableFeesCollectsNothing(t *testing.T) {
	f := newFixture(t, none)
	f.provide("50000uaa,200000ubb")
	f.trade(20)
	h, err := f.k.Collect(f.ctx, account, book)
	f.ok(h, err)
	require.Empty(t, h)
	got, err := f.k.Withdraw(f.ctx, account, book, f.pos().Shares)
	f.ok(got, err)
	require.Equal(t, got, f.pos().Withdrawn, "all of it is capital")
}

func TestConvertNeedsItsOwnLimit(t *testing.T) {
	f := newFixture(t, claimable)
	convert := func(in, denom string) func() (any, error) {
		m := f.move(book)
		return func() (any, error) { return f.k.Convert(f.ctx, m, coins(in)[0], denom) }
	}
	f.refused(pledgeway.ErrDenied, convert("100uaa", "ubb"))
	require.NoError(t, testutil.SetRules(f.ctx, f.policy, testutil.Rules(account, owner, manager, []string{expected.ActionConvert}, map[string][2]int64{"uaa": {1_000, 10}})))
	f.refused(pledgeway.ErrDenied, convert("100ubb", "uaa"))
	f.refused(nil, convert("100uaa", "uaa"))
	f.refused(nil, convert("100uaa", "ucc"))
	f.refused(pledgeway.ErrHeld, convert("1001uaa", "ubb"))
	f.ok(convert("1000uaa", "ubb")())
	b := f.balance("uaa")
	require.Equal(t, int64(1_000), b.Sold.Int64())
	require.True(t, f.balance("ubb").Bought.Equal(f.balance("ubb").Idle.SubRaw(400_000)))
	f.refused(pledgeway.ErrHeld, convert("100uaa", "ubb"))
	f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + 10)
	f.ok(convert("100uaa", "ubb")())
}

// A send hook that calls back in the middle of a move gets nowhere.
// The fees leave with the shares, and those of a part too.
func TestAWithdrawalCollectsTheFees(t *testing.T) {
	f := newFixture(t, claimable)
	f.ok(nil, f.k.SetTerms(f.ctx, account, types.Terms{TreasuryBps: 10_000}))
	f.provide("10000uaa,40000ubb")
	pool := f.pool.Address().String()
	for _, shares := range []int64{1_000, 0} {
		f.trade(5)
		owed, a, b := f.uncollected(), f.held(pool, "uaa"), f.held(pool, "ubb")
		require.Positive(t, owed[0])
		require.Positive(t, owed[1])
		idle := f.balance("uaa").Idle
		res, err := f.msg.Unwind(f.ctx, &types.MsgUnwind{Signer: owner, Account: account, Venue: book, Shares: sdkmath.NewInt(shares)})
		f.ok(res, err)
		require.Equal(t, owed, [2]int64{f.held(pool, "uaa") - a, f.held(pool, "ubb") - b})
		require.Equal(t, [2]int64{}, f.uncollected())
		require.Equal(t, res.Received.AmountOf("uaa"), f.balance("uaa").Idle.Sub(idle), "fees are no capital")
	}
	require.True(t, f.pos().Shares.IsZero())
	require.False(t, f.pos().FeesOwed)
}

func TestAFailedClaimWaitsAndTheExitDoesNot(t *testing.T) {
	for name, fail := range map[string]func() error{
		"error": func() error { return errors.New("no") },
		"panic": func() error { panic("no") },
		"gas":   func() error { panic(storetypes.ErrorOutOfGas{Descriptor: "claim"}) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, claimable)
			f.provide("10000uaa,40000ubb")
			f.trade(5)
			owed := f.uncollected()
			unwind := func(who string, shares int64) func() (any, error) {
				return func() (any, error) {
					return f.msg.Unwind(f.ctx, &types.MsgUnwind{Signer: who, Account: account, Venue: book, Shares: sdkmath.NewInt(shares)})
				}
			}
			f.failClaim(fail)
			f.ok(unwind(owner, 1_000)())
			require.True(t, f.pos().FeesOwed)
			f.failClaim(fail)
			f.ok(unwind(owner, 0)())
			require.True(t, f.pos().Shares.IsZero())
			require.True(t, f.pos().FeesOwed)
			require.Equal(t, owed, f.uncollected())
			require.Zero(t, f.held(treasury, "uaa"))
			require.Equal(t, uint64(1), f.nextHarvest())
			f.reimport()

			f.refused(pledgeway.ErrUnauthorized, unwind(stranger, 0))
			f.ok(f.msg.WindDown(f.ctx, &types.MsgWindDown{Signer: owner, Account: account}))
			if name == "error" {
				f.failClaim(fail)
				f.refused(nil, unwind(stranger, 0))
			}
			f.bank.Refuse = nil
			f.ok(unwind(stranger, 0)())
			require.Equal(t, owed, [2]int64{f.held(treasury, "uaa"), f.held(treasury, "ubb")})
			require.False(t, f.pos().FeesOwed)
			f.refused(nil, unwind(stranger, 0))
		})
	}
}

func TestHookCannotReenter(t *testing.T) {
	f := newFixture(t, claimable)
	f.provide("10000uaa,40000ubb")
	calls := 0
	f.bank.Hook = func(ctx sdk.Context) error {
		calls++
		_, err := f.msg.Unwind(ctx, &types.MsgUnwind{Signer: admin, Account: account, Venue: book, Shares: sdkmath.OneInt()})
		require.ErrorIs(t, err, pledgeway.ErrState)
		return nil
	}
	f.ok(f.k.Withdraw(f.ctx, account, book, sdkmath.NewInt(5)))
	require.Positive(t, calls)
}

func TestOnlyGovernanceAdministersVenuesAndPools(t *testing.T) {
	f := newFixture(t, claimable)
	for _, do := range []func() (any, error){
		func() (any, error) {
			return f.msg.RegisterVenue(f.ctx, &types.MsgRegisterVenue{Authority: owner, Id: "acme/x", Kind: types.SimulatedKind, Pool: "book"})
		},
		func() (any, error) {
			return f.msg.RetireVenue(f.ctx, &types.MsgRetireVenue{Authority: owner, Id: book})
		},
		func() (any, error) {
			return f.msg.CreateSimulatedPool(f.ctx, &types.MsgCreateSimulatedPool{Authority: owner})
		},
		func() (any, error) {
			return f.msg.SetSimulatedPoolState(f.ctx, &types.MsgSetSimulatedPoolState{Authority: owner})
		},
		func() (any, error) {
			return f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: owner, Params: types.DefaultParams()})
		},
	} {
		f.refused(govtypes.ErrInvalidSigner, do)
	}
	register := func(id, kind, pool string) func() (any, error) {
		return func() (any, error) {
			return f.msg.RegisterVenue(f.ctx, &types.MsgRegisterVenue{Authority: gov, Id: id, Kind: kind, Pool: pool})
		}
	}
	f.refused(pledgeway.ErrConflict, register(book, types.SimulatedKind, "book"))
	f.refused(pledgeway.ErrNotAllowed, register("acme/x", "wasm", "book"))
	f.refused(pledgeway.ErrNotFound, register("acme/x", types.SimulatedKind, "none"))
	f.refused(nil, register("x", types.SimulatedKind, "book"))
	f.refused(nil, func() (any, error) { return f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov}) })
	f.refused(pledgeway.ErrUnauthorized, func() (any, error) {
		return nil, f.k.OpenAccount(f.ctx, types.Account{Id: "acme/two", Owner: stranger, Admin: admin}, returnAll())
	})
	f.refused(pledgeway.ErrConflict, func() (any, error) {
		return nil, f.k.OpenAccount(f.ctx, types.Account{Id: account, Owner: owner, Admin: admin}, returnAll())
	})
	f.bank.Blocked[treasury] = true
	f.refused(nil, func() (any, error) {
		return nil, f.k.OpenAccount(f.ctx, types.Account{Id: "acme/two", Owner: owner, Admin: admin}, returnAll())
	})
}

func (f *fixture) reimport() {
	f.Helper()
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(f, err)
	next := bare(f.T)
	// The bank and the policy move over as they are.
	for name, key := range f.keys {
		if name == types.StoreKey {
			continue
		}
		it := f.ctx.KVStore(key).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			next.ctx.KVStore(next.keys[name]).Set(it.Key(), it.Value())
		}
		require.NoError(f, it.Close())
	}
	next.ctx = next.ctx.WithBlockHeight(f.ctx.BlockHeight())
	require.NoError(f, next.k.InitGenesis(next.ctx, *g))
	require.Equal(f, testutil.Dump(f.T, f.ctx, f.keys), testutil.Dump(f.T, next.ctx, next.keys))
	next.incentives.fail, next.incentives.legs, next.ops = f.incentives.fail, f.incentives.legs, f.ops
	*f = *next
}

func TestGenesisRefusesInconsistentState(t *testing.T) {
	f := newFixture(t, claimable)
	f.ok(nil, f.k.SetTerms(f.ctx, account, splitTerms()))
	f.provide("10000uaa,40000ubb")
	f.trade(3)
	f.incentives.fail = errors.New("no")
	f.ok(f.k.Collect(f.ctx, account, book))
	f.reimport()

	one := sdkmath.OneInt()
	for name, spoil := range map[string]func(*types.GenesisState){
		"idle": func(g *types.GenesisState) { g.Balances[0].Idle = g.Balances[0].Idle.Add(one) },
		"funded": func(g *types.GenesisState) {
			g.Balances[0].Funded = g.Balances[0].Funded.Add(one)
			g.Balances[0].Idle = g.Balances[0].Idle.Add(one)
		},
		"pending":         func(g *types.GenesisState) { g.Balances[0].Pending = one },
		"no balance":      func(g *types.GenesisState) { g.Balances = nil },
		"nil amount":      func(g *types.GenesisState) { g.Balances[0].Sold = sdkmath.Int{} },
		"lot shares":      func(g *types.GenesisState) { g.Lots[0].Shares = g.Lots[0].Shares.Sub(one) },
		"lot number":      func(g *types.GenesisState) { g.Lots[0].Lot = 9 },
		"lot terms":       func(g *types.GenesisState) { g.Lots[0].TermsVersion = 9 },
		"lot twice":       func(g *types.GenesisState) { g.Lots = append(g.Lots, g.Lots[0]) },
		"scope":           func(g *types.GenesisState) { g.Positions[0].Scope = "acme/x" },
		"harvest amount":  func(g *types.GenesisState) { g.Harvests[0].Amount = g.Harvests[0].Amount.Add(one) },
		"harvest leg":     func(g *types.GenesisState) { g.Harvests[0].Retained.State = types.LegState_LEG_STATE_PENDING },
		"harvest number":  func(g *types.GenesisState) { g.Accounts[0].NextHarvest = 1 },
		"terms gap":       func(g *types.GenesisState) { g.Terms = g.Terms[1:] },
		"custody":         func(g *types.GenesisState) { g.Accounts[0].Custody = stranger },
		"venue":           func(g *types.GenesisState) { g.Venues = nil },
		"holder":          func(g *types.GenesisState) { g.SimulatedHolders = g.SimulatedHolders[1:] },
		"pool reserve":    func(g *types.GenesisState) { g.SimulatedPools[0].ReserveA = g.SimulatedPools[0].ReserveA.MulRaw(2) },
		"params":          func(g *types.GenesisState) { g.Params.MaxLots = 0 },
		"operation twice": func(g *types.GenesisState) { g.Operations = append(g.Operations, g.Operations[0]) },
	} {
		g, err := f.k.ExportGenesis(f.ctx)
		require.NoError(t, err)
		spoil(g)
		require.Error(t, f.load(*g), name)
	}
	// Only a claimable venue can owe fees.
	e := newFixture(t, embedded)
	g, err := e.k.ExportGenesis(e.ctx)
	require.NoError(t, err)
	require.NoError(t, e.load(*g))
	g.Positions[0].FeesOwed = true
	require.Error(t, e.load(*g))

	// Custody that lacks the money is refused as well.
	g, err = f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.NoError(t, f.load(*g))
	require.NoError(t, f.bank.SendCoins(f.ctx, types.CustodyAddress(account), incentiveAddress, coins("1ubb")))
	require.ErrorContains(t, f.load(*g), "lacks")
}

// load imports a state over an empty store and keeps nothing.
func (f *fixture) load(g types.GenesisState) error {
	f.Helper()
	cached, _ := f.ctx.CacheContext()
	store := cached.KVStore(f.keys[types.StoreKey])
	var stored [][]byte
	it := store.Iterator(nil, nil)
	for ; it.Valid(); it.Next() {
		stored = append(stored, it.Key())
	}
	require.NoError(f, it.Close())
	for _, key := range stored {
		store.Delete(key)
	}
	return f.k.InitGenesis(cached, g)
}
