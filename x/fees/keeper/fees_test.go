package keeper_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/fees/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

func TestEverythingIsFreeByDefault(t *testing.T) {
	f := newFixture(t)
	f.fund(acc("trader"), luna, 1000)
	r, replayed, err := f.intents.Collect(f.ctx, order("o1", "f1", coin(luna, 1000), nil))
	f.NoError(err)
	f.False(replayed)
	f.True(r.Fee.Amount.IsZero())
	f.EqualValues(1000, f.balance(acc("trader"), luna))
	f.Zero(f.inPool(luna))
	coverage, err := f.qry.Coverage(f.ctx, &types.QueryCoverageRequest{})
	f.NoError(err)
	f.Zero(coverage.Revision)
	for _, a := range coverage.Actions {
		f.Empty(a.Rules)
	}
	g, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	f.Empty(g.Receipts, "a free effect leaves no record")
}

// CF1: a default, an override, who may set them, the preview, and a fill that
// was signed under a superseded revision.
func TestCF1GovernanceAndQuoting(t *testing.T) {
	f := newFixture(t)
	f.fund(acc("trader"), luna, 10_000)
	_, err := f.msg.SetSchedule(f.ctx, &types.MsgSetSchedule{Authority: venue, Schedule: types.Schedule{EffectiveHeight: 200, Reference: "x"}})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)

	f.EqualValues(1, f.schedule(trade(10, ""), trade(30, "market/special")))
	preview := func(instance string) *types.QueryPreviewResponse {
		res, err := f.qry.Preview(f.ctx, &types.QueryPreviewRequest{Module: "intents", Action: "trade", Instance: instance, BasisDenom: luna, BasisAmount: "1000"})
		f.NoError(err)
		return res
	}
	f.EqualValues(1, preview("").Active.Revision)
	f.EqualValues(1, preview("market/any").Active.Fee.Amount.Int64())
	f.EqualValues(3, preview("market/special").Active.Fee.Amount.Int64())

	// The caller's instance decides, not what the payer or an app writes.
	c := order("o1", "f1", coin(luna, 1000), terms(1, coin(luna, 5), 0))
	c.Instance = "market/special"
	_, _, err = f.intents.Collect(f.ctx, c)
	f.ErrorIs(err, pledgeway.ErrUnauthorized)

	// A pending revision shows up in the preview.
	_, err = f.msg.SetSchedule(f.ctx, &types.MsgSetSchedule{Authority: gov, Schedule: types.Schedule{
		Predecessor: 1, EffectiveHeight: f.ctx.BlockHeight() + 10, Rules: []types.Rule{trade(20, "")}, Reference: "proposal/2"}})
	f.NoError(err)
	p := preview("")
	f.EqualValues(1, p.Active.Fee.Amount.Int64())
	f.EqualValues(2, p.Pending.Fee.Amount.Int64())
	f.EqualValues(f.ctx.BlockHeight()+10, p.PendingHeight)

	early := order("early", "f1", coin(luna, 1000), terms(2, coin(luna, 5), 0))
	_, _, err = f.intents.Collect(f.ctx, early)
	f.ErrorIs(err, pledgeway.ErrState)
	f.False(pledgeway.IsTerminal(err), "it is in force later")

	f.at(p.PendingHeight)
	_, _, err = f.intents.Collect(f.ctx, order("o2", "f1", coin(luna, 1000), terms(1, coin(luna, 5), 0)))
	f.ErrorIs(err, pledgeway.ErrState)
	f.True(pledgeway.IsTerminal(err))
	f.EqualValues(10_000, f.balance(acc("trader"), luna))
	_, _, err = f.intents.Collect(f.ctx, early)
	f.NoError(err)
}

