package keeper_test

import (
	"fmt"
	"testing"

	sdkmath "cosmossdk.io/math"

	"github.com/terra-money/core/v2/x/operationalrisk/keeper"
	"github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// operational-risk:m-01
func TestSharedRollingBudget(t *testing.T) {
	f := newFixture(t)
	f.register(vaultVersion())
	f.NoError(f.settle(f.app, request(pay, "first", 6_000), false))
	f.held(f.settle(f.app, request(pay, "second", 5_000), false), "risk_capacity:outflow")

	// A handler that fails takes its charge along.
	f.ErrorIs(f.settle(f.app, request(pay, "failed", 4_000), true), errHandler)
	f.Equal(int64(4_000), f.budget().Remaining.Int64())

	// Splitting over accounts, actions and blocks finds no more than 4,000.
	settled := int64(0)
	for i := range 12 {
		name := []string{pay, draw}[i%2]
		if f.settle(f.app, request(name, fmt.Sprintf("account-%d", i%10)+fmt.Sprint(i), 500), false) == nil {
			settled += 500
		}
		f.advance(1)
	}
	f.Equal(int64(4_000), settled)
	f.Equal(int64(10_000), f.total(f.ctx).Int64())

	// Only the registered handler can take capacity.
	for _, signer := range []string{stranger, owner, guardian, poolAddr} {
		_, err := f.msg.AuthorizeAndConsume(f.ctx, &types.MsgAuthorizeAndConsume{Handler: signer, Request: request(pay, "theft", 1)})
		f.ErrorIs(err, pledgeway.ErrUnauthorized)
		_, err = f.msg.ReserveRisk(f.ctx, &types.MsgReserveRisk{Handler: signer, Request: async("theft", "leg", 1)})
		f.ErrorIs(err, pledgeway.ErrUnauthorized)
	}
	f.ErrorIs(f.settle(f.k.For("obligations", 1), request(pay, "theft", 1), false), pledgeway.ErrUnauthorized)
	f.ErrorIs(f.settle(f.appV2, request(pay, "theft", 1), false), pledgeway.ErrUnauthorized)
}

// operational-risk:m-02, trips
func TestTripsMoveNoFundsAndOnlyRestrict(t *testing.T) {
	f := newFixture(t)
	v := watched()
	v.Triggers = append(v.Triggers, types.Trigger{
		Id: "drained", Kind: types.TriggerKind_TRIGGER_KIND_BUDGET, Budget: outflow,
		Bound: sdkmath.NewInt(8_000), ClearBound: sdkmath.NewInt(1_000), TargetState: restricted,
	})
	f.register(v)
	f.observe(observation(gap, 1, f.now(), 0))

	// A trigger that is not reached trips nothing, whoever asks.
	_, err := f.trip(stranger, gapTrip, 0)
	f.ErrorIs(err, pledgeway.ErrState)
	_, err = f.trip(producer, "", exitOnly)
	f.ErrorIs(err, pledgeway.ErrUnauthorized)

	// A keeper records the trip of a budget that reached its boundary.
	f.NoError(f.settle(f.app, request(pay, "big", 8_000), false))
	before := f.total(f.ctx)
	res, err := f.trip(stranger, "drained", restricted)
	f.NoError(err)
	f.True(res.Recorded)
	again, err := f.trip(stranger, "drained", 0)
	f.NoError(err)
	f.False(again.Recorded)
	f.Equal(res.Incident, again.Incident)
	f.Equal(1, f.events("ScopeTripped"))
	i, err := f.qry.Incident(f.ctx, &types.QueryIncidentRequest{Id: res.Incident})
	f.NoError(err)
	f.Equal(stranger, i.Incident.Initiator)
	f.Equal(int64(8_000), i.Incident.Measured.Int64())
	f.Equal(normal, i.Incident.PriorState)

	// The guardian goes further, and neither can go back.
	f.guard(exitOnly)
	_, err = f.trip(guardian, "", restricted)
	f.ErrorIs(err, pledgeway.ErrState)
	_, err = f.trip(guardian, "", normal)
	f.Error(err)
	for _, who := range []string{guardian, stranger, producer} {
		_, err = f.tryRequest(who, normal, "snapshot")
		f.ErrorIs(err, pledgeway.ErrUnauthorized)
	}
	_, own := f.state(vault)
	f.Equal(exitOnly, own)
	f.Equal(before, f.total(f.ctx))
}

func TestRegistrationRefusesBadMappings(t *testing.T) {
	f := newFixture(t)
	for name, change := range map[string]func(*types.ScopeVersion){
		"exit_only permits what restricted blocks": func(v *types.ScopeVersion) {
			v.Actions[2].Permitted = []types.State{normal, exitOnly}
		},
		"no inbound actions":         func(v *types.ScopeVersion) { v.Actions = v.Actions[:3] },
		"inbound stopped in a halt":  func(v *types.ScopeVersion) { v.Actions[3] = action(types.ActionReceive, exitOnly) },
		"inbound has a budget":       func(v *types.ScopeVersion) { v.Actions[3].Budgets = []string{outflow} },
		"zero delay":                 func(v *types.ScopeVersion) { v.Recovery.DelayBlocks = 0 },
		"expiry before the delay":    func(v *types.ScopeVersion) { v.Recovery.ExpiryBlocks = 10 },
		"requester approves":         func(v *types.ScopeVersion) { v.Recovery.Authority[0] = requester },
		"owner approves":             func(v *types.ScopeVersion) { v.Recovery.Authority[0] = owner },
		"guardian approves":          func(v *types.ScopeVersion) { v.Recovery.Authority[0] = guardian },
		"threshold out of reach":     func(v *types.ScopeVersion) { v.Recovery.Threshold = 3 },
		"unknown budget":             func(v *types.ScopeVersion) { v.Actions[0].Budgets = []string{"other"} },
		"rolling burst not accepted": func(v *types.ScopeVersion) { v.Budgets[0].MaxBoundaryBurst = sdkmath.NewInt(9_999) },
		"fixed window called safe": func(v *types.ScopeVersion) {
			v.Budgets[0].Algorithm, v.Budgets[0].BucketWidth = types.WindowAlgorithm_WINDOW_ALGORITHM_FIXED, 20
		},
		"halt without a reason":     func(v *types.ScopeVersion) { v.Triggers[0].TargetState = halted },
		"trigger on a silent feed":  func(v *types.ScopeVersion) { v.Signals[0].StaleState = normal },
		"clears where it trips":     func(v *types.ScopeVersion) { v.Triggers[0].ClearBound = v.Triggers[0].Bound },
		"ordinary account handles":  func(v *types.ScopeVersion) { v.Handler = types.Handler{Address: stranger, Code: "wasm/7"} },
		"contract runs other code":  func(v *types.ScopeVersion) { v.Handler = types.Handler{Address: poolAddr, Code: "wasm/8"} },
		"module runs other version": func(v *types.ScopeVersion) { v.Handler = keeper.NativeHandler(module, 3) },
		"its own parent":            func(v *types.ScopeVersion) { v.Parent = vault },
		"unknown parent":            func(v *types.ScopeVersion) { v.Parent = "service/acme/none" },
		"unknown type":              func(v *types.ScopeVersion) { v.Scope = "bridge/acme/main" },
		"unknown event version":     func(v *types.ScopeVersion) { v.EventVersion = 2 },
	} {
		v := watched()
		change(&v)
		ctx := f.ctx
		f.ctx, _ = f.ctx.CacheContext()
		f.Error(f.tryRegister(v), name)
		f.ctx = ctx
	}
	_, err := f.msg.RegisterScope(f.ctx, &types.MsgRegisterScope{Owner: owner, NamespaceOwner: owner, Appointment: types.Appointment_APPOINTMENT_NAMESPACE, Version: watched()})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	f.register(watched())
	f.ErrorIs(f.tryRegister(watched()), pledgeway.ErrConflict)
}

// operational-risk:m-02, signals
func TestSignalOrderAndConflicts(t *testing.T) {
	f := newFixture(t)
	f.register(watched())
	old, current := observation(gap, 5, f.now()-60, 0), observation(gap, 6, f.now(), 3)
	f.Equal(types.SignalOutcome_SIGNAL_OUTCOME_ACCEPTED, f.observe(old).Outcome)
	f.Equal(types.SignalOutcome_SIGNAL_OUTCOME_ACCEPTED, f.observe(current).Outcome)
	f.Equal(types.SignalOutcome_SIGNAL_OUTCOME_REPLAYED, f.observe(old).Outcome)

	for name, o := range map[string]types.Observation{
		"older":           observation(gap, 4, f.now(), 500),
		"rewritten":       observation(gap, 5, f.now(), 500),
		"from the future": observation(gap, 7, f.now()+31, 500),
	} {
		_, err := f.submit(vault, o)
		f.Error(err, name)
	}
	_, err := f.msg.SubmitSignal(f.ctx, &types.MsgSubmitSignal{Producer: stranger, Scope: vault, Observation: observation(gap, 7, f.now(), 0)})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	r, err := f.qry.Signal(f.ctx, &types.QuerySignalRequest{Scope: vault, Signal: gap})
	f.NoError(err)
	f.Equal(uint64(6), r.Record.Observation.Revision)
	f.True(r.Fresh)
	state, _ := f.state(vault)
	f.Equal(normal, state)

	// Either order of two conflicting observations ends the same way, also
	// when only one of them reaches the trigger.
	for _, pair := range [][2]int64{{0, 3}, {0, 500}, {200, 500}} {
		var states []types.State
		var digests [][][]byte
		for _, order := range [][2]int64{pair, {pair[1], pair[0]}} {
			f := newFixture(t)
			f.register(watched())
			f.observe(observation(gap, 1, f.now(), order[0]))
			res := f.observe(observation(gap, 1, f.now(), order[1]))
			f.Equal(types.SignalOutcome_SIGNAL_OUTCOME_CONFLICT, res.Outcome)
			f.Equal(1, f.events("SignalConflictRecorded"))
			f.held(f.settle(f.app, request(pay, "x", 1), false), f.codes(pay)...)

			incidents := f.incidents()
			for _, v := range order {
				f.Equal(types.SignalOutcome_SIGNAL_OUTCOME_REPLAYED, f.observe(observation(gap, 1, f.now(), v)).Outcome)
			}
			f.Len(f.incidents(), len(incidents))
			r, err := f.qry.Signal(f.ctx, &types.QuerySignalRequest{Scope: vault, Signal: gap})
			f.NoError(err)
			f.False(r.Fresh)
			digests = append(digests, r.Record.Digests)
			state, _ := f.state(vault)
			states = append(states, state)
		}
		f.Equal(states[0], states[1], pair)
		f.Equal(digests[0], digests[1], pair)
	}
}

func (f *fixture) incidents() []types.Incident {
	f.t.Helper()
	r, err := f.qry.Incidents(f.ctx, &types.QueryIncidentsRequest{Scope: vault})
	f.NoError(err)
	return r.Incidents
}

// codes are the reasons a query gives for the vault now.
func (f *fixture) codes(name string) []string {
	f.t.Helper()
	r, err := f.qry.Decision(f.ctx, &types.QueryDecisionRequest{Request: request(name, "question", 1)})
	f.NoError(err)
	var codes []string
	for _, reason := range r.Decision.Reasons {
		codes = append(codes, reason.Code+":"+reason.Subject)
	}
	return codes
}

// operational-risk:m-03
func TestIndependentRecoverySurvivesRestart(t *testing.T) {
	f := newFixture(t)
	f.register(watched())
	f.observe(observation(gap, 1, f.now(), 250))
	f.Equal(1, f.events("ScopeTripped"))
	f.held(f.settle(f.app, request(pay, "blocked", 1), false), "risk_tripped:gap_open")
	f.NoError(f.settle(f.app, types.Request{Scope: vault, Action: safe, Operation: "claim"}, false))
	f.NoError(f.settle(f.app, types.Request{Scope: vault, Action: types.ActionReceive, Operation: "in"}, false))
	f.NoError(f.settle(f.app, types.Request{Scope: vault, Action: types.ActionRecord, Operation: "in"}, false))

	_, err := f.tryRequest(requester, normal, "books")
	f.ErrorIs(err, pledgeway.ErrState, "not reconciled")
	f.advance(20)
	f.reconcile("books", 0)
	for _, who := range []string{owner, guardian, rec1, stranger} {
		_, err = f.tryRequest(who, normal, "books")
		f.ErrorIs(err, pledgeway.ErrUnauthorized)
	}
	_, err = f.tryRequest(requester, normal, "other books")
	f.ErrorIs(err, pledgeway.ErrState)
	f.restart()

	// The trip is older than the delay. The delay still runs from the request.
	id := f.request(normal, "books")
	f.Equal(1, f.events("RecoveryRequested"))
	_, err = f.tryRequest(requester, normal, "books")
	f.ErrorIs(err, pledgeway.ErrState)
	_, err = f.msg.ApproveRecovery(f.ctx, &types.MsgApproveRecovery{Signer: requester, RecoveryId: id, TargetState: normal, ScopeVersion: 1})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	f.approve(id, rec1, rec2)
	f.Equal(2, f.events("RecoveryApproved"))
	f.ErrorIs(f.finalize(id), pledgeway.ErrState)

	// The guardian still has the whole delay to cancel.
	f.advance(9)
	f.ErrorIs(f.finalize(id), pledgeway.ErrState)
	_, err = f.msg.CancelRecovery(f.ctx, &types.MsgCancelRecovery{Signer: stranger, RecoveryId: id})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	_, err = f.msg.CancelRecovery(f.ctx, &types.MsgCancelRecovery{Signer: guardian, RecoveryId: id, Reason: "too early"})
	f.NoError(err)
	f.Equal(1, f.events("RecoveryCancelled"))
	_, own := f.state(vault)
	f.Equal(exitOnly, own)

	// The next request lapses at its expiry.
	id = f.request(normal, "books")
	f.advance(29)
	f.Equal(id, f.scope().PendingRecovery)
	f.advance(1)
	f.Equal(1, f.events("RecoveryLapsed"))
	f.Zero(f.scope().PendingRecovery)
	_, own = f.state(vault)
	f.Equal(exitOnly, own)

	// Neither stale evidence nor fresh evidence between the bounds clears it.
	id = f.request(normal, "books")
	f.approve(id, rec1)
	f.advance(10)
	f.ErrorIs(f.finalize(id), pledgeway.ErrUnauthorized, "one of two approvals")
	f.approve(id, rec2)
	f.advance(60 - 10) // expired in the meantime
	id = f.request(normal, "books")
	f.approve(id, rec1, rec2)
	f.advance(10)
	f.held(f.finalize(id), "risk_signal_stale:gap")
	f.observe(observation(gap, 2, f.now(), 50))
	f.held(f.finalize(id), "risk_tripped:gap_open")

	// A new code version makes the approvals obsolete.
	next := watched()
	next.Handler = keeper.NativeHandler(module, 2)
	f.True(f.update(next).Active)
	f.observe(observation(gap, 3, f.now(), 10))
	f.ErrorIs(f.finalize(id), pledgeway.ErrUnauthorized)
	_, err = f.msg.ApproveRecovery(f.ctx, &types.MsgApproveRecovery{Signer: rec1, RecoveryId: id, TargetState: normal, ScopeVersion: 1})
	f.ErrorIs(err, pledgeway.ErrConflict)
	f.approve(id, rec1, rec2)
	f.restart()
	f.NoError(f.finalize(id))
	f.Equal(1, f.events("ScopeRecovered"))
	f.ErrorIs(f.finalize(id), pledgeway.ErrState)
	state, own := f.state(vault)
	f.Equal(normal, state)
	f.Equal(normal, own)
	incidents := f.incidents()
	f.Len(incidents, 1)
	f.Equal(id, incidents[0].Recovery)
	f.Equal(int64(250), incidents[0].Evidence[0].Value.Int64())
	f.NoError(f.settle(f.appV2, request(pay, "after", 1), false))
}

func (f *fixture) scope() types.Scope {
	f.t.Helper()
	r, err := f.qry.Scope(f.ctx, &types.QueryScopeRequest{Scope: vault})
	f.NoError(err)
	return r.Scope
}

// operational-risk:m-04
func TestReservationEndsOnce(t *testing.T) {
	f := newFixture(t)
	f.register(vaultVersion())
	for i, op := range []string{"complete", "timeout", "refund"} {
		_, replayed, err := f.app.ReserveRisk(f.ctx, async(op, fmt.Sprintf("channel-0/%d", i), 3_000))
		f.NoError(err)
		f.False(replayed)
	}
	f.Equal(3, f.events("RiskReserved"))
	f.restart()

	// The window passes, and unknown outcomes keep their capacity.
	f.advance(100)
	f.Equal(int64(1_000), f.budget().Remaining.Int64())
	f.Equal("complete", f.budget().OldestReservation.Operation)
	op, replayed, err := f.app.ReserveRisk(f.ctx, async("complete", "channel-0/0", 3_000))
	f.NoError(err)
	f.True(replayed)
	f.Equal(types.OperationState_OPERATION_STATE_RESERVED, op.State)
	_, _, err = f.app.ReserveRisk(f.ctx, async("complete", "channel-0/0", 2_000))
	f.ErrorIs(err, pledgeway.ErrConflict)
	f.True(pledgeway.IsTerminal(err))
	_, _, err = f.app.ReserveRisk(f.ctx, async("fresh", "channel-0/0", 500))
	f.ErrorIs(err, pledgeway.ErrConflict)

	// A trip does not stop the outcomes.
	f.guard(halted)
	wrong := settlement("complete", 0)
	wrong.EvidenceRule = "ack.v2"
	_, _, err = f.app.CommitRisk(f.ctx, wrong)
	f.ErrorIs(err, pledgeway.ErrNotAllowed)
	_, err = f.msg.CommitRisk(f.ctx, &types.MsgCommitRisk{Handler: stranger, Settlement: settlement("complete", 0)})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	for range 2 {
		_, _, err = f.app.CommitRisk(f.ctx, settlement("complete", 0))
		f.NoError(err)
		_, _, err = f.app.ReleaseRisk(f.ctx, settlement("timeout", types.ReleaseCause_RELEASE_CAUSE_FAILED))
		f.NoError(err)
		_, _, err = f.app.ReleaseRisk(f.ctx, settlement("refund", types.ReleaseCause_RELEASE_CAUSE_REFUNDED))
		f.NoError(err)
	}
	f.Equal(1, f.events("RiskCommitted"))
	f.Equal(2, f.events("RiskReleased"))
	_, _, err = f.app.ReleaseRisk(f.ctx, settlement("complete", types.ReleaseCause_RELEASE_CAUSE_REFUNDED))
	f.ErrorIs(err, pledgeway.ErrConflict)
	_, _, err = f.app.CommitRisk(f.ctx, settlement("refund", 0))
	f.ErrorIs(err, pledgeway.ErrConflict)
	b := f.budget()
	f.Equal(int64(7_000), b.Remaining.Int64())
	f.True(b.Reserved.IsZero())
	f.Nil(b.OldestReservation)
	f.Zero(f.scope().OpenReservations)

	// The retry of a released one says so and holds nothing again.
	op, replayed, err = f.app.ReserveRisk(f.ctx, async("refund", "channel-0/2", 3_000))
	f.NoError(err)
	f.True(replayed)
	f.Equal(types.OperationState_OPERATION_STATE_RELEASED, op.State)
	f.Equal(int64(7_000), f.budget().Remaining.Int64())
}

// operational-risk:m-05
func TestHierarchyAndSourceOutage(t *testing.T) {
	const top, child, apart = "service/acme/platform", "pool/acme/child", "market/other/apart"
	f := newFixture(t)
	pool := func(scope, parent string) types.ScopeVersion {
		v := vaultVersion()
		v.Scope, v.Parent, v.Handler = scope, parent, types.Handler{Address: poolAddr, Code: "wasm/7"}
		v.Signals = []types.Signal{signal("price", restricted), signal("depth", normal)}
		return v
	}
	f.register(pool(top, ""))
	f.register(pool(child, top))
	f.register(pool(apart, ""))
	consume := func(scope string) error {
		ctx, _ := f.ctx.CacheContext()
		r := request(pay, "op", 1)
		r.Scope = scope
		_, err := f.msg.AuthorizeAndConsume(ctx, &types.MsgAuthorizeAndConsume{Handler: poolAddr, Request: r})
		return err
	}
	fresh := func(revision uint64) {
		for _, s := range []string{top, child, apart} {
			_, err := f.submit(s, observation("price", revision, f.now(), 1))
			f.NoError(err)
		}
	}
	f.held(consume(child), "risk_signal_missing:price")
	fresh(1)
	f.NoError(consume(child))

	_, err := f.msg.Trip(f.ctx, &types.MsgTrip{Signer: guardian, Scope: top, TargetState: exitOnly})
	f.NoError(err)
	f.held(consume(child), "risk_tripped:guardian")
	f.NoError(consume(apart))
	effective, own := f.state(child)
	f.Equal(exitOnly, effective)
	f.Equal(normal, own)

	// One producer stops. Its scope follows the stale rule and blocks go on.
	f.advance(99)
	_, err = f.submit(apart, observation("price", 2, f.now(), 1))
	f.NoError(err)
	f.advance(1)
	r, err := f.qry.EffectiveState(f.ctx, &types.QueryEffectiveStateRequest{Scope: child})
	f.NoError(err)
	f.Len(r.Reasons, 3, "its own price, the parent's price and the parent's trip")
	f.NoError(consume(apart))

	v := pool(top, child)
	_, err = f.msg.UpdateScopeVersion(f.ctx, &types.MsgUpdateScopeVersion{Owner: owner, NamespaceOwner: nsOwner, Version: v})
	f.ErrorContains(err, "above itself")
	_, err = f.msg.AuthorizeAndConsume(f.ctx, &types.MsgAuthorizeAndConsume{Handler: stranger, Request: types.Request{Scope: apart, Action: pay, Operation: "x"}})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)

	// The chain of scopes has a limit.
	parent := child
	for i := range 2 {
		id := fmt.Sprintf("pool/acme/deep-%d", i)
		f.register(pool(id, parent))
		parent = id
	}
	f.ErrorIs(f.tryRegister(pool("pool/acme/too-deep", parent)), pledgeway.ErrLimit)
}

