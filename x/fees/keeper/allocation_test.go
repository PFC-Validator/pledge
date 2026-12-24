package keeper_test

import (
	"fmt"
	"testing"

	sdkmath "cosmossdk.io/math"

	"github.com/terra-money/core/v2/x/fees/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// bytesOf makes messages comparable: a stored zero has another inner form.
func bytesOf(f *fixture, m interface{ Marshal() ([]byte, error) }) []byte {
	b, err := m.Marshal()
	f.NoError(err)
	return b
}

func n(v int64) sdkmath.Int { return sdkmath.NewInt(v) }

func policy(burn, pol, reserve, btc, usdParts uint32, limits ...types.DenomLimit) types.AllocationPolicy {
	return types.AllocationPolicy{Reference: "proposal/1", BurnBps: burn, PolBps: pol, ReserveBps: reserve, BtcParts: btc, UsdParts: usdParts,
		Limits: limits, NoticeBlocks: 5, DriftAlert: n(4)}
}

func limit(denom string, floor, periodCap, batch int64) types.DenomLimit {
	return types.DenomLimit{Denom: denom, Floor: n(floor), PeriodCap: n(periodCap), MinBatch: n(batch)}
}

// statement has earnings, the balance they left, and nothing owed.
func statement(denom string, earnings, spendable int64) types.Statement {
	return types.Statement{Denom: denom, PoolEarnings: n(earnings), Spendable: n(spendable),
		Expenses: n(0), Corrections: n(0), Commitments: n(0), OtherAwards: n(0), Restricted: n(0)}
}

// install sets the first policy, with periods of ten blocks from height 110.
func (f *fixture) install(p types.AllocationPolicy) {
	_, err := f.msg.SetPolicy(f.ctx, &types.MsgSetPolicy{Authority: gov, Policy: p, Calendar: &types.Calendar{AnchorHeight: 110, PeriodBlocks: 10}})
	f.NoError(err)
}

func (f *fixture) request(period uint64, statements ...types.Statement) *types.MsgClosePeriod {
	msg := &types.MsgClosePeriod{Authority: gov, Period: period, Statements: statements, SourceDigest: make([]byte, 32), Reference: "statement"}
	if period > 0 {
		c, err := f.qry.Close(f.ctx, &types.QueryCloseRequest{Period: period - 1})
		f.NoError(err)
		msg.PreviousId = c.Close.Id
	}
	return msg
}

// closePeriod seals a period in the first block after it, unless the chain is
// later already.
func (f *fixture) closePeriod(period uint64, statements ...types.Statement) types.Close {
	f.at(max(f.ctx.BlockHeight(), int64(120+10*period)))
	res, err := f.msg.ClosePeriod(f.ctx, f.request(period, statements...))
	f.NoError(err)
	return res.Close
}

func (f *fixture) legs(e types.CloseEntry, burn, pol, btc, usdAmount int64) {
	f.Equal([]int64{burn, pol, btc, usdAmount}, []int64{e.Burn.Int64(), e.Pol.Int64(), e.Btc.Int64(), e.Usd.Int64()})
	f.EqualValues(burn+pol+btc+usdAmount, e.Budget.Int64())
}

// The table of the specification, through real closes.
func TestReproduceTheVote(t *testing.T) {
	for _, c := range []struct {
		atoms                         int64
		burn, pol, reserve, btc, usd  uint32
		wantBurn, wantPol, wantBtc, w int64
	}{
		{20_000, 4000, 3000, 3000, 1, 2, 8000, 6000, 2000, 4000},
		{101, 4000, 3000, 3000, 1, 2, 41, 30, 10, 20},
		{17, 4000, 3000, 3000, 1, 2, 7, 5, 2, 3},
		{1, 0, 5000, 5000, 1, 1, 0, 1, 0, 0},
		{1, 0, 0, 10000, 1, 1, 0, 0, 1, 0},
		{17, 10000, 0, 0, 0, 0, 17, 0, 0, 0},
		{17, 0, 0, 10000, 0, 1, 0, 0, 0, 17},
	} {
		f := newFixture(t)
		f.install(policy(c.burn, c.pol, c.reserve, c.btc, c.usd, limit(usd, 0, 1_000_000, 1)))
		sealed := f.closePeriod(0, statement(usd, c.atoms, c.atoms))
		f.legs(sealed.Entries[0], c.wantBurn, c.wantPol, c.wantBtc, c.w)
		f.True(sealed.Entries[0].Carry.IsZero())
		f.roundTrip(t)
	}
}

func TestPolicyRules(t *testing.T) {
	f := newFixture(t)
	calendar := &types.Calendar{AnchorHeight: 110, PeriodBlocks: 10}
	set := func(change func(*types.MsgSetPolicy)) error {
		msg := &types.MsgSetPolicy{Authority: gov, Policy: policy(4000, 3000, 3000, 1, 2, limit(usd, 0, 100, 1)), Calendar: calendar}
		change(msg)
		_, err := f.msg.SetPolicy(f.ctx, msg)
		return err
	}
	for name, change := range map[string]func(*types.MsgSetPolicy){
		"9,999":    func(m *types.MsgSetPolicy) { m.Policy.BurnBps = 3999 },
		"10,001":   func(m *types.MsgSetPolicy) { m.Policy.BurnBps = 4001 },
		"zero":     func(m *types.MsgSetPolicy) { m.Policy.BurnBps, m.Policy.PolBps, m.Policy.ReserveBps = 0, 0, 0 },
		"overflow": func(m *types.MsgSetPolicy) { m.Policy.BurnBps = 1<<32 - 1 },
		"wrapped": func(m *types.MsgSetPolicy) {
			m.Policy.BurnBps, m.Policy.PolBps, m.Policy.ReserveBps = 1<<31, 1<<31, 10_000
		},
		"0:0":          func(m *types.MsgSetPolicy) { m.Policy.BtcParts, m.Policy.UsdParts = 0, 0 },
		"notice":       func(m *types.MsgSetPolicy) { m.Policy.NoticeBlocks = 11 },
		"no notice":    func(m *types.MsgSetPolicy) { m.Policy.NoticeBlocks = 0 },
		"later period": func(m *types.MsgSetPolicy) { m.Policy.FirstPeriod = 1 },
		"past anchor":  func(m *types.MsgSetPolicy) { m.Calendar = &types.Calendar{AnchorHeight: 100, PeriodBlocks: 10} },
		"no calendar":  func(m *types.MsgSetPolicy) { m.Calendar = nil },
		"predecessor":  func(m *types.MsgSetPolicy) { m.Policy.Predecessor = 1 },
		"batch":        func(m *types.MsgSetPolicy) { m.Policy.Limits[0].MinBatch = n(101) },
		"signer":       func(m *types.MsgSetPolicy) { m.Authority = guardian },
	} {
		f.Error(set(change), name)
	}
	f.NoError(set(func(*types.MsgSetPolicy) {}))
	f.ErrorIs(set(func(m *types.MsgSetPolicy) { m.Calendar = nil }), pledgeway.ErrState, "one pending policy")
	_, err := f.msg.CancelPolicy(f.ctx, &types.MsgCancelPolicy{Authority: gov, Revision: 1})
	f.NoError(err)
	f.NoError(set(func(*types.MsgSetPolicy) {}))
	f.at(115)
	next := func(first uint64, predecessor uint64) error {
		return set(func(m *types.MsgSetPolicy) {
			m.Calendar, m.Policy.FirstPeriod, m.Policy.Predecessor = nil, first, predecessor
		})
	}
	f.Error(next(0, 2), "no retroactive vote")
	f.ErrorIs(next(1, 1), pledgeway.ErrConflict)
	f.at(116)
	f.ErrorIs(next(1, 2), pledgeway.ErrExpired, "the notice deadline has passed")
	f.NoError(next(2, 2))
	f.roundTrip(t)
}

func TestCloseOrderAndRevisions(t *testing.T) {
	f := newFixture(t)
	f.install(policy(4000, 3000, 3000, 1, 2, limit(usd, 0, 1000, 1)))
	f.at(119)
	_, err := f.msg.ClosePeriod(f.ctx, f.request(0, statement(usd, 100, 100)))
	f.ErrorIs(err, pledgeway.ErrState, "the period is still open")

	// The next policy starts at period 1, although both are closed later.
	f.at(112)
	_, err = f.msg.SetPolicy(f.ctx, &types.MsgSetPolicy{Authority: gov, Policy: func() types.AllocationPolicy {
		p := policy(0, 0, 10_000, 0, 1, limit(usd, 0, 1000, 1))
		p.Predecessor, p.FirstPeriod = 1, 1
		return p
	}()})
	f.NoError(err)
	f.at(135)
	_, err = f.msg.ClosePeriod(f.ctx, &types.MsgClosePeriod{Authority: gov, Period: 1, Statements: []types.Statement{statement(usd, 1, 1)}, SourceDigest: make([]byte, 32), Reference: "s"})
	f.ErrorIs(err, pledgeway.ErrConflict, "periods close in order")
	_, err = f.msg.ClosePeriod(f.ctx, &types.MsgClosePeriod{Authority: guardian})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)

	first := f.request(0, statement(usd, 100, 100))
	res, err := f.msg.ClosePeriod(f.ctx, first)
	f.NoError(err)
	f.legs(res.Close.Entries[0], 40, 30, 10, 20)
	again, err := f.msg.ClosePeriod(f.ctx, first)
	f.NoError(err)
	f.Equal(bytesOf(f, res), bytesOf(f, again))
	_, err = f.msg.ClosePeriod(f.ctx, &types.MsgClosePeriod{Authority: gov, Period: 0, Statements: []types.Statement{statement(usd, 101, 101)}, SourceDigest: make([]byte, 32), Reference: "s"})
	f.ErrorIs(err, pledgeway.ErrConflict, "a race has one winner")

	_, err = f.msg.ClosePeriod(f.ctx, f.request(1))
	f.ErrorContains(err, "no statement")
	second := f.closePeriod(1, statement(usd, 100, 200))
	f.EqualValues(2, second.PolicyRevision)
	f.legs(second.Entries[0], 0, 0, 0, 100)
	f.roundTrip(t)
}

