package keeper_test

import (
	"context"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	riskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	risktypes "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
	"github.com/terra-money/core/v2/x/poolguard/keeper"
	"github.com/terra-money/core/v2/x/poolguard/types"
)

const plenty = 100_000_000

// reason checks that a refusal names its reason.
func (f *fixture) reason(reason string, do func() error) {
	f.t.Helper()
	err := f.refused(pledgeway.ErrNotAllowed, do)
	f.Contains(pledgeway.Reasons(err), reason)
}

func (f *fixture) risky() risktypes.QueryServer { return riskkeeper.NewQueryServerImpl(f.risk.K) }

func (f *fixture) effective() risktypes.State {
	f.t.Helper()
	r, err := f.risky().EffectiveState(f.ctx, &risktypes.QueryEffectiveStateRequest{Scope: scope})
	f.NoError(err)
	return r.State
}

func (f *fixture) used(budget string) (used, reserved int64) {
	f.t.Helper()
	r, err := f.risky().RiskBudget(f.ctx, &risktypes.QueryRiskBudgetRequest{Scope: scope, Budget: budget})
	f.NoError(err)
	return r.Used.Int64(), r.Reserved.Int64()
}

// meet moves the reference to where the pool is.
func (f *fixture) meet() {
	f.t.Helper()
	price, err := f.state().Price()
	f.NoError(err)
	f.prices.Set(f.ctx, gold, usd, price.Int64(), 18)
}

// m-01, the part that works. The numbers of the constant product are worked
// out by hand.
func TestOrdinaryOperations(t *testing.T) {
	f := setup(t, constant(), scopeVersion(plenty))
	p := f.state()
	f.Equal([]sdkmath.Int{n(1_000_000), n(1_000_000)}, p.Reserves)
	f.Equal(int64(1_000_000), f.shares(owner))

	// 1000000 - ceil(10^12 / 1010000) = 9900, less ceil(0.3%) = 30.
	quote, err := f.qry.Quote(f.ctx, &types.QueryQuoteRequest{Pool: pool, Denom: gold, Amount: "10000"})
	f.NoError(err)
	before := f.of(alice, usd)
	got, err := f.swap(alice, gold, 10_000)
	f.NoError(err)
	f.Equal(int64(9_870), got)
	f.Equal(int64(9_870), f.of(alice, usd)-before)
	r, err := f.qry.Receipt(f.ctx, &types.QueryReceiptRequest{Pool: pool, Id: 2})
	f.NoError(err)
	f.Equal(quote.Receipt.Received, r.Receipt.Received)
	f.Equal("30uusd", sdk.Coins(r.Receipt.Fees).String())
	f.Equal("9900uusd", sdk.Coins(r.Receipt.Outflow).String())
	f.Equal(uint64(1), r.Receipt.GuardVersion)
	f.NotEqual(r.Receipt.Before, r.Receipt.After)
	f.Equal(sdkmath.NewInt(1_000), r.Receipt.Reference.Mantissa)
	p = f.state()
	f.Equal([]sdkmath.Int{n(1_010_000), n(990_100)}, p.Reserves)
	f.Equal([]sdkmath.Int{n(0), n(30)}, p.Fees)
	digest, err := p.Digest(markettest.ChainID)
	f.NoError(err)
	f.Equal(digest, r.Receipt.After)

	// A tenth of the pool, rounded up in the pool's favour.
	f.add(alice, 101_000, 1_000_000)
	f.Equal(int64(100_000), f.shares(alice))
	f.Equal([]sdkmath.Int{n(1_111_000), n(1_089_110)}, f.state().Reserves)

	coins, err := f.exit(alice, 50_000)
	f.NoError(err)
	f.Equal("50500ugold,49505uusd", sdk.Coins(coins).String())
	f.Equal(int64(50_000), f.shares(alice))

	// Fees belong to whoever had shares when they were earned.
	_, err = f.claim(alice)
	f.ErrorIs(err, pledgeway.ErrState)
	coins, err = f.claim(owner)
	f.NoError(err)
	f.Equal("29uusd", sdk.Coins(coins).String())
	f.NoError(f.k.CheckInvariant(f.ctx))
	f.restart()
}