// CF2: 1,000 and a fee of 1 are two amounts, and both or neither happen.
func TestCF2AtomicCollection(t *testing.T) {
	f := newFixture(t)
	f.fund(acc("trader"), luna, 5000)
	rev := f.schedule(trade(10, ""))
	ok := order("o1", "f1", coin(luna, 1000), terms(rev, coin(luna, 1), 1001))

	_, _, err := f.intents.Collect(f.ctx, order("cap", "f1", coin(luna, 1000), terms(rev, coin(luna, 1), 1000)))
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	_, _, err = f.intents.Collect(f.ctx, order("unsigned", "f1", coin(luna, 1000), nil))
	f.ErrorIs(err, pledgeway.ErrUnauthorized)

	f.bank.poolErr = errors.New("the pool is closed")
	before, _ := f.k.ExportGenesis(f.ctx)
	_, _, err = f.intents.Collect(f.ctx, ok)
	f.ErrorContains(err, "the pool is closed")
	f.False(pledgeway.IsTerminal(err))
	after, _ := f.k.ExportGenesis(f.ctx)
	f.Equal(before, after)
	f.EqualValues(5000, f.balance(acc("trader"), luna))
	f.bank.poolErr = nil

	_, _, err = f.intents.Collect(f.ctx, ok)
	f.NoError(err)
	r, replayed, err := f.intents.Collect(f.ctx, ok)
	f.NoError(err)
	f.True(replayed)
	f.EqualValues(1, r.Fee.Amount.Int64())
	f.EqualValues(1, f.inPool(luna))
	f.EqualValues(4999, f.balance(acc("trader"), luna))

	changed := ok
	changed.Basis = coin(luna, 2000)
	_, _, err = f.intents.Collect(f.ctx, changed)
	f.ErrorIs(err, pledgeway.ErrConflict)

	// A replay still gets the receipt after the prices changed.
	f.schedule()
	_, replayed, err = f.intents.Collect(f.ctx, ok)
	f.NoError(err)
	f.True(replayed)
}

// CF2, partial fills: the fee does not depend on how an order is split.
func TestSplitFillsCostTheSame(t *testing.T) {
	f := newFixture(t)
	f.fund(acc("trader"), luna, 1<<40)
	rev := f.schedule(trade(10, ""))
	signed := terms(rev, coin(luna, 1<<30), 0)
	for i, n := range []int64{400, 600} {
		r, _, err := f.intents.Collect(f.ctx, order("two", fmt.Sprint(i), coin(luna, n), signed))
		f.NoError(err)
		f.EqualValues(i, r.Fee.Amount.Int64())
	}
	r := rand.New(rand.NewSource(3))
	for i := range 100 {
		total, paid := int64(0), int64(0)
		for j := range 1 + r.Intn(12) {
			n := 1 + r.Int63n(30_000)
			res, _, err := f.intents.Collect(f.ctx, order(fmt.Sprint("r", i), fmt.Sprint(j), coin(luna, n), signed))
			f.NoError(err)
			total, paid = total+n, paid+res.Fee.Amount.Int64()
			f.Equal(total*10/10_000, paid)
		}
	}
	// Someone else's signature or terms cannot join the operation.
	other := order("two", "x", coin(luna, 1), signed)
	other.Payer = venue
	_, _, err := f.intents.Collect(f.ctx, other)
	f.ErrorIs(err, pledgeway.ErrConflict)
	f.roundTrip(t)
}

