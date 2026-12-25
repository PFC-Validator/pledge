package keeper_test

import (
	"fmt"
	"strconv"
	"testing"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

func budgetTrigger(bound, clear int64) types.Trigger {
	return types.Trigger{
		Id: "drained", Kind: types.TriggerKind_TRIGGER_KIND_BUDGET, Budget: outflow,
		Bound: sdkmath.NewInt(bound), ClearBound: sdkmath.NewInt(clear), TargetState: restricted,
	}
}

// The effect that reaches a boundary cannot record the trip, because a failure
// would take the trip along. The next block does, even if the window is over.
func TestBudgetTripIsRecordedByTheNextBlock(t *testing.T) {
	f := newFixture(t)
	v := vaultVersion()
	v.Budgets[0] = rolling(outflow, usd, 10_000, 1, 1)
	v.Triggers = []types.Trigger{budgetTrigger(8_000, 0)}
	f.register(v)
	f.ErrorIs(f.settle(f.app, request(pay, "fails", 8_000), true), errHandler)
	f.advance(1)
	f.Empty(f.incidents())

	f.NoError(f.settle(f.app, request(pay, "big", 8_000), false))
	f.held(f.settle(f.app, request(pay, "same-block", 1), false), "risk_trigger:drained")
	f.Empty(f.incidents())
	f.restart()
	f.advance(1)
	f.Equal(int64(10_000), f.budget().Remaining.Int64(), "the window has moved on")
	incidents := f.incidents()
	f.Len(incidents, 1)
	f.Equal(int64(8_000), incidents[0].Measured.Int64())
	f.Empty(incidents[0].Initiator)

	// Later failures leave the trip alone.
	f.held(f.settle(f.app, request(pay, "later", 1), true), "risk_tripped:drained")
	f.advance(5)
	_, own := f.state(vault)
	f.Equal(restricted, own)
	f.Len(f.incidents(), 1)
}

// A looser version that is ready must not get ahead of a trip that the same
// block is about to record.
func TestLooserVersionWaitsForAnUnrecordedTrip(t *testing.T) {
	f := newFixture(t)
	v := vaultVersion()
	v.Triggers = []types.Trigger{budgetTrigger(8_000, 0)}
	f.register(v)
	looser := vaultVersion()
	looser.Triggers = []types.Trigger{budgetTrigger(9_999, 9_000)}
	res := f.update(looser)
	f.approveVersion(vault, res.Commitment, rec1, rec2)
	f.advance(9)
	f.NoError(f.settle(f.app, request(pay, "big", 8_000), false))
	f.advance(1)
	f.Len(f.incidents(), 1)
	f.Equal(uint64(1), f.scope().Version)
}

func TestTightTriggerTripsAtOnce(t *testing.T) {
	f := newFixture(t)
	v := vaultVersion()
	v.Triggers = []types.Trigger{budgetTrigger(8_000, 0)}
	f.register(v)
	f.NoError(f.settle(f.app, request(pay, "some", 4_000), false))
	v.Triggers = []types.Trigger{budgetTrigger(4_000, 0)}
	f.True(f.update(v).Active)
	f.held(f.settle(f.app, request(pay, "more", 1), false), "risk_trigger:drained")
	f.advance(1)
	f.Len(f.incidents(), 1)
}

func TestNewTripCancelsRecovery(t *testing.T) {
	f := newFixture(t)
	f.register(watched())
	f.observe(observation(gap, 1, f.now(), 0))
	f.guard(restricted)
	f.reconcile("books", 0)
	id := f.request(normal, "books")
	f.approve(id, rec1, rec2)
	f.observe(observation(gap, 2, f.now(), 100))
	f.Equal(1, f.events("RecoveryCancelled"))
	f.advance(10)
	f.observe(observation(gap, 3, f.now(), 0))
	f.ErrorIs(f.finalize(id), pledgeway.ErrState)
	_, err := f.tryRequest(requester, normal, "books")
	f.ErrorIs(err, pledgeway.ErrState, "the snapshot is older than the trip")

	// Another snapshot in the meantime leaves the scope as it is.
	f.reconcile("books 2", 0)
	id = f.request(normal, "books 2")
	f.approve(id, rec1, rec2)
	f.advance(10)
	f.reconcile("books 3", 0)
	f.ErrorIs(f.finalize(id), pledgeway.ErrState)
	f.reconcile("books 2", 0)
	f.NoError(f.finalize(id))
}

func TestPartialRecoveryKeepsLesserTrips(t *testing.T) {
	f := newFixture(t)
	f.register(vaultVersion())
	f.guard(restricted)
	f.guard(halted)
	f.held(f.settle(f.app, types.Request{Scope: vault, Action: safe, Operation: "claim"}, false), "risk_tripped:guardian")
	f.NoError(f.settle(f.app, types.Request{Scope: vault, Action: types.ActionReceive, Operation: "in"}, false))
	f.reconcile("books", 0)
	for _, target := range []types.State{halted, 0, 9} {
		_, err := f.tryRequest(requester, target, "books")
		f.Error(err)
	}
	id := f.request(exitOnly, "books")
	f.approve(id, rec1, rec2)
	f.advance(10)
	f.NoError(f.finalize(id))
	f.restart()
	f.NoError(f.settle(f.app, types.Request{Scope: vault, Action: safe, Operation: "claim"}, false))
	state, own := f.state(vault)
	f.Equal(exitOnly, state)
	f.Equal(exitOnly, own)
	f.Len(f.scope().ActiveIncidents, 1)
	id = f.request(normal, "books")
	f.approve(id, rec1, rec2)
	f.advance(10)
	f.NoError(f.finalize(id))
	f.Empty(f.scope().ActiveIncidents)
}

func TestReconciliationCountsReservations(t *testing.T) {
	f := newFixture(t)
	f.register(vaultVersion())
	_, _, err := f.app.ReserveRisk(f.ctx, async("remote", "leg", 1))
	f.NoError(err)
	f.guard(restricted)
	msg := &types.MsgReconcile{Reconciler: reconciler, Scope: vault, Commitment: []byte("books"), SnapshotHeight: f.ctx.BlockHeight()}
	_, err = f.msg.Reconcile(f.ctx, msg)
	f.ErrorIs(err, pledgeway.ErrState)
	msg.OpenReservations = 1
	_, err = f.msg.Reconcile(f.ctx, msg)
	f.NoError(err)
	f.Equal(1, f.events("ScopeReconciled"))
	msg.SnapshotHeight--
	_, err = f.msg.Reconcile(f.ctx, msg)
	f.Error(err, "a snapshot from before the trip")
	msg.SnapshotHeight++
	msg.Reconciler = owner
	_, err = f.msg.Reconcile(f.ctx, msg)
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
}

func TestTriggerKinds(t *testing.T) {
	const a, b = "a", "b"
	kind := func(k types.TriggerKind, bound, clear int64) types.Trigger {
		return types.Trigger{Id: "t", Kind: k, Signal: a, Bound: sdkmath.NewInt(bound), ClearBound: sdkmath.NewInt(clear), TargetState: restricted}
	}
	divergence := kind(types.TriggerKind_TRIGGER_KIND_DIVERGENCE, 500, 100)
	divergence.Reference = b
	for name, c := range map[string]struct {
		trigger    types.Trigger
		calm, trip [2]int64
	}{
		"below":               {kind(types.TriggerKind_TRIGGER_KIND_BELOW, -5, 0), [2]int64{-4, 0}, [2]int64{-5, 0}},
		"divergence":          {divergence, [2]int64{104_999, 100_000}, [2]int64{105_000, 100_000}},
		"divergence down":     {divergence, [2]int64{95_001, 100_000}, [2]int64{95_000, 100_000}},
		"divergence at zero":  {divergence, [2]int64{0, 0}, [2]int64{1, 0}},
		"divergence negative": {divergence, [2]int64{-100, -100}, [2]int64{100, -100}},
	} {
		f := newFixture(t)
		v := vaultVersion()
		v.Signals, v.Triggers = []types.Signal{signal(a, restricted), signal(b, restricted)}, []types.Trigger{c.trigger}
		f.register(v)
		for i, values := range [][2]int64{c.calm, c.trip} {
			f.observe(observation(b, uint64(i+1), f.now(), values[1]))
			f.observe(observation(a, uint64(i+1), f.now(), values[0]))
			f.Len(f.incidents(), i, name)
		}
	}

	// A silent source is reported by anyone, once it is old enough.
	f := newFixture(t)
	v := vaultVersion()
	v.Signals, v.Triggers = []types.Signal{signal(a, restricted)}, []types.Trigger{kind(types.TriggerKind_TRIGGER_KIND_AGE, 900, 60)}
	v.Triggers[0].TargetState = exitOnly
	f.register(v)
	f.observe(observation(a, 1, f.now(), 0))
	f.advance(149)
	_, err := f.trip(stranger, "t", 0)
	f.ErrorIs(err, pledgeway.ErrState)
	state, _ := f.state(vault)
	f.Equal(restricted, state)
	f.advance(1)
	state, own := f.state(vault)
	f.Equal(exitOnly, state)
	f.Equal(normal, own)
	_, err = f.trip(stranger, "t", 0)
	f.NoError(err)
	f.observe(observation(a, 2, f.now(), 0))
	_, own = f.state(vault)
	f.Equal(exitOnly, own, "a fresh signal alone recovers nothing")
}

func TestBudgetsFailClosed(t *testing.T) {
	f := newFixture(t)
	v := vaultVersion()
	imbalance := rolling("imbalance", "bps", 100, 20, 5)
	imbalance.ApplicationDefined, imbalance.MaxPerOperation = true, sdkmath.NewInt(40)
	v.Budgets = append(v.Budgets, imbalance)
	v.Actions[0].Budgets = append(v.Actions[0].Budgets, imbalance.Id)
	f.register(v)
	amounts := func(op string, list ...types.Amount) error {
		_, _, err := f.app.AuthorizeAndConsume(f.ctx, types.Request{Scope: vault, Action: pay, Operation: op, Amounts: list})
		return err
	}
	amount := func(measure string, n int64) types.Amount {
		return types.Amount{Measure: measure, Amount: sdkmath.NewInt(n)}
	}
	f.ErrorIs(amounts("no-measure", amount(usd, 1)), pledgeway.ErrNotAllowed)
	f.ErrorIs(amounts("no-amounts"), pledgeway.ErrNotAllowed)
	f.ErrorIs(amounts("other-asset", amount(usd, 1), amount("bps", 0), amount(luna, 1)), pledgeway.ErrNotAllowed)
	f.ErrorIs(amounts("zero", amount(usd, 0), amount("bps", 0)), pledgeway.ErrNotAllowed)
	f.Error(amounts("negative", amount(usd, -1), amount("bps", 0)))
	f.Error(amounts("twice", amount(usd, 1), amount(usd, 1)))
	f.held(amounts("both", amount(usd, 10_001), amount("bps", 41)), "risk_operation_limit:imbalance", "risk_capacity:outflow")
	f.NoError(amounts("ok", amount("bps", 0), amount(usd, 1)))
	// The order of the amounts is not part of the request.
	f.NoError(amounts("ok", amount(usd, 1), amount("bps", 0)))
	f.Equal(int64(9_999), f.budget().Remaining.Int64())

	f.ErrorIs(f.settle(f.app, types.Request{Scope: vault, Action: "unknown", Operation: "x"}, false), pledgeway.ErrNotAllowed)
	terms := request(draw, "bound", 1)
	terms.Terms = []byte("to the supplier")
	f.NoError(f.settle(f.app, terms, false))
	terms.Terms = []byte("to someone else")
	err := f.settle(f.app, terms, false)
	f.ErrorIs(err, pledgeway.ErrConflict)
	f.True(pledgeway.IsTerminal(err))
	_, _, err = f.app.ReserveRisk(f.ctx, async("ok", "leg", 1))
	f.Error(err)
}

func TestUnregisteredScopeRestrictsNothing(t *testing.T) {
	f := newFixture(t)
	op, replayed, err := f.app.AuthorizeAndConsume(f.ctx, request(pay, "x", 1))
	f.NoError(err)
	f.False(replayed)
	f.Empty(op.Operation)
	d, err := f.app.Check(f.ctx, request(pay, "x", 1))
	f.NoError(err)
	f.True(d.Allowed)
	f.False(d.Registered)
	outcome, err := f.app.Observe(f.ctx, vault, observation(gap, 1, f.now(), 1))
	f.NoError(err)
	f.Zero(outcome)
	_, _, err = f.app.CommitRisk(f.ctx, settlement("x", 0))
	f.ErrorIs(err, pledgeway.ErrNotFound)
	// A message has no such exception.
	_, err = f.msg.AuthorizeAndConsume(f.ctx, &types.MsgAuthorizeAndConsume{Handler: poolAddr, Request: request(pay, "x", 1)})
	f.ErrorIs(err, pledgeway.ErrNotFound)
}

// A module can be a producer and a reconciler too.
func TestModuleReportsAndReconciles(t *testing.T) {
	f := newFixture(t)
	routes := f.k.For("routes", 1)
	v := watched()
	v.Scope, v.Handler = "route/acme/usdc", types.Handler{Address: addrOf("routes"), Code: "native/routes/1"}
	v.Signals[0].Producer, v.Recovery.Reconciler = addrOf("routes"), addrOf("routes")
	f.register(v)
	outcome, err := routes.Observe(f.ctx, v.Scope, observation(gap, 1, f.now(), 100))
	f.NoError(err)
	f.Equal(types.SignalOutcome_SIGNAL_OUTCOME_ACCEPTED, outcome)
	_, own := f.state(v.Scope)
	f.Equal(exitOnly, own)
	_, err = f.app.Observe(f.ctx, v.Scope, observation(gap, 2, f.now(), 0))
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	f.NoError(routes.Reconcile(f.ctx, v.Scope, []byte("books"), f.ctx.BlockHeight(), 0))
	f.ErrorIs(f.app.Reconcile(f.ctx, v.Scope, []byte("books"), f.ctx.BlockHeight(), 0), pledgeway.ErrUnauthorized)
}

type subjects map[string]string

func (s subjects) SubjectOwner(_ sdk.Context, ref string) (sdk.AccAddress, error) {
	if o, ok := s[ref]; ok {
		return sdk.AccAddressFromBech32(o)
	}
	return nil, pledgeway.ErrNotFound
}

// Whoever takes over a namespace cannot put a brake on someone else's vault.
func TestOnlyTheVaultOwnerRegistersItsScope(t *testing.T) {
	f := newFixture(t)
	f.k.RegisterSubjects(types.TypeVault, subjects{"acme/main": stranger})
	f.ErrorIs(f.tryRegister(vaultVersion()), pledgeway.ErrUnauthorized)
	f.k.RegisterSubjects(types.TypeVault, subjects{"acme/main": owner})
	f.NoError(f.tryRegister(vaultVersion()))
}

// A contract that migrates is refused until its scope names the new code.
func TestContractCode(t *testing.T) {
	f := newFixture(t)
	v := vaultVersion()
	v.Scope, v.Handler = "pool/acme/main", types.Handler{Address: poolAddr, Code: "wasm/7"}
	f.register(v)
	use := func(op string) error {
		r := request(pay, op, 1)
		r.Scope = v.Scope
		_, err := f.msg.AuthorizeAndConsume(f.ctx, &types.MsgAuthorizeAndConsume{Handler: poolAddr, Request: r})
		return err
	}
	f.NoError(use("before"))
	f.contracts[poolAddr] = "wasm/9"
	f.ErrorIs(use("after"), pledgeway.ErrUnauthorized)
	v.Handler.Code = "wasm/9"
	f.True(f.update(v).Active)
	f.NoError(use("after"))
	v.Handler.Address = addr("other pool")
	f.contracts[v.Handler.Address] = "wasm/9"
	res := f.update(v)
	f.False(res.Active)
	f.Equal([]string{"handler"}, res.Loosens)
}

func TestFixedWindowInSeconds(t *testing.T) {
	f := newFixture(t)
	v := vaultVersion()
	b := &v.Budgets[0]
	b.Algorithm, b.Unit = types.WindowAlgorithm_WINDOW_ALGORITHM_FIXED, types.WindowUnit_WINDOW_UNIT_SECONDS
	b.Window, b.BucketWidth, b.MaxBoundaryBurst = 60, 60, sdkmath.NewInt(20_000)
	f.register(v)
	f.advance(9)
	f.NoError(f.settle(f.app, request(pay, "end", 10_000), false))
	f.Equal(uint64(f.now()+6), f.budget().NextRefill)
	f.held(f.settle(f.app, request(pay, "over", 1), false), "risk_capacity:outflow")
	f.advance(1)
	f.NoError(f.settle(f.app, request(pay, "start", 10_000), false))
}

// What the start of a block does not get to is applied when it is needed.
func TestBacklogDoesNotChangeWhatApplies(t *testing.T) {
	f := newFixture(t)
	p := types.DefaultParams()
	p.MaxDuePerBlock = 1
	_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: owner, Params: p})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	_, err = f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: p})
	f.NoError(err)
	f.register(vaultVersion())
	first := vaultVersion()
	for i := range 3 {
		first.Scope = fmt.Sprintf("vault/acme/a%d", i)
		f.register(first)
		v := first
		v.EffectiveHeight = f.ctx.BlockHeight() + 1
		v.Budgets = []types.Budget{rolling(outflow, usd, 1, 20, 5)}
		f.update(v)
	}
	v := vaultVersion()
	v.EffectiveHeight = f.ctx.BlockHeight() + 1
	v.Budgets[0] = rolling(outflow, usd, 5, 20, 5)
	f.update(v)
	f.advance(1)
	f.held(f.settle(f.app, request(pay, "x", 6), false), "risk_capacity:outflow")
	f.NoError(f.settle(f.app, request(pay, "x", 5), false))
	f.Equal(uint64(2), f.scope().Version)
}