// m-01, the part that has to fail. Nothing moves in any of these.
func TestUnsafeOperationsMoveNothing(t *testing.T) {
	f := setup(t, constant(), scopeVersion(plenty))
	f.add(alice, 100_000, 100_000)
	swap := func(denom string, amount int64) func() error {
		return func() error { _, err := f.swap(alice, denom, amount); return err }
	}

	// A candidate that no curve made, as a faulty adapter would.
	p := f.state()
	bad := p.Copy()
	bad.Reserves[1] = bad.Reserves[1].SubRaw(1)
	r := types.Receipt{Pool: pool, Action: types.ActionSwap}
	f.reason(types.ReasonInvariant, func() error { return f.k.Check(f.ctx, p, bad, &r) })
	f.ErrorIs(keeper.Proportional(p, bad), pledgeway.ErrNotAllowed)
	bad = p.Copy()
	bad.Shares = bad.Shares.AddRaw(1)
	f.reason(types.ReasonInvariant, func() error { return f.k.Check(f.ctx, p, bad, &r) })

	// Custody that changes by anything but what was simulated.
	f.bank.Short = 1
	f.refused(pledgeway.ErrInsufficient, swap(gold, 1_000))
	f.refused(pledgeway.ErrInsufficient, func() error {
		_, err := f.msg.AddLiquidity(f.ctx, &types.MsgAddLiquidity{Owner: alice, OperationId: f.op(), Pool: pool, GuardVersion: 1, MaxAmounts: []sdkmath.Int{n(1_000), n(1_000)}, MinShares: n(0)})
		return err
	})
	f.bank.Short = 0
	custody := markettest.Addr(p.Custody)
	f.bank.Hook = func(ctx sdk.Context) error { f.bank.Add(ctx, custody, usd, n(5)); return nil }
	f.refused(pledgeway.ErrState, swap(gold, 1_000))
	f.bank.Hook = nil
	f.bank.Fail[alice] = pledgeway.ErrState
	f.refused(pledgeway.ErrState, swap(gold, 1_000))
	f.refused(pledgeway.ErrState, func() error { _, err := f.exit(alice, 100); return err })
	delete(f.bank.Fail, alice)
	f.bank.Blocked = alice
	f.Error(swap(gold, 1_000)())
	f.bank.Blocked = ""

	// One operation takes too much, or all of a block moves the price too far.
	f.reason(types.ReasonOutflow, swap(gold, 130_000))
	f.reason(types.ReasonPriceMove, swap(gold, 70_000))
	f.NoError(swap(gold, 30_000)())
	f.reason(types.ReasonPriceMove, swap(gold, 40_000))

	// The floor holds at equality. The price follows, so only it is in the way.
	for f.state().Reserves[1].GT(n(130_000)) {
		f.advance(1, 6)
		f.meet()
		f.NoError(swap(gold, f.state().Reserves[0].QuoRaw(25).Int64())())
	}
	f.advance(1, 6)
	f.reason(types.ReasonFloor, func() error {
		p, bad := f.state(), f.state()
		bad.Reserves = []sdkmath.Int{bad.Reserves[0].MulRaw(2), n(99_999)}
		return f.k.Check(f.ctx, p, bad, &r)
	})
	f.NoError(f.k.CheckInvariant(f.ctx))
}

func TestCallerLimits(t *testing.T) {
	f := setup(t, constant(), scopeVersion(plenty))
	msg := types.MsgSwap{Trader: alice, OperationId: "one", Pool: pool, GuardVersion: 1, Amount: sdk.NewInt64Coin(gold, 10_000), MinReceived: n(9_871)}
	send := func(edit func(m *types.MsgSwap)) func() error {
		return func() error { m := msg; edit(&m); _, err := f.msg.Swap(f.ctx, &m); return err }
	}
	f.refused(pledgeway.ErrInsufficient, send(func(*types.MsgSwap) {}))
	msg.MinReceived = n(9_870)
	f.reason(types.ReasonGuardChange, send(func(m *types.MsgSwap) { m.GuardVersion = 2 }))
	f.refused(pledgeway.ErrExpired, send(func(m *types.MsgSwap) { m.Deadline.Height = f.ctx.BlockHeight() }))
	f.refused(pledgeway.ErrNotAllowed, send(func(m *types.MsgSwap) { m.Amount.Denom = "uother" }))
	f.refused(pledgeway.ErrLimit, send(func(m *types.MsgSwap) { m.Amount.Amount = n(0) }))
	f.refused(pledgeway.ErrLimit, send(func(m *types.MsgSwap) { m.Amount.Amount = n(1).MulRaw(1 << 62).MulRaw(1 << 62).MulRaw(1 << 10) }))
	f.refused(pledgeway.ErrInsufficient, send(func(m *types.MsgSwap) { m.Amount.Amount, m.MinReceived = n(1), n(0) }))
	f.refused(pledgeway.ErrNotFound, send(func(m *types.MsgSwap) { m.Pool = "acme/none" }))
	f.refused(pledgeway.ErrInsufficient, func() error { _, err := f.exit(owner, 1_000_001); return err })
	f.refused(pledgeway.ErrInsufficient, func() error { _, err := f.exitOne(alice, gold, 1); return err })
	f.refused(pledgeway.ErrState, func() error { _, err := f.exitOne(owner, gold, 1_000_000); return err })

	// A policy can refuse a trade. It cannot hold what belongs to shares.
	f.policy.Refuse[pool] = pledgeway.ErrHeld
	f.refused(pledgeway.ErrHeld, send(func(*types.MsgSwap) {}))
	_, err := f.exit(owner, 1_000)
	f.NoError(err)
	delete(f.policy.Refuse, pool)

	// An exact retry gives the first answer and another message is refused.
	first, err := f.msg.Swap(f.ctx, &msg)
	f.NoError(err)
	spent := f.of(alice, gold)
	again, err := f.msg.Swap(f.ctx, &msg)
	f.NoError(err)
	f.Equal(first, again)
	f.Equal(spent, f.of(alice, gold))
	f.refused(pledgeway.ErrConflict, send(func(m *types.MsgSwap) { m.MinReceived = n(1) }))
}