func TestProtectedFundsAreNeverTouched(t *testing.T) {
	f := newFixture(t)
	rev := f.schedule(trade(1000, ""))
	f.fund(acc("trader"), luna, 1000)
	f.fund(escrow, luna, 1_000_000)
	c := order("o1", "f1", coin(luna, 1000), terms(rev, coin(luna, 100), 0))
	c.Protected = sdkmath.NewInt(901)
	_, _, err := f.intents.Collect(f.ctx, c)
	f.ErrorIs(err, pledgeway.ErrInsufficient)
	f.False(pledgeway.IsTerminal(err))
	f.EqualValues(1000, f.balance(acc("trader"), luna))

	// What is protected may change before the retry.
	c.Protected = sdkmath.NewInt(900)
	_, _, err = f.intents.Collect(f.ctx, c)
	f.NoError(err)
	f.EqualValues(900, f.balance(acc("trader"), luna))
	c.Protected = sdkmath.NewInt(0)
	_, replayed, err := f.intents.Collect(f.ctx, c)
	f.NoError(err)
	f.True(replayed)

	// Escrow pays for nobody.
	c = order("o2", "f1", coin(luna, 1000), terms(rev, coin(luna, 100), 0))
	c.Payer = escrow.String()
	_, _, err = f.intents.Collect(f.ctx, c)
	f.ErrorIs(err, pledgeway.ErrNotAllowed)
	f.EqualValues(1_000_000, f.balance(escrow, luna))

	// Principal has no price, in any schedule.
	for _, r := range []types.Rule{
		{Module: "collateral", Action: "principal", Formula: types.Formula_FORMULA_SHARE, RateBps: 1, Denoms: []string{luna}},
		{Module: "obligations", Action: "principal", Formula: types.Formula_FORMULA_FIXED, Fixed: sdk.NewCoins(coin(usd, 1))},
	} {
		f.ErrorIs(r.Validate(), pledgeway.ErrNotAllowed)
	}
}

// Every split adds up to the fee, atom by atom.
func TestSharesReconcile(t *testing.T) {
	f := newFixture(t)
	f.fund(acc("trader"), luna, 1<<50)
	rev := f.schedule(trade(9973, "", types.Share{Bps: 3333}, types.Share{Destination: venue, Bps: 3333}, types.Share{Destination: guardian, Bps: 3334}))
	r := rand.New(rand.NewSource(5))
	signed := terms(rev, coin(luna, 1<<50), 0)
	start := f.balance(acc("trader"), luna)
	fees := int64(0)
	for i := range 300 {
		res, _, err := f.intents.Collect(f.ctx, order(fmt.Sprint("o", i), "f", coin(luna, 1+r.Int63n(200)), signed))
		f.NoError(err)
		sum := sdkmath.ZeroInt()
		for _, c := range res.Credits {
			sum = sum.Add(c.Amount)
		}
		f.Equal(res.Fee.Amount, sum)
		fees += res.Fee.Amount.Int64()
	}
	f.Equal(start-fees, f.balance(acc("trader"), luna))
	f.Equal(fees, f.inPool(luna)+f.balance(acc("venue"), luna)+f.balance(acc("guardian"), luna))
	f.roundTrip(t)
}

func TestApportion(t *testing.T) {
	f := newFixture(t)
	r := rand.New(rand.NewSource(9))
	for range 5000 {
		weights := make([]uint64, 1+r.Intn(8))
		sum := uint64(0)
		for i := range weights {
			if r.Intn(4) > 0 {
				weights[i] = uint64(r.Int63n(20_000))
			}
			sum += weights[i]
		}
		if sum == 0 {
			continue
		}
		amount := sdkmath.NewInt(r.Int63n(1 << uint(1+r.Intn(62))))
		total := sdkmath.ZeroInt()
		for i, p := range types.Apportion(amount, weights) {
			total = total.Add(p)
			f.True(weights[i] > 0 || p.IsZero())
			off := p.Mul(sdkmath.NewIntFromUint64(sum)).Sub(amount.Mul(sdkmath.NewIntFromUint64(weights[i]))).Abs()
			f.True(off.LT(sdkmath.NewIntFromUint64(sum)), "each part is within one atom")
		}
		f.True(total.Equal(amount))
	}
}