func TestSignalHistoryIsBounded(t *testing.T) {
	f := newFixture(t)
	f.register(watched())
	for i := range 9 {
		f.observe(observation(gap, uint64(i*3+1), f.now(), int64(i)))
	}
	r, err := f.qry.SignalHistory(f.ctx, &types.QuerySignalHistoryRequest{Scope: vault, Signal: gap})
	f.NoError(err)
	f.Len(r.Records, 4)
	f.Equal(uint64(16), r.Records[0].Observation.Revision)
	f.Equal(uint64(25), r.Records[3].Observation.Revision)
	f.restart()

	// A new producer starts a stream of its own, and the scope waits for it.
	v := watched()
	v.Signals[0].Producer = stranger
	res := f.update(v)
	f.approveVersion(vault, res.Commitment, rec1, rec2)
	f.advance(10)
	s, err := f.qry.Signal(f.ctx, &types.QuerySignalRequest{Scope: vault, Signal: gap})
	f.NoError(err)
	f.Nil(s.Record)
	f.held(f.settle(f.app, request(pay, "x", 1), false), "risk_signal_missing:gap")
	_, err = f.submit(vault, observation(gap, 99, f.now(), 0))
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	_, err = f.msg.SubmitSignal(f.ctx, &types.MsgSubmitSignal{Producer: stranger, Scope: vault, Observation: observation(gap, 1, f.now(), 0)})
	f.NoError(err)
	f.NoError(f.settle(f.app, request(pay, "x", 1), false))
	f.restart()
}