func TestPauseAndFloor(t *testing.T) {
	f := newFixture(t)
	f.install(policy(10_000, 0, 0, 0, 0, limit(luna, 50, 1000, 1), limit(usd, 0, 1000, 1)))
	f.at(119)
	_, err := f.msg.SetPaused(f.ctx, &types.MsgSetPaused{Signer: trader, Paused: true})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	_, err = f.msg.SetPaused(f.ctx, &types.MsgSetPaused{Signer: guardian, Paused: true})
	f.NoError(err)
	f.at(125)
	_, err = f.msg.SetPaused(f.ctx, &types.MsgSetPaused{Signer: guardian, Paused: false})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	_, err = f.msg.SetPaused(f.ctx, &types.MsgSetPaused{Signer: gov, Paused: false})
	f.NoError(err)

	c := f.closePeriod(0, statement(luna, 10, 100), statement(usd, 10, 10))
	f.True(c.Paused, "the cutoff counts, not the time of the close")
	f.True(c.Entries[1].Budget.IsZero())
	f.EqualValues(10, c.Entries[1].Carry.Int64())

	// One denom below its floor stops every denom.
	c = f.closePeriod(1, statement(luna, 0, 49), statement(usd, 0, 10))
	f.Equal([]string{luna}, c.BelowFloor)
	f.True(c.Entries[1].Budget.IsZero())
	c = f.closePeriod(2, statement(luna, 0, 55), statement(usd, 0, 10))
	f.EqualValues(5, c.Entries[0].Budget.Int64())
	f.EqualValues(5, c.Entries[0].Carry.Int64())
	f.EqualValues(10, c.Entries[1].Budget.Int64())
	f.roundTrip(t)
}