// CF4: every action has a class, and only a module whose code collects fees
// can have a price.
func TestCF4Coverage(t *testing.T) {
	f := newFixture(t)
	seen := map[string]bool{}
	for _, a := range types.Catalogue() {
		id := a.Module + "." + a.Name
		f.False(seen[id], id)
		seen[id] = true
		f.Equal(a.Class == types.Class_CLASS_BILLABLE, len(a.Formulas) > 0, id)
	}
	for _, module := range []string{"intents", "attestation", "topics", "policy", "operationalrisk", "collateral", "obligations", "agents",
		"payments", "dispatch", "routes", "randomness", "priceoracle", "listoracle", "voteext", "marketdata", "liquidstaking", "alliance",
		"vaults", "marketrisk", "liquidationqueue", "poolguard", "alliancelp", "liquidity", "incentives", "marketexecution", "perpetuals", "jobs", "ticker", "bank", "wasm", "ibc"} {
		f.True(types.KnownModule(module), module)
	}
	_, err := f.msg.SetSchedule(f.ctx, &types.MsgSetSchedule{Authority: gov, Schedule: types.Schedule{EffectiveHeight: 200, Reference: "x", Rules: []types.Rule{
		{Module: "payments", Action: "settlement", Formula: types.Formula_FORMULA_SHARE, RateBps: 1, Denoms: []string{usd}}}}})
	f.ErrorIs(err, pledgeway.ErrNotAllowed)
	f.Panics(func() { f.k.For("unknown") })

	// A percentage, a fixed price and a free action side by side.
	f.fund(acc("trader"), usd, 10_000)
	rev := f.schedule(trade(10, ""), route(7))
	_, _, err = f.intents.Collect(f.ctx, order("t", "f", coin(usd, 1000), terms(rev, coin(usd, 1), 0)))
	f.NoError(err)
	call := types.Charge{Action: "completion", Operation: "t", Fill: "f", Payer: trader, Terms: terms(rev, coin(usd, 7), 0)}
	call.Terms.Action = "completion"
	for _, fill := range []string{"f", "again"} {
		call.Fill = fill
		_, _, err = f.routes.Collect(f.ctx, call)
		f.NoError(err)
	}
	_, _, err = f.intents.Collect(f.ctx, types.Charge{Action: "cancel", Operation: "t2", Fill: "f", Payer: trader})
	f.NoError(err)
	_, _, err = f.intents.Collect(f.ctx, types.Charge{Action: "opaque", Operation: "t3", Fill: "f", Payer: trader})
	f.ErrorIs(err, pledgeway.ErrNotAllowed)
	f.EqualValues(8, f.inPool(usd), "a fixed price is paid once for an operation")
	f.roundTrip(t)
}