func TestSetup(t *testing.T) {
	f := bare(t)
	f.NoError(f.k.InitGenesis(f.ctx, *types.DefaultGenesis()))
	good := types.MsgCreatePool{Owner: owner, GuardAuthority: guard, Id: pool, Denoms: []string{gold, usd}, NoticeBlocks: 5, Curve: pcl(), Bounds: bounds()}
	for name, edit := range map[string]func(m *types.MsgCreatePool){
		"not independent":      func(m *types.MsgCreatePool) { m.GuardAuthority = owner },
		"one asset":            func(m *types.MsgCreatePool) { m.Denoms = []string{gold, gold} },
		"out of order":         func(m *types.MsgCreatePool) { m.Denoms = []string{usd, gold} },
		"no notice":            func(m *types.MsgCreatePool) { m.NoticeBlocks = 0 },
		"no floor":             func(m *types.MsgCreatePool) { m.Bounds.MinReserves[0] = n(0) },
		"no outflow limit":     func(m *types.MsgCreatePool) { m.Bounds.MaxOutflowBps = 0 },
		"no price limit":       func(m *types.MsgCreatePool) { m.Bounds.MaxPriceMoveBps = 0 },
		"no reference":         func(m *types.MsgCreatePool) { m.Bounds.MaxDivergenceBps = 0 },
		"both reference rules": func(m *types.MsgCreatePool) { m.Bounds.NoReferenceReason = "none exists" },
		"no curve":             func(m *types.MsgCreatePool) { m.Curve = types.Curve{} },
		"unused parameter":     func(m *types.MsgCreatePool) { m.Curve = constant(); m.Curve.Amp = 1 },
		"flat gamma":           func(m *types.MsgCreatePool) { m.Curve.Gamma = 1 },
	} {
		m := good
		m.Bounds.MinReserves = []sdkmath.Int{n(1), n(1)}
		edit(&m)
		_, err := f.msg.CreatePool(f.ctx, &m)
		f.Error(err, name)
	}
	stranger := good
	stranger.Owner = alice
	_, err := f.msg.CreatePool(f.ctx, &stranger)
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	_, err = f.msg.CreatePool(f.ctx, &good)
	f.NoError(err)
	_, err = f.msg.CreatePool(f.ctx, &good)
	f.ErrorIs(err, pledgeway.ErrConflict)

	// Nothing can be added before the pool has a scope, and only its owner
	// sets the first price, within the reference.
	f.fund(owner)
	f.fund(alice)
	f.quote(1_000)
	start := func(who string, a, b int64) error {
		_, err := f.msg.AddLiquidity(f.ctx, &types.MsgAddLiquidity{Owner: who, OperationId: f.op(), Pool: pool, GuardVersion: 1, MaxAmounts: []sdkmath.Int{n(a), n(b)}, MinShares: n(1)})
		return err
	}
	f.ErrorIs(start(owner, 1_000_000, 1_000_000), pledgeway.ErrHeld)
	f.risk.Register(t, f.ctx, owner, scope, types.ModuleName, scopeVersion(plenty))
	f.ErrorIs(start(alice, 1_000_000, 1_000_000), pledgeway.ErrUnauthorized)
	f.ErrorIs(start(owner, 1_000_000, 1_200_000), pledgeway.ErrNotAllowed)
	f.ErrorIs(start(owner, 99_999, 100_000), pledgeway.ErrNotAllowed)
	f.NoError(start(owner, 1_000_000, 1_000_000))

	_, err = f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: owner, Params: types.DefaultParams()})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	_, err = f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov})
	f.Error(err)
	_, err = f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: types.Ceilings()})
	f.NoError(err)
}

// A price-taking action whose scope forgot a budget is not a free one.
func TestActionWithoutBudgetIsRefused(t *testing.T) {
	v := scopeVersion(plenty)
	v.Actions[5] = markettest.Permit(types.ActionSwap, normal, "gold_out")
	v.Actions[6] = markettest.Permit(types.ActionAddOneSided, normal)
	f := setup(t, constant(), v)
	f.refused(pledgeway.ErrNotAllowed, func() error { _, err := f.swap(alice, gold, 1_000); return err })
	_, err := f.swap(alice, usd, 1_000)
	f.NoError(err)
	err = f.refused(pledgeway.ErrHeld, func() error { _, err := f.addOne(alice, gold, 1_000); return err })
	f.Contains(pledgeway.Reasons(err), types.ReasonBudget)
}