func TestQueriesPage(t *testing.T) {
	f := newFixture(t)
	f.register(vaultVersion())
	for i := range 5 {
		_, _, err := f.app.ReserveRisk(f.ctx, async(fmt.Sprintf("op/%d", i), fmt.Sprint(i), 1))
		f.NoError(err)
	}
	r, err := f.qry.Reservations(f.ctx, &types.QueryReservationsRequest{Scope: vault})
	f.NoError(err)
	f.Len(r.Reservations, 5)
	op, err := f.qry.Operation(f.ctx, &types.QueryOperationRequest{Scope: vault, Action: pay, Operation: "op/3"})
	f.NoError(err)
	f.Equal(r.Reservations[3], op.Operation)
	s, err := f.qry.Scopes(f.ctx, &types.QueryScopesRequest{})
	f.NoError(err)
	f.Len(s.Scopes, 1)
	_, err = f.qry.EffectiveState(f.ctx, &types.QueryEffectiveStateRequest{Scope: "vault/acme/none"})
	f.Error(err)
	_, err = f.qry.PendingRecovery(f.ctx, &types.QueryPendingRecoveryRequest{Scope: vault})
	f.Error(err)
	_, err = f.qry.Reconciliation(f.ctx, &types.QueryReconciliationRequest{Scope: vault})
	f.Error(err)
	v, err := f.qry.ScopeVersion(f.ctx, &types.QueryScopeVersionRequest{Scope: vault, Version: 1})
	f.NoError(err)
	f.Equal(pay, v.Version.Actions[0].Canonical)
}