// CF6: success, failure and an unknown outcome of something that ends later.
func TestCF6AsynchronousRevenue(t *testing.T) {
	f := newFixture(t)
	f.fund(acc("trader"), usd, 1000)
	rule := types.Rule{Module: "routes", Action: "completion", Formula: types.Formula_FORMULA_SHARE, RateBps: 1000, Denoms: []string{usd}}
	rev := f.schedule(rule)
	charge := func(op string) types.Charge {
		c := types.Charge{Action: "completion", Operation: op, Payer: trader, Basis: coin(usd, 1000), Terms: terms(rev, coin(usd, 100), 0)}
		c.Terms.Action = "completion"
		return c
	}
	for _, op := range []string{"good", "bad", "unknown"} {
		for i := range 2 {
			r, replayed, err := f.routes.Reserve(f.ctx, charge(op))
			f.NoError(err)
			f.Equal(i == 1, replayed)
			f.EqualValues(100, r.Held.Amount.Int64())
		}
	}
	f.EqualValues(700, f.balance(acc("trader"), usd))
	f.EqualValues(300, f.balance(feesAcc, usd))
	different := charge("good")
	different.Basis = coin(usd, 999)
	_, _, err := f.routes.Reserve(f.ctx, different)
	f.ErrorIs(err, pledgeway.ErrConflict)
	direct := charge("good")
	direct.Fill = "f"
	_, _, err = f.routes.Collect(f.ctx, direct)
	f.ErrorIs(err, pledgeway.ErrConflict)

	// New prices do not reach what was signed before.
	f.schedule(route(500))
	f = f.roundTrip(t)

	_, _, err = f.routes.Settle(f.ctx, "good", coin(usd, 1001))
	f.Error(err)
	_, _, err = f.intents.Settle(f.ctx, "good", coin(usd, 900))
	f.ErrorIs(err, pledgeway.ErrNotFound, "another module cannot end it")
	for i := range 2 {
		r, replayed, err := f.routes.Settle(f.ctx, "good", coin(usd, 905))
		f.NoError(err)
		f.Equal(i == 1, replayed)
		f.EqualValues(90, r.Fee.Amount.Int64())
		f.EqualValues(10, r.Refunded.Int64())
	}
	_, _, err = f.routes.Release(f.ctx, "good")
	f.ErrorIs(err, pledgeway.ErrConflict)
	for i := range 2 {
		_, replayed, err := f.routes.Release(f.ctx, "bad")
		f.NoError(err)
		f.Equal(i == 1, replayed)
	}
	_, _, err = f.routes.Settle(f.ctx, "bad", coin(usd, 905))
	f.ErrorIs(err, pledgeway.ErrConflict)
	f.EqualValues(810, f.balance(acc("trader"), usd))
	f.EqualValues(100, f.balance(feesAcc, usd), "the unknown one stays")
	f.EqualValues(90, f.inPool(usd))
	open, err := f.qry.Reservations(f.ctx, &types.QueryReservationsRequest{Module: "routes"})
	f.NoError(err)
	f.Len(open.Reservations, 1)
	_, _, err = f.routes.Reserve(f.ctx, charge("bad"))
	f.True(pledgeway.IsTerminal(err))
	f.roundTrip(t)

	// A refund that cannot be sent leaves everything for a retry.
	f.bank.disabled[usd] = true
	_, _, err = f.routes.Release(f.ctx, "unknown")
	f.Error(err)
	f.bank.disabled[usd] = false
	_, replayed, err := f.routes.Release(f.ctx, "unknown")
	f.NoError(err)
	f.False(replayed)
	f.Zero(f.balance(feesAcc, usd))
}

// A send hook that charges the same operation again finds it charged.
func TestReentrantHook(t *testing.T) {
	f := newFixture(t)
	f.fund(acc("trader"), luna, 1000)
	rev := f.schedule(trade(100, ""))
	c := order("o", "f", coin(luna, 1000), terms(rev, coin(luna, 10), 0))
	calls := 0
	f.bank.onSend = func(ctx context.Context) {
		f.bank.onSend = nil
		_, replayed, err := f.intents.Collect(sdk.UnwrapSDKContext(ctx), c)
		f.NoError(err)
		f.True(replayed)
		calls++
	}
	_, _, err := f.intents.Collect(f.ctx, c)
	f.NoError(err)
	f.Equal(1, calls)
	f.EqualValues(990, f.balance(acc("trader"), luna))
}

func TestScheduleRules(t *testing.T) {
	f := newFixture(t)
	set := func(change func(*types.Schedule)) error {
		s := types.Schedule{EffectiveHeight: 110, Reference: "p", Rules: []types.Rule{trade(10, "")}}
		change(&s)
		_, err := f.msg.SetSchedule(f.ctx, &types.MsgSetSchedule{Authority: gov, Schedule: s})
		return err
	}
	for name, change := range map[string]func(*types.Schedule){
		"notice":      func(s *types.Schedule) { s.EffectiveHeight = 109 },
		"predecessor": func(s *types.Schedule) { s.Predecessor = 1 },
		"reference":   func(s *types.Schedule) { s.Reference = "" },
		"rate":        func(s *types.Schedule) { s.Rules[0].RateBps = 10_001 },
		"zero rate":   func(s *types.Schedule) { s.Rules[0].RateBps = 0 },
		"denoms":      func(s *types.Schedule) { s.Rules[0].Denoms = nil },
		"repeated":    func(s *types.Schedule) { s.Rules = append(s.Rules, s.Rules[0]) },
		"shares":      func(s *types.Schedule) { s.Rules[0].Shares = []types.Share{{Bps: 9_999}} },
		"blocked": func(s *types.Schedule) {
			s.Rules[0].Shares = []types.Share{{Destination: escrow.String(), Bps: 10_000}}
		},
		"formula": func(s *types.Schedule) { s.Rules[0].Formula = 9 },
	} {
		f.Error(set(change), name)
	}
	f.NoError(set(func(*types.Schedule) {}))
	f.ErrorIs(set(func(*types.Schedule) {}), pledgeway.ErrState, "one pending schedule")
	_, err := f.msg.CancelSchedule(f.ctx, &types.MsgCancelSchedule{Authority: gov, Revision: 1})
	f.NoError(err)
	f.NoError(set(func(*types.Schedule) {}))
	s, err := f.qry.Schedule(f.ctx, &types.QueryScheduleRequest{})
	f.NoError(err)
	f.EqualValues(2, s.Pending.Revision, "a cancelled revision is not used again")
	f.at(110)
	_, err = f.msg.CancelSchedule(f.ctx, &types.MsgCancelSchedule{Authority: gov, Revision: 2})
	f.ErrorIs(err, pledgeway.ErrState)
	f.roundTrip(t)
}