// The cash example of the specification: 130 in the pool, 100 earned, 10
// owed, 20 awarded elsewhere and a floor of 30.
func TestCashAndLateCloses(t *testing.T) {
	first := statement(usd, 100, 130)
	first.Expenses, first.Commitments, first.OtherAwards = n(10), n(10), n(20)
	idle := statement(usd, 0, 130)
	idle.Commitments, idle.OtherAwards = n(10), n(20)
	for name, lateBy := range map[string]int64{"on time": 0, "after the next cutoff": 15} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.install(policy(10_000, 0, 0, 0, 0, limit(usd, 30, 1000, 1)))
			f.at(120 + lateBy)
			c := f.closePeriod(0, first)
			f.EqualValues(70, c.Entries[0].Budget.Int64())
			f.EqualValues(20, c.Entries[0].Carry.Int64())
			c = f.closePeriod(1, idle)
			f.True(c.Entries[0].Budget.IsZero())
			f.True(c.Entries[0].Free.IsZero())
			f.EqualValues(20, c.Entries[0].Carry.Int64())
		})
	}

	f := newFixture(t)
	f.install(policy(10_000, 0, 0, 0, 0, limit(usd, 30, 1000, 1)))
	f.closePeriod(0, first)
	release := func(op string, amount int64) error {
		_, err := f.msg.ReleaseAward(f.ctx, &types.MsgReleaseAward{Authority: gov, OperationId: op, Period: 0, Denom: usd, Leg: types.Leg_LEG_BURN, Amount: n(amount)})
		return err
	}
	f.ErrorIs(release("r0", 71), pledgeway.ErrInsufficient)
	f.NoError(release("r1", 5))
	f.NoError(release("r1", 5))
	f.ErrorIs(release("r1", 6), pledgeway.ErrConflict)
	f = f.roundTrip(t)
	c := f.closePeriod(1, idle)
	f.EqualValues(25, c.Entries[0].Net.Int64())
	f.EqualValues(5, c.Entries[0].Free.Int64())
	f.EqualValues(5, c.Entries[0].Budget.Int64())
	f.EqualValues(20, c.Entries[0].Carry.Int64())

	// A payment of the 10 changes the balance and the debt together.
	paid := statement(usd, 0, 120)
	paid.OtherAwards = n(20)
	c = f.closePeriod(2, paid)
	f.True(c.Entries[0].Budget.IsZero())
	f.EqualValues(20, c.Entries[0].Carry.Int64())

	// A release after a cutoff does not change what was open at it.
	f.at(155)
	f.NoError(release("r2", 10))
	c = f.closePeriod(3, paid)
	f.EqualValues(70, c.Entries[0].OpenAwards.Int64())
	f.True(c.Entries[0].Releases.IsZero())
	c = f.closePeriod(4, paid)
	f.EqualValues(60, c.Entries[0].OpenAwards.Int64())
	f.EqualValues(10, c.Entries[0].Budget.Int64())

	// A loss is carried forward before anything new is earmarked.
	loss := paid
	loss.Expenses = n(50)
	c = f.closePeriod(5, loss)
	f.EqualValues(-30, c.Entries[0].Carry.Int64())
	c = f.closePeriod(6, statement(usd, 25, 10_000))
	f.EqualValues(-5, c.Entries[0].Carry.Int64())
	c = f.closePeriod(7, statement(usd, 25, 10_000))
	f.EqualValues(20, c.Entries[0].Budget.Int64())
	f.roundTrip(t)
}