// operational-risk:m-06
func TestUpgradeKeepsEveryControl(t *testing.T) {
	f := newFixture(t)
	f.register(watched())
	f.observe(observation(gap, 1, f.now(), 0))
	settled, _, err := f.app.AuthorizeAndConsume(f.ctx, request(pay, "settled", 2_000))
	f.NoError(err)
	_, _, err = f.app.ReserveRisk(f.ctx, async("remote", "channel-0/1", 3_000))
	f.NoError(err)
	f.observe(observation(gap, 2, f.now(), 100))
	f.advance(1)
	f.reconcile("books", 1)
	id := f.request(normal, "books")

	// The payment is renamed and keeps its records. The cap goes down.
	next := watched()
	next.Handler = keeper.NativeHandler(module, 2)
	next.Actions[0].Name, next.Actions[0].Canonical = "collateral.consume.v2", pay
	next.Budgets[0] = rolling(outflow, usd, 9_000, 20, 5)

	// A migration that fails changes nothing.
	before, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	broken := next
	broken.Parent = "service/acme/none"
	_, err = f.msg.UpdateScopeVersion(f.ctx, &types.MsgUpdateScopeVersion{Owner: owner, NamespaceOwner: nsOwner, Version: broken})
	f.Error(err)
	after, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	f.Equal(before, after)

	// The new version waits for the height of the binary that has it.
	next.EffectiveHeight = f.ctx.BlockHeight() + 3
	f.False(f.update(next).Active)
	f.advance(2)
	_, _, err = f.app.AuthorizeAndConsume(f.ctx, request(pay, "settled", 2_000))
	f.NoError(err)
	f.advance(1)
	f.Equal(1, f.events("ScopeVersionUpdated"))
	f.restart()

	s := f.scope()
	f.Equal(uint64(2), s.Version)
	f.Equal(exitOnly, s.State)
	f.Equal(id, s.PendingRecovery)
	f.Len(f.incidents(), 1)
	b := f.budget()
	f.Equal([]int64{2_000, 3_000, 4_000}, []int64{b.Used.Int64(), b.Reserved.Int64(), b.Remaining.Int64()})

	retry := request("collateral.consume.v2", "settled", 2_000)
	receipt, replayed, err := f.appV2.AuthorizeAndConsume(f.ctx, retry)
	f.NoError(err)
	f.True(replayed)
	f.Equal(settled, receipt)
	f.Zero(f.events("RiskBudgetConsumed"))
	_, _, err = f.app.AuthorizeAndConsume(f.ctx, retry)
	f.ErrorIs(err, pledgeway.ErrUnauthorized)

	again := async("again", "channel-0/1", 3_000)
	again.Action = "collateral.consume.v2"
	_, _, err = f.appV2.ReserveRisk(f.ctx, again)
	f.ErrorIs(err, pledgeway.ErrConflict)
	_, _, err = f.app.CommitRisk(f.ctx, settlement("remote", 0))
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	done := settlement("remote", 0)
	done.Action = "collateral.consume.v2"
	for _, first := range []bool{true, false} {
		_, replayed, err = f.appV2.CommitRisk(f.ctx, done)
		f.NoError(err)
		f.Equal(!first, replayed)
	}
	f.Equal(int64(4_000), f.budget().Remaining.Int64())
}