// A reservation is all that its payer signed for, also after it ended and in
// another chain that starts from the state.
func TestEndedReservationClosesTheOperation(t *testing.T) {
	f := newFixture(t)
	f.fund(acc("trader"), usd, 1000)
	market, trades := f.k.For("marketexecution"), f.k.TradeFees()
	rev := f.schedule(types.Rule{Module: "marketexecution", Action: "trade", Formula: types.Formula_FORMULA_SHARE, RateBps: 100, Denoms: []string{usd}}, route(7))
	charge := func(op, fill string) types.Charge {
		c := types.Charge{Action: "completion", Operation: op, Fill: fill, Payer: trader, Basis: coin(usd, 100), Terms: terms(rev, coin(usd, 7), 0)}
		c.Terms.Action = "completion"
		return c
	}
	for _, op := range []string{"settled", "released"} {
		_, _, err := f.routes.Reserve(f.ctx, charge(op, ""))
		f.NoError(err)
	}
	_, _, err := f.routes.Settle(f.ctx, "settled", coin(usd, 100))
	f.NoError(err)
	_, _, err = f.routes.Release(f.ctx, "released")
	f.NoError(err)
	c := charge("order", "")
	c.Action, c.Terms.Action = "trade", "trade"
	_, _, err = market.Reserve(f.ctx, c)
	f.NoError(err)
	credit := expected.TradeFeeCredit{Market: "m", Operation: "order", Fill: "late", Revision: rev, Basis: coin(usd, 100), Amount: sdkmath.NewInt(1)}
	f.ErrorIs(trades.CreditTradeFee(f.ctx, acc("trader"), credit), pledgeway.ErrConflict)
	_, _, err = market.Settle(f.ctx, "order", coin(usd, 100))
	f.NoError(err)
	f.ErrorIs(trades.CreditTradeFee(f.ctx, acc("trader"), credit), pledgeway.ErrConflict)

	f = f.roundTrip(t)
	before := f.balance(acc("trader"), usd)
	for _, op := range []string{"settled", "released"} {
		_, _, err = f.routes.Collect(f.ctx, charge(op, "late"))
		f.ErrorIs(err, pledgeway.ErrConflict)
		f.True(pledgeway.IsTerminal(err))
	}
	f.Equal(before, f.balance(acc("trader"), usd))

	// A fill may have the name that reservations use, and others follow it.
	for _, fill := range []string{"result", "next"} {
		_, _, err = f.routes.Collect(f.ctx, charge("fills", fill))
		f.NoError(err)
	}
}