// m-05: one budget for a swap and a one-sided exit, and an exit in kind that
// needs neither the budget nor a price.
func TestSharedExtractionBudget(t *testing.T) {
	f := setup(t, constant(), scopeVersion(60_000))
	f.add(alice, 200_000, 200_000)
	_, err := f.swap(bob, gold, 30_000)
	f.NoError(err)
	f.advance(1, 6)
	f.meet()
	_, err = f.exitOne(alice, usd, 15_000)
	f.NoError(err)
	f.meet()
	used, _ := f.used("usd_out")
	left := 60_000 - used
	f.Positive(left)
	f.Less(left, int64(10_000))
	f.refused(pledgeway.ErrHeld, func() error { _, err := f.swap(bob, gold, 15_000); return err })
	f.refused(pledgeway.ErrHeld, func() error { _, err := f.exitOne(alice, usd, 10_000); return err })
	// The other asset has its own budget, and a one-sided addition of gold
	// draws on the dollars that its shares can take.
	f.refused(pledgeway.ErrHeld, func() error { _, err := f.addOne(bob, gold, 40_000); return err })
	_, err = f.addOne(bob, usd, 5_000)
	f.NoError(err)

	// Restricted, and without a price: the exit pays the exact share.
	f.risk.Trip(t, f.ctx, scope, restricted)
	f.advance(200, 6)
	f.refused(pledgeway.ErrHeld, func() error { _, err := f.swap(bob, gold, 100); return err })
	f.prices.Errors[gold+" "+usd] = pledgeway.ErrNotFound
	p, held := f.state(), f.shares(alice)
	coins, err := f.exit(alice, 50_000)
	f.NoError(err)
	want := sdk.Coins{
		sdk.NewCoin(gold, p.Reserves[0].MulRaw(50_000).Quo(p.Shares)), sdk.NewCoin(usd, p.Reserves[1].MulRaw(50_000).Quo(p.Shares)),
	}
	f.Equal(want.String(), sdk.Coins(coins).String())
	f.Equal(held-50_000, f.shares(alice))
	f.Equal(p.Shares.SubRaw(50_000), f.state().Shares)
	// Asking for another mix can only refuse, never change what is paid.
	f.refused(pledgeway.ErrInsufficient, func() error {
		_, err := f.msg.Exit(f.ctx, &types.MsgExit{Owner: alice, OperationId: f.op(), Pool: pool, Shares: n(1_000), MinAmounts: []sdkmath.Int{n(0), n(2_000)}})
		return err
	})
	f.refused(pledgeway.ErrHeld, func() error { _, err := f.exitOne(alice, usd, 1_000); return err })
}

func TestPriceFailsClosed(t *testing.T) {
	f := setup(t, constant(), scopeVersion(plenty))
	f.add(alice, 100_000, 100_000)
	stopped := func(want error) {
		t.Helper()
		for _, do := range []func() error{
			func() error { _, err := f.swap(bob, gold, 1_000); return err },
			func() error { _, err := f.addOne(bob, gold, 1_000); return err },
			func() error { _, err := f.exitOne(alice, gold, 1_000); return err },
		} {
			f.refused(want, do)
		}
		_, err := f.exit(alice, 100)
		f.NoError(err)
	}
	f.advance(1, 601)
	stopped(pledgeway.ErrHeld)
	f.prices.Errors[gold+" "+usd] = pledgeway.ErrHeld
	stopped(pledgeway.ErrHeld)
	delete(f.prices.Errors, gold+" "+usd)
	f.quote(0)
	stopped(pledgeway.ErrHeld)
	f.quote(1_200)
	stopped(pledgeway.ErrNotAllowed)
	f.quote(1_000)
	_, err := f.swap(bob, gold, 1_000)
	f.NoError(err)
}