// operational-risk:m-07
func TestVersionCannotLoosenWithoutRecovery(t *testing.T) {
	f := newFixture(t)
	f.register(vaultVersion())
	f.guard(restricted)

	permits := vaultVersion()
	permits.Actions[0] = action(pay, restricted, outflow)
	raises := vaultVersion()
	raises.Budgets[0] = rolling(outflow, usd, 100_000, 20, 5)
	for _, v := range []types.ScopeVersion{permits, raises} {
		res := f.update(v)
		f.False(res.Active)
		f.NotEmpty(res.Loosens)
		p, err := f.qry.PendingScopeVersion(f.ctx, &types.QueryPendingScopeVersionRequest{Scope: vault})
		f.NoError(err)
		f.Equal(res.Commitment, p.Pending.Commitment)
		f.approveVersion(vault, res.Commitment, rec1, rec2)
		f.advance(15)
		f.held(f.settle(f.app, request(pay, "x", 1), false), "risk_tripped:guardian")
		f.Equal(int64(10_000), f.budget().Remaining.Int64())
		_, err = f.msg.CancelScopeVersion(f.ctx, &types.MsgCancelScopeVersion{Signer: guardian, Scope: vault, Commitment: res.Commitment})
		f.NoError(err)
		f.Equal(1, f.events("ScopeVersionCancelled"))
	}

	tighter := vaultVersion()
	tighter.Budgets[0] = rolling(outflow, usd, 5_000, 20, 5)
	f.True(f.update(tighter).Active)
	f.Equal(int64(5_000), f.budget().Remaining.Int64())

	res := f.update(raises)
	for _, who := range []string{owner, guardian, requester, gov, stranger} {
		_, err := f.msg.ApproveScopeVersion(f.ctx, &types.MsgApproveScopeVersion{Signer: who, Scope: vault, Commitment: res.Commitment})
		f.ErrorIs(err, pledgeway.ErrUnauthorized)
	}
	f.approveVersion(vault, res.Commitment, rec1, rec2)
	f.reconcile("books", 0)
	id := f.request(normal, "books")
	f.approve(id, rec1, rec2)
	f.advance(10)
	f.Equal(uint64(2), f.scope().Version)
	f.NoError(f.finalize(id))
	f.advance(1)
	f.Equal(1, f.events("ScopeVersionUpdated"))
	f.Equal(uint64(3), f.scope().Version)
	f.Equal(int64(100_000), f.budget().Remaining.Int64())
	f.advance(20)
	f.Equal(uint64(3), f.scope().Version)

	// In a normal scope the delay alone holds a loosening back.
	more := vaultVersion()
	more.Budgets[0] = rolling(outflow, usd, 200_000, 20, 5)
	res = f.update(more)
	f.approveVersion(vault, res.Commitment, rec1, rec2)
	f.advance(9)
	f.Equal(uint64(3), f.scope().Version)
	f.advance(1)
	f.Equal(uint64(4), f.scope().Version)

	// New roles need the appointment process besides the authority.
	roles := more
	roles.Recovery.Guardian = stranger
	_, err := f.msg.UpdateScopeVersion(f.ctx, &types.MsgUpdateScopeVersion{Owner: owner, NamespaceOwner: owner, Version: roles})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	res = f.update(roles)
	f.approveVersion(vault, res.Commitment, rec1, rec2)
	f.advance(15)
	f.Equal(uint64(4), f.scope().Version)
	f.approveVersion(vault, res.Commitment, gov)
	f.advance(1)
	f.Equal(uint64(5), f.scope().Version)
}