func TestGenesisRefusesInconsistentCharges(t *testing.T) {
	f := newFixture(t)
	f.fund(acc("trader"), usd, 1000)
	rev := f.schedule(trade(100, ""), route(7))
	_, _, err := f.intents.Collect(f.ctx, order("o", "f", coin(usd, 1000), terms(rev, coin(usd, 10), 0)))
	f.NoError(err)
	c := types.Charge{Action: "completion", Operation: "r", Payer: trader, Terms: terms(rev, coin(usd, 7), 0)}
	c.Terms.Action = "completion"
	_, _, err = f.routes.Reserve(f.ctx, c)
	f.NoError(err)
	for name, change := range map[string]func(*types.GenesisState){
		"credits":       func(g *types.GenesisState) { g.Receipts[0].Credits[0].Amount = sdkmath.NewInt(9) },
		"series":        func(g *types.GenesisState) { g.Series[0].Fee.Amount = sdkmath.NewInt(9) },
		"held":          func(g *types.GenesisState) { g.Reservations[0].Held.Amount = sdkmath.NewInt(6) },
		"unbacked":      func(g *types.GenesisState) {},
		"revision":      func(g *types.GenesisState) { g.LastRevision = 0 },
		"unknown":       func(g *types.GenesisState) { g.Receipts[0].Revision = 9 },
		"twice":         func(g *types.GenesisState) { g.Receipts = append(g.Receipts, g.Receipts[0]) },
		"twice a hold":  func(g *types.GenesisState) { g.Reservations = append(g.Reservations, g.Reservations[0]) },
		"future height": func(g *types.GenesisState) { g.Receipts[0].Height = 1 << 40 },
	} {
		g, err := f.k.ExportGenesis(f.ctx)
		f.NoError(err)
		change(g)
		next := empty(t)
		next.ctx = next.ctx.WithBlockHeight(f.ctx.BlockHeight())
		if name != "unbacked" {
			next.fund(feesAcc, usd, 7)
		}
		f.Error(next.k.InitGenesis(next.ctx, *g), name)
	}
}

func TestTradeFees(t *testing.T) {
	f := newFixture(t)
	trades := f.k.TradeFees()
	f.fund(escrow, luna, 10_000)
	rule := func(bps uint32) types.Rule {
		r := trade(bps, "")
		r.Module = "marketexecution"
		return r
	}
	credit := func(op, fill string, revision uint64, basis, amount int64) error {
		return trades.CreditTradeFee(f.ctx, escrow, expected.TradeFeeCredit{Market: "a/b", Operation: op, Fill: fill, Revision: revision, Basis: coin(luna, basis), Amount: sdkmath.NewInt(amount)})
	}
	revision, bps, err := trades.TradeFee(f.ctx, "a/b")
	f.NoError(err)
	f.Zero(revision)
	f.Zero(bps)
	f.NoError(credit("free", "1", 0, 1000, 0))
	f.Error(credit("free", "1", 0, 1000, 1))

	rev := f.schedule(rule(10))
	revision, bps, err = trades.TradeFee(f.ctx, "a/b")
	f.NoError(err)
	f.Equal(rev, revision)
	f.EqualValues(10, bps)
	f.ErrorIs(credit("old", "1", 0, 1000, 0), pledgeway.ErrState)
	f.NoError(credit("o", "1", rev, 400, 0))
	f.Error(credit("o", "2", rev, 600, 0), "too little")
	f.Error(credit("o", "2", rev, 600, 2), "too much")
	f.bank.poolErr = errors.New("closed")
	f.Error(credit("o", "2", rev, 600, 1))
	f.bank.poolErr = nil
	f.NoError(credit("o", "2", rev, 600, 1))
	f.ErrorIs(credit("o", "2", rev, 600, 1), pledgeway.ErrConflict)
	f.EqualValues(1, f.inPool(luna))
	f.EqualValues(9999, f.balance(escrow, luna))
	f = f.roundTrip(t)
	trades = f.k.TradeFees()

	// A new schedule with the same rate for trades leaves the orders alone.
	f.schedule(rule(10), route(1))
	f.NoError(credit("o", "3", rev, 1000, 1))
	f.schedule(rule(11))
	f.ErrorIs(credit("o", "4", rev, 1000, 1), pledgeway.ErrState)
	f.EqualValues(2, f.inPool(luna))
	f.roundTrip(t)
}