// m-03: trips on a divergence, stays shut while it lasts, and opens again only
// after a reconciliation, a delay and two approvals.
func TestDivergenceTripAndRecovery(t *testing.T) {
	f := setup(t, constant(), watched(scopeVersion(plenty), exitOnly))
	f.add(alice, 100_000, 100_000)
	f.advance(1, 6)
	f.quote(1_300)
	f.ElementsMatch([]string{types.SignalPoolPrice, types.SignalReferencePrice, types.SignalReserveGap}, f.observe())
	_, err := f.msg.Observe(f.ctx, &types.MsgObserve{Signer: bob, Pool: pool})
	f.ErrorIs(err, pledgeway.ErrState)
	f.Equal(restricted, f.effective())
	f.quote(1_000)
	f.refused(pledgeway.ErrHeld, func() error { _, err := f.swap(bob, gold, 1_000); return err })
	_, err = f.exit(alice, 1_000)
	f.NoError(err)

	// The guardian has no way to resume or to take anything.
	_, err = f.risk.Msg.Trip(f.ctx, &risktypes.MsgTrip{Signer: markettest.Guardian, Scope: scope, TargetState: normal, Reason: "resume"})
	f.Error(err)
	_, err = f.risk.Msg.RequestRecovery(f.ctx, &risktypes.MsgRequestRecovery{Requester: markettest.Guardian, Scope: scope, TargetState: normal, Snapshot: []byte("x"), Reason: "resume"})
	f.Error(err)
	_, err = f.exitOne(markettest.Guardian, gold, 1)
	f.Error(err)

	f.quote(1_300)
	f.advance(1, 6)
	f.observe()
	rec, err := f.msg.Reconcile(f.ctx, &types.MsgReconcile{Signer: bob, Pool: pool})
	f.NoError(err)
	f.Empty(rec.WrittenOff)
	id, err := f.risk.Recover(t, f.ctx, scope, rec.Commitment, 1)
	f.NoError(err)
	f.ErrorIs(f.risk.Finalize(f.ctx, id), pledgeway.ErrState, "before the delay")
	f.advance(3, 6)
	f.observe()
	f.ErrorIs(f.risk.Finalize(f.ctx, id), pledgeway.ErrState, "the prices are still apart, which ends the recovery")
	f.Equal(restricted, f.effective())
	f.quote(1_000)
	f.refused(pledgeway.ErrHeld, func() error { _, err := f.swap(bob, gold, 1_000); return err })

	f.advance(1, 6)
	f.observe()
	rec, err = f.msg.Reconcile(f.ctx, &types.MsgReconcile{Signer: bob, Pool: pool})
	f.NoError(err)
	id, err = f.risk.Recover(t, f.ctx, scope, rec.Commitment, 1)
	f.NoError(err)
	f.advance(3, 6)
	f.observe()
	f.NoError(f.risk.Finalize(f.ctx, id))
	f.Equal(normal, f.effective())
	_, err = f.swap(bob, gold, 1_000)
	f.NoError(err)
}

// m-03: a reserve that is missing trips the scope. Whoever leaves first bears
// the same part of the loss as whoever stays.
func TestReserveDiscrepancy(t *testing.T) {
	f := setup(t, constant(), watched(scopeVersion(plenty), exitOnly))
	f.add(alice, 250_000, 250_000)
	f.advance(1, 6)
	custody := markettest.Addr(f.state().Custody)
	f.bank.Add(f.ctx, custody, gold, n(-125_000))
	err := f.refused(pledgeway.ErrHeld, func() error { _, err := f.swap(bob, usd, 1_000); return err })
	f.Contains(pledgeway.Reasons(err), types.ReasonReserveGap)
	f.observe()
	f.Equal(exitOnly, f.effective())

	// A tenth is missing, so a fifth of the pool gets 90% of its gold.
	coins, err := f.exit(alice, 250_000)
	f.NoError(err)
	f.Equal("225000ugold,250000uusd", sdk.Coins(coins).String())
	p := f.state()
	f.Equal([]sdkmath.Int{n(25_000), n(0)}, p.Losses)
	f.Equal(int64(900_000), f.of(p.Custody, gold))
	f.Equal(n(1_000_000), p.Reserves[0])
	f.restart()

	rec, err := f.msg.Reconcile(f.ctx, &types.MsgReconcile{Signer: bob, Pool: pool})
	f.NoError(err)
	f.Equal("100000ugold", sdk.Coins(rec.WrittenOff).String())
	p = f.state()
	f.Equal([]sdkmath.Int{n(900_000), n(1_000_000)}, p.Reserves)
	f.Equal([]sdkmath.Int{n(125_000), n(0)}, p.Losses)
	f.NoError(f.k.CheckInvariant(f.ctx))
	f.Equal(exitOnly, f.effective(), "a reconciliation resumes nothing")

	f.advance(1, 6)
	f.observe()
	id, err := f.risk.Recover(t, f.ctx, scope, rec.Commitment, 1)
	f.NoError(err)
	f.advance(3, 6)
	f.observe()
	f.NoError(f.risk.Finalize(f.ctx, id))
	f.quote(1_111)
	_, err = f.swap(bob, usd, 1_000)
	f.NoError(err)
}

// m-03: a rule that declares exits unsafe stops them too, and changes no claim.
func TestHaltedPool(t *testing.T) {
	f := setup(t, constant(), watched(scopeVersion(plenty), halted))
	_, err := f.swap(bob, gold, 20_000)
	f.NoError(err)
	f.advance(1, 6)
	custody := markettest.Addr(f.state().Custody)
	f.bank.Add(f.ctx, custody, usd, n(-10_000))
	f.observe()
	f.Equal(halted, f.effective())
	before, err := f.qry.Share(f.ctx, &types.QueryShareRequest{Pool: pool, Owner: owner})
	f.NoError(err)
	f.refused(pledgeway.ErrHeld, func() error { _, err := f.exit(owner, 100); return err })
	f.refused(pledgeway.ErrHeld, func() error { _, err := f.claim(owner); return err })
	r, err := f.qry.Pool(f.ctx, &types.QueryPoolRequest{Id: pool})
	f.NoError(err)
	for _, a := range r.Actions {
		f.False(a.Allowed, a.Action)
		f.NotEmpty(a.Reasons)
	}

	// The coins come back, so the reconciliation writes off nothing.
	f.bank.Add(f.ctx, custody, usd, n(10_000))
	f.advance(1, 6)
	f.observe()
	rec, err := f.msg.Reconcile(f.ctx, &types.MsgReconcile{Signer: bob, Pool: pool})
	f.NoError(err)
	id, err := f.risk.Recover(t, f.ctx, scope, rec.Commitment, 1)
	f.NoError(err)
	f.advance(3, 6)
	f.observe()
	f.NoError(f.risk.Finalize(f.ctx, id))
	after, err := f.qry.Share(f.ctx, &types.QueryShareRequest{Pool: pool, Owner: owner})
	f.NoError(err)
	f.Equal(before, after)
	_, err = f.exit(owner, 100)
	f.NoError(err)
	_, err = f.claim(owner)
	f.NoError(err)
}