// A trip during a recovery ends it, also when the same trip is active
// already or the new one is less strict.
func TestRepeatedTripEndsRecovery(t *testing.T) {
	budgeted := func() types.ScopeVersion {
		v := watched()
		v.Budgets[0] = rolling(outflow, usd, 10_000, 1, 1)
		v.Actions[2].Budgets = []string{outflow}
		v.Triggers = append(v.Triggers, budgetTrigger(8_000, 0))
		return v
	}
	guard := func(target types.State) func(*fixture) { return func(f *fixture) { f.guard(target) } }
	see := func(revision uint64, value int64) func(*fixture) {
		return func(f *fixture) { f.observe(observation(gap, revision, f.now(), value)) }
	}
	claim := func(operation string) func(*fixture) {
		return func(f *fixture) {
			f.NoError(f.settle(f.app, request(safe, operation, 8_000), false))
			f.advance(1)
		}
	}
	conflict := func(revision uint64) func(*fixture) {
		return func(f *fixture) {
			see(revision, 1)(f)
			see(revision, 2)(f)
		}
	}
	for name, c := range map[string]struct{ first, again func(*fixture) }{
		"guardian, same level":  {guard(exitOnly), guard(exitOnly)},
		"guardian, lower level": {guard(exitOnly), guard(restricted)},
		"signal":                {see(2, 100), see(4, 100)},
		"budget":                {claim("a"), claim("b")},
		"conflict":              {conflict(2), conflict(4)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.register(budgeted())
			see(1, 0)(f)
			c.first(f)
			_, before := f.state(vault)
			count := len(f.incidents())
			f.advance(2)
			see(3, 0)(f)
			f.reconcile("books", 0)
			id := f.request(normal, "books")
			f.approve(id, rec1, rec2)
			c.again(f)
			f.Len(f.incidents(), count+1)
			f.Equal(1, f.events("RecoveryCancelled"))
			f.Zero(f.scope().PendingRecovery)
			_, after := f.state(vault)
			f.Equal(before, after)

			// Neither calm input nor time brings the recovery back.
			f.restart()
			f.advance(10)
			see(5, 0)(f)
			f.ErrorIs(f.finalize(id), pledgeway.ErrState)
			f.ErrorIs(f.settle(f.app, request(pay, "x", 1), false), pledgeway.ErrHeld)
			_, err := f.tryRequest(requester, normal, "books")
			f.ErrorIs(err, pledgeway.ErrState, "the books are older than the trip")
			f.reconcile("books 2", 0)
			id = f.request(normal, "books 2")
			f.approve(id, rec1, rec2)
			f.advance(10)
			f.NoError(f.finalize(id))
			f.Empty(f.scope().ActiveIncidents)
		})
	}
}