// TR17: rounding adds up in the open, and a larger batch avoids it.
func TestRoundingDrift(t *testing.T) {
	run := func(batch int64, last bool) (*fixture, map[types.Leg]int64) {
		f := newFixture(t)
		f.install(policy(0, 5000, 5000, 0, 1, limit(usd, 0, 1000, batch)))
		got, alerts := map[types.Leg]int64{}, 0
		for p := range uint64(10) {
			if last && p == 8 {
				next := policy(0, 0, 10_000, 0, 1, limit(usd, 0, 1000, batch))
				next.Predecessor, next.FirstPeriod = 1, 9
				_, err := f.msg.SetPolicy(f.ctx, &types.MsgSetPolicy{Authority: gov, Policy: next})
				f.NoError(err)
			}
			c := f.closePeriod(p, statement(usd, 1, 1000))
			for _, leg := range types.AwardLegs {
				got[leg] += c.Entries[0].Amount(leg).Int64()
			}
		}
		for _, e := range f.ctx.EventManager().Events() {
			if e.Type == "AllocationDrift" {
				alerts++
			}
		}
		f.Equal(batch == 1, alerts > 0)
		return f.roundTrip(t), got
	}
	f, got := run(1, false)
	f.EqualValues(10, got[types.Leg_LEG_POL])
	f.EqualValues(0, got[types.Leg_LEG_USD])
	drifts, err := f.qry.Drifts(f.ctx, &types.QueryDriftsRequest{})
	f.NoError(err)
	for _, d := range drifts.Drifts {
		diff := d.Assigned.MulRaw(int64(d.Divisor)).Sub(d.Target).QuoRaw(int64(d.Divisor)).Int64()
		f.Equal(map[types.Leg]int64{types.Leg_LEG_BURN: 0, types.Leg_LEG_POL: 5, types.Leg_LEG_RESERVE: -5}[d.Leg], diff, d.Leg)
	}
	_, got = run(10, false)
	f.EqualValues(5, got[types.Leg_LEG_POL])
	f.EqualValues(5, got[types.Leg_LEG_USD])
	_, got = run(10, true)
	f.EqualValues(10, got[types.Leg_LEG_USD])
}