func (f *fixture) upgrade(c types.Curve, b types.Bounds) uint64 {
	f.t.Helper()
	r, err := f.msg.ProposeGuard(f.ctx, &types.MsgProposeGuard{Owner: owner, Pool: pool, Curve: c, Bounds: b})
	f.NoError(err)
	_, err = f.msg.ApproveGuard(f.ctx, &types.MsgApproveGuard{GuardAuthority: guard, Pool: pool, Commitment: r.Commitment, EffectiveHeight: f.ctx.BlockHeight() + 5})
	f.NoError(err)
	return r.Version
}

// m-04: another curve under live shares, fees, a restriction, a part of a
// window and a reservation.
func TestGuardUpgrade(t *testing.T) {
	f := setup(t, constant(), scopeVersion(60_000))
	f.add(alice, 200_000, 200_000)
	settled := &types.MsgSwap{Trader: bob, OperationId: "settled", Pool: pool, GuardVersion: 1, Amount: sdk.NewInt64Coin(gold, 30_000), MinReceived: n(1)}
	first, err := f.msg.Swap(f.ctx, settled)
	f.NoError(err)
	reservation := risktypes.Request{
		Scope: scope, Action: types.ActionSwap, Operation: "async", Leg: "leg", EvidenceRule: "ack.v1", Amounts: []risktypes.Amount{{Measure: usd, Amount: n(7_000)}},
	}
	_, _, err = f.handle.ReserveRisk(f.ctx, reservation)
	f.NoError(err)

	// Only the owner proposes, only the authority approves, and only that.
	_, err = f.msg.ProposeGuard(f.ctx, &types.MsgProposeGuard{Owner: guard, Pool: pool, Curve: pcl(), Bounds: bounds()})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	next, err := f.msg.ProposeGuard(f.ctx, &types.MsgProposeGuard{Owner: owner, Pool: pool, Curve: pcl(), Bounds: bounds()})
	f.NoError(err)
	f.Equal(uint64(2), next.Version)
	approve := types.MsgApproveGuard{GuardAuthority: guard, Pool: pool, Commitment: next.Commitment, EffectiveHeight: f.ctx.BlockHeight() + 5}
	for want, edit := range map[error]func(m *types.MsgApproveGuard){
		pledgeway.ErrUnauthorized: func(m *types.MsgApproveGuard) { m.GuardAuthority = owner },
		pledgeway.ErrConflict:     func(m *types.MsgApproveGuard) { m.Commitment = []byte("other") },
		pledgeway.ErrLimit:        func(m *types.MsgApproveGuard) { m.EffectiveHeight-- },
	} {
		m := approve
		edit(&m)
		f.refused(want, func() error { _, err := f.msg.ApproveGuard(f.ctx, &m); return err })
	}
	_, err = f.msg.ApproveGuard(f.ctx, &approve)
	f.NoError(err)
	f.advance(4, 6)
	f.quote(1_000)
	f.Equal(uint64(1), f.version())
	f.risk.Trip(t, f.ctx, scope, restricted)
	f.restart()

	before := f.state()
	shares, fees := f.shares(alice), f.earned(alice)
	f.Positive(fees[1])
	used, reserved := f.used("usd_out")
	f.Positive(used)
	f.Equal(int64(7_000), reserved)
	f.advance(1, 6)
	after := f.state()
	f.Equal(uint64(2), after.Guard.Version)
	f.Equal(types.CurveKind_CURVE_KIND_PCL, after.Guard.Curve.Kind)
	f.Equal(before.Reserves, after.Reserves)
	f.Equal(before.Fees, after.Fees)
	f.Equal(before.Shares, after.Shares)
	f.Equal(shares, f.shares(alice))
	f.Equal(fees, f.earned(alice))
	u, r := f.used("usd_out")
	f.Equal([]int64{used, reserved}, []int64{u, r})
	f.Equal(restricted, f.effective())
	incidents, err := f.risky().Incidents(f.ctx, &risktypes.QueryIncidentsRequest{Scope: scope})
	f.NoError(err)
	f.Len(incidents.Incidents, 1)

	// The retired guard lets nothing through, and a stranger cannot spend or
	// free the pool's budget.
	f.reason(types.ReasonGuardChange, func() error {
		m := *settled
		m.OperationId = "old"
		_, err := f.msg.Swap(f.ctx, &m)
		return err
	})
	f.refused(pledgeway.ErrHeld, func() error { _, err := f.swap(bob, gold, 100); return err })
	for _, h := range []string{alice, "other"} {
		_, _, err = f.risk.K.For(h, 1).AuthorizeAndConsume(f.ctx, risktypes.Request{Scope: scope, Action: types.ActionExit, Operation: "direct"})
		f.ErrorIs(err, pledgeway.ErrUnauthorized)
	}
	_, err = f.risk.Msg.AuthorizeAndConsume(f.ctx, &risktypes.MsgAuthorizeAndConsume{Handler: alice, Request: risktypes.Request{Scope: scope, Action: types.ActionExit, Operation: "direct"}})
	f.Error(err)

	// A retry of the settled swap is the first answer and moves nothing.
	balance := f.of(bob, gold)
	again, err := f.msg.Swap(f.ctx, settled)
	f.NoError(err)
	f.Equal(first, again)
	f.Equal(balance, f.of(bob, gold))
	u, _ = f.used("usd_out")
	f.Equal(used, u)
	receipt, err := f.qry.Receipt(f.ctx, &types.QueryReceiptRequest{Pool: pool, Id: first.Receipt})
	f.NoError(err)
	f.Equal(uint64(1), receipt.Receipt.GuardVersion)

	f.restart()
	_, _, err = f.handle.CommitRisk(f.ctx, risktypes.Settlement{Scope: scope, Action: types.ActionSwap, Operation: "async", EvidenceRule: "ack.v1", Evidence: []byte("done")})
	f.NoError(err)
	_, err = f.exit(alice, shares)
	f.NoError(err)
	_, err = f.claim(alice)
	f.NoError(err)
	f.NoError(f.k.CheckInvariant(f.ctx))
}