// Old evidence alone does not end a recovery. Someone who trips on a bound
// that is still reached does, once for each recovery.
func TestKeeperTripDuringRecovery(t *testing.T) {
	f := newFixture(t)
	f.register(watched())
	f.observe(observation(gap, 1, f.now(), 100))
	f.reconcile("books", 0)
	id := f.request(normal, "books")
	f.NoError(f.k.Due.Set(f.ctx, collections.Join(f.ctx.BlockHeight()+1, vault)))
	f.advance(1)
	f.Equal(id, f.scope().PendingRecovery)
	f.Len(f.incidents(), 1)

	res, err := f.trip(stranger, gapTrip, 0)
	f.NoError(err)
	f.True(res.Recorded)
	f.Zero(f.scope().PendingRecovery)
	again, err := f.trip(stranger, gapTrip, 0)
	f.NoError(err)
	f.False(again.Recorded)
	f.Equal(res.Incident, again.Incident)

	f.reconcile("books", 0)
	id = f.request(normal, "books")
	f.observe(observation(gap, 2, f.now(), 0))
	_, err = f.trip(stranger, gapTrip, 0)
	f.ErrorIs(err, pledgeway.ErrState)
	f.Equal(id, f.scope().PendingRecovery)
}

// A record is an ordinary charge that neither the state nor the capacity
// refuses.
func TestRecordTakesMoreThanTheCapacity(t *testing.T) {
	f := newFixture(t)
	v := vaultVersion()
	v.Budgets[0].MaxPerOperation = sdkmath.NewInt(5_000)
	v.Triggers = []types.Trigger{budgetTrigger(12_000, 0)}
	f.register(v)
	window := int(v.Budgets[0].Window + v.Budgets[0].BucketWidth)
	_, _, err := f.app.ReserveRisk(f.ctx, async("remote", "leg", 3_000))
	f.NoError(err)
	f.held(f.settle(f.app, request(pay, "big", 30_000), false), "risk_operation_limit:"+outflow, "risk_capacity:"+outflow)

	consumed := f.events("RiskBudgetConsumed")
	op, replayed, err := f.app.Record(f.ctx, request(pay, "big", 30_000))
	f.NoError(err)
	f.False(replayed)
	f.Equal(types.OperationState_OPERATION_STATE_CONSUMED, op.State)
	f.Equal(int64(30_000), op.Charges[0].Amount.Int64())
	f.Equal(consumed+1, f.events("RiskBudgetConsumed"))
	_, replayed, err = f.app.Record(f.ctx, request(pay, "big", 30_000))
	f.NoError(err)
	f.True(replayed)
	_, _, err = f.app.Record(f.ctx, request(pay, "big", 30_001))
	f.True(pledgeway.IsTerminal(err), "%v", err)

	taken := func(used, reserved int64) {
		t.Helper()
		b := f.budget()
		f.Equal([]int64{used, reserved, 0}, []int64{b.Used.Int64(), b.Reserved.Int64(), b.Remaining.Int64()})
	}
	taken(30_000, 3_000)
	f.held(f.settle(f.app, request(pay, "small", 1), false), "risk_trigger:drained", "risk_capacity:"+outflow)
	f.restart()
	f.advance(1)
	incidents := f.incidents()
	f.Len(incidents, 1)
	f.Equal(int64(33_000), incidents[0].Measured.Int64())

	// The scope is tripped now, and a record still counts.
	_, _, err = f.app.Record(f.ctx, request(pay, "tripped", 7))
	f.NoError(err)
	taken(30_007, 3_000)
	f.restart()
	_, _, err = f.app.CommitRisk(f.ctx, settlement("remote", 0))
	f.NoError(err)
	taken(33_007, 0)

	// A tighter version keeps all of it, and time returns all of it.
	v.Budgets[0].Capacity, v.Budgets[0].MaxBoundaryBurst = sdkmath.NewInt(9_000), sdkmath.NewInt(9_000)
	f.True(f.update(v).Active)
	taken(33_007, 0)
	f.restart()
	f.reconcile("books", 0)
	id := f.request(normal, "books")
	f.approve(id, rec1, rec2)
	f.advance(10)
	f.ErrorContains(f.finalize(id), "drained", "the records still count")
	f.advance(window - 10)
	f.NoError(f.finalize(id))
	f.Equal(int64(9_000), f.budget().Remaining.Int64())
	f.NoError(f.settle(f.app, request(pay, "after", 5_000), false))
}