// The chain adds the fees it credited itself, in the period of the credit.
// Nobody has to attest them, and they cannot be left out.
func TestCollectedFeesEnterTheirPeriod(t *testing.T) {
	f := newFixture(t)
	f.fund(acc("trader"), usd, 100_000)
	rev := f.schedule(trade(1000, "", types.Share{Bps: 5000}, types.Share{Destination: venue, Bps: 5000}))
	f.at(111)
	_, err := f.msg.SetPolicy(f.ctx, &types.MsgSetPolicy{Authority: gov, Policy: policy(10_000, 0, 0, 0, 0), Calendar: &types.Calendar{AnchorHeight: 120, PeriodBlocks: 10}})
	f.NoError(err)
	pay := func(height int64) {
		f.at(height)
		_, _, err := f.intents.Collect(f.ctx, order(fmt.Sprint("o", height), "f", coin(usd, 1000), terms(rev, coin(usd, 100), 0)))
		f.NoError(err)
	}
	for _, h := range []int64{119, 120, 129, 130} {
		pay(h)
	}
	f = f.roundTrip(t)
	_, err = f.msg.ClosePeriod(f.ctx, f.request(0))
	f.ErrorContains(err, "no statement")
	c := f.closePeriod(0, statement(usd, 0, 200))
	f.EqualValues(100, c.Entries[0].Fees.Int64(), "only the community's half, at 120 and 129")
	f.True(c.Entries[0].Budget.IsZero(), "a denom without a cap is never allocated")
	f.EqualValues(100, c.Entries[0].Carry.Int64())
	f.at(140)
	c = f.closePeriod(1, statement(usd, 0, 200))
	f.EqualValues(150, c.Entries[0].Net.Int64())
	f.roundTrip(t)
	state, err := f.qry.Allocation(f.ctx, &types.QueryAllocationRequest{})
	f.NoError(err)
	f.True(state.PreviewOnly)
	f.EqualValues(2, state.NextPeriod)
}

func TestGenesisRefusesInconsistentCloses(t *testing.T) {
	f := newFixture(t)
	f.install(policy(4000, 3000, 3000, 1, 2, limit(usd, 0, 1000, 1)))
	f.closePeriod(0, statement(usd, 100, 100))
	for name, change := range map[string]func(*types.AllocationState){
		"award":    func(a *types.AllocationState) { a.Awards[0].Amount = n(1) },
		"released": func(a *types.AllocationState) { a.Awards[0].Released = n(1000) },
		"missing":  func(a *types.AllocationState) { a.Awards = a.Awards[1:] },
		"legs":     func(a *types.AllocationState) { a.Closes[0].Entries[0].Burn = n(41) },
		"hash":     func(a *types.AllocationState) { a.Closes[0].Reference = "other" },
		"period":   func(a *types.AllocationState) { a.Closes[0].Period = 1 },
		"policy":   func(a *types.AllocationState) { a.Policies = nil },
		"calendar": func(a *types.AllocationState) { a.Calendar = nil },
	} {
		g, err := f.k.ExportGenesis(f.ctx)
		f.NoError(err)
		change(&g.Allocation)
		next := empty(t)
		next.ctx = next.ctx.WithBlockHeight(f.ctx.BlockHeight())
		f.Error(next.k.InitGenesis(next.ctx, *g), name)
	}
}