func (f *fixture) earned(who string) [2]int64 {
	f.t.Helper()
	r, err := f.qry.Share(f.ctx, &types.QueryShareRequest{Pool: pool, Owner: who})
	f.NoError(err)
	c := sdk.Coins(r.Fees)
	return [2]int64{c.AmountOf(gold).Int64(), c.AmountOf(usd).Int64()}
}

// m-04: a guard that no longer fits when its height comes leaves the pool as
// it was.
func TestFailedMigrationKeepsTheOldGuard(t *testing.T) {
	f := setup(t, constant(), scopeVersion(plenty))
	b := bounds()
	b.MinReserves[1] = n(980_000)
	f.upgrade(pcl(), b)
	_, err := f.swap(alice, gold, 30_000)
	f.NoError(err)
	before := f.state()
	f.advance(5, 6)
	f.Equal(1, markettest.Events(t, f.ctx, "GuardFailed"))
	f.Equal(before, f.state())
	pending, err := f.qry.Pool(f.ctx, &types.QueryPoolRequest{Id: pool})
	f.NoError(err)
	f.Nil(pending.Pending)
	_, err = f.swap(alice, gold, 1_000)
	f.NoError(err)

	// The number is not used again, and one can be withdrawn by either side.
	f.Equal(uint64(3), f.upgrade(pcl(), bounds()))
	f.refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.msg.CancelGuard(f.ctx, &types.MsgCancelGuard{Signer: alice, Pool: pool})
		return err
	})
	f.refused(pledgeway.ErrState, func() error {
		_, err := f.msg.ProposeGuard(f.ctx, &types.MsgProposeGuard{Owner: owner, Pool: pool, Curve: pcl(), Bounds: bounds()})
		return err
	})
	_, err = f.msg.CancelGuard(f.ctx, &types.MsgCancelGuard{Signer: guard, Pool: pool})
	f.NoError(err)
	f.advance(6, 6)
	f.Equal(uint64(1), f.version())
	f.restart()
}

// The block's limit on guards delays none of them for whoever uses the pool.
func TestDueGuardAppliesOnUse(t *testing.T) {
	f := setup(t, constant(), scopeVersion(plenty))
	f.upgrade(pcl(), bounds())
	f.ctx = f.ctx.WithBlockHeight(f.ctx.BlockHeight() + 5)
	_, err := f.msg.Swap(f.ctx, &types.MsgSwap{Trader: alice, OperationId: "old", Pool: pool, GuardVersion: 1, Amount: sdk.NewInt64Coin(gold, 1_000), MinReceived: n(0)})
	f.ErrorIs(err, pledgeway.ErrNotAllowed)
	_, err = f.swap(alice, gold, 1_000)
	f.NoError(err)
	f.Equal(uint64(2), f.version())
}