// Records have no capacity that bounds their sum, and every state that they
// lead to can be exported and imported.
func TestRecordsAddUpBeyondTheGreatestAmount(t *testing.T) {
	f := newFixture(t)
	v := vaultVersion()
	v.Triggers = []types.Trigger{budgetTrigger(8_000, 0)}
	f.register(v)
	most := sdkmath.NewIntFromUint64(1 << 63).MulRaw(1 << 62).MulRaw(8)
	req := request(pay, "", 1)
	for i := range int64(5) {
		req.Operation, req.Amounts = strconv.FormatInt(i, 10), []types.Amount{{Measure: usd, Amount: most}}
		_, _, err := f.app.Record(f.ctx, req)
		f.NoError(err)
	}
	f.Equal(most.MulRaw(5), f.budget().Used)
	f.restart()
	f.advance(1)
	f.Equal(most.MulRaw(5), f.incidents()[0].Measured)
	f.restart()
}

func TestRecordIsForTheHandlerOnly(t *testing.T) {
	f := newFixture(t)
	op, _, err := f.app.Record(f.ctx, request(pay, "x", 1))
	f.NoError(err)
	f.Empty(op.Operation, "nobody registered the scope")
	f.register(vaultVersion())
	_, _, err = f.k.For("other", 1).Record(f.ctx, request(pay, "x", 1))
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	_, _, err = f.app.Record(f.ctx, request("vault.unknown", "x", 1))
	f.ErrorIs(err, pledgeway.ErrNotAllowed)
	req := request(pay, "x", 1)
	req.Amounts[0].Measure = "uother"
	_, _, err = f.app.Record(f.ctx, req)
	f.ErrorIs(err, pledgeway.ErrNotAllowed)
	f.True(f.budget().Used.IsZero())
}