// The shape of m-02, invented here: the recorded sequence that m-02 asks for
// is not in the repository, so this does not stand in for it. Ten accounts, or
// one that splits, try to push a concentrated pool's price and sweep it.
func TestSplitCallersShareEveryBound(t *testing.T) {
	const capacity = 150_000
	var totals []int64
	for _, callers := range []int{1, 10} {
		f := setup(t, pcl(), scopeVersion(capacity))
		var who []string
		for i := range callers {
			who = append(who, markettest.Account("caller"+string(rune('a'+i))))
			f.fund(who[i])
		}
		// The poison is one large trade, which never happens.
		f.reason(types.ReasonOutflow, func() error { _, err := f.swap(who[0], gold, 200_000); return err })
		var sum int64
		for i := range 60 {
			got, err := f.swap(who[i%callers], gold, 5_000)
			if err == nil {
				sum += got
			}
			if i%6 == 5 {
				f.advance(1, 6)
			}
		}
		used, _ := f.used("usd_out")
		f.LessOrEqual(used, int64(capacity))
		f.LessOrEqual(sum, int64(capacity))
		price, err := f.state().Price()
		f.NoError(err)
		f.False(types.Distance(price, types.Unit).GT(n(1_000)))
		totals = append(totals, sum)

		// Trading back towards the reference and leaving in kind still work.
		f.advance(20, 6)
		_, err = f.swap(alice, usd, 20_000)
		f.NoError(err)
		_, err = f.exit(owner, 100_000)
		f.NoError(err)
		f.NoError(f.k.CheckInvariant(f.ctx))
	}
	require.Equal(t, totals[0], totals[1])
}

func TestQueriesHoldTheirLimits(t *testing.T) {
	f := setup(t, constant(), scopeVersion(plenty))
	pools, err := f.qry.Pools(f.ctx, &types.QueryPoolsRequest{})
	f.NoError(err)
	f.Len(pools.Pools, 1)
	guards, err := f.qry.Guards(f.ctx, &types.QueryGuardsRequest{Pool: pool})
	f.NoError(err)
	f.Len(guards.Guards, 1)
	for name, call := range map[string]func(c context.Context) error{
		"pool":    func(c context.Context) error { _, err := f.qry.Pool(c, nil); return err },
		"pools":   func(c context.Context) error { _, err := f.qry.Pools(c, nil); return err },
		"share":   func(c context.Context) error { _, err := f.qry.Share(c, nil); return err },
		"quote":   func(c context.Context) error { _, err := f.qry.Quote(c, nil); return err },
		"receipt": func(c context.Context) error { _, err := f.qry.Receipt(c, nil); return err },
		"guards":  func(c context.Context) error { _, err := f.qry.Guards(c, nil); return err },
		"unknown": func(c context.Context) error {
			_, err := f.qry.Pool(c, &types.QueryPoolRequest{Id: "acme/none"})
			return err
		},
		"amount": func(c context.Context) error {
			_, err := f.qry.Quote(c, &types.QueryQuoteRequest{Pool: pool, Denom: gold, Amount: "-1"})
			return err
		},
	} {
		f.Error(call(f.ctx), name)
	}
}

func TestGenesisRefusesInconsistentState(t *testing.T) {
	f := setup(t, pcl(), scopeVersion(plenty))
	_, err := f.swap(alice, gold, 10_000)
	f.NoError(err)
	f.upgrade(constant(), bounds())
	for name, edit := range map[string]func(g *types.GenesisState){
		"params":           func(g *types.GenesisState) { g.Params.MaxPageSize = 0 },
		"twice":            func(g *types.GenesisState) { g.Pools = append(g.Pools, g.Pools[0]) },
		"shares":           func(g *types.GenesisState) { g.Shares[0].Shares = g.Shares[0].Shares.AddRaw(1) },
		"fees":             func(g *types.GenesisState) { g.Pools[0].Fees[1] = n(0) },
		"index":            func(g *types.GenesisState) { g.Shares[0].FeeIndex[1] = g.Pools[0].FeeIndex[1].AddRaw(1) },
		"negative":         func(g *types.GenesisState) { g.Pools[0].Reserves[0] = n(-1) },
		"missing amount":   func(g *types.GenesisState) { g.Pools[0].Losses = nil },
		"receipt missing":  func(g *types.GenesisState) { g.Receipts = g.Receipts[1:] },
		"guard missing":    func(g *types.GenesisState) { g.Guards = nil },
		"guard changed":    func(g *types.GenesisState) { g.Guards[0].Guard.Bounds.MaxOutflowBps++ },
		"pending of none":  func(g *types.GenesisState) { g.PendingGuards[0].Pool = "acme/none" },
		"pending version":  func(g *types.GenesisState) { g.PendingGuards[0].Guard.Version = 1 },
		"pending approval": func(g *types.GenesisState) { g.PendingGuards[0].Approved = false },
		"center":           func(g *types.GenesisState) { g.Pools[0].Center = n(0) },
	} {
		g := f.genesis()
		edit(g)
		f.Error(bare(t).k.InitGenesis(f.ctx, *g), name)
	}
	f.restart()
	f.advance(5, 6)
	f.Equal(uint64(2), f.version())
	f.Equal(types.Unit, f.state().Center)
}
