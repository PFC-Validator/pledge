package pledgeway_test

import (
	"fmt"
	"math/rand"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	risk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// Every way out of a tripped vault is shut, and every way in stays open,
// before and after a restart.
func TestC_TrippedVaultHasNoWayOut(t *testing.T) {
	var mandate string
	var direct, queued, delegated, late *R1
	cEach(t, func(t *testing.T) *R1 {
		r := cVault(NewR1(New(t)), 50_000)
		cRegister(r.Chain, cScope(r.Chain, 1_000_000))
		mandate = cGrant(r.Chain, cTerms(r.Chain, "one", 5_000, 50_000, "supplier"))
		direct, queued = cReserved(r, "T1", "supplier", 1_000), cReserved(r, "T2", "supplier", 1_000)
		delegated, late = cReserved(r, "T3", "supplier", 1_000), cReserved(r, "T4", "supplier", 1_000)
		bSubmit(direct, "T1")
		bSubmit(queued, "T2")
		bEnqueue(queued, "pay-T2", "f")
		cOpen(delegated, mandate, "T3")
		r.NextBlock(1)
		r.Fails(&risk.MsgTrip{Signer: r.Actor("mallory").String(), Scope: cRisk, TargetState: risk.State_STATE_HALTED, Reason: "x"}, nil)
		r.OK(cTrip(r.Chain, risk.State_STATE_RESTRICTED))
		return r
	}, func(t *testing.T, r *R1) {
		c := r.Chain
		direct, queued, delegated, late = direct.With(c), queued.With(c), delegated.With(c), late.With(c)
		before := bSnap(c)
		held := func() {
			t.Helper()
			cRefused(c, cFillMsg(direct, "f"), pledgeway.ErrHeld)
			cRefused(c, cFillMsg(delegated, "f"), pledgeway.ErrHeld)
			cRefused(c, cWithdraw(c, "w", 1), pledgeway.ErrHeld)
			require.Contains(t, bPending(queued, "pay-T2"), "risk_tripped")
			bUnmoved(c, before)
		}
		held()
		require.Equal(t, risk.State_STATE_RESTRICTED, cState(c))

		// Neither the owner's rules, governance's word nor an attempted milder
		// trip changes anything.
		_, _ = c.Tx(cTrip(c, risk.State_STATE_NORMAL))
		c.OK(cTrip(c, risk.State_STATE_HALTED))
		_, _ = c.Tx(cTrip(c, risk.State_STATE_RESTRICTED))
		require.Equal(t, risk.State_STATE_HALTED, cState(c))
		held()

		// Money in.
		c.OK(bDepositMsg(c, "funder", "in", r.Vault, 5))
		before = bSnap(c)

		// The reservations stay the suppliers' through all of it.
		bSubmit(late, "T4")
		cRefused(c, cFillMsg(late, "f"), pledgeway.ErrHeld)

		done := cRecovery(c, "all clear")
		cRefused(c, done, pledgeway.ErrState, "before the delay")
		held()
		c.NextBlock(5)
		held()
		c.OK(done)
		require.Equal(t, risk.State_STATE_NORMAL, cState(c))
		cRefused(c, done, nil, "twice")
		for _, n := range []*R1{direct, delegated, late} {
			c.OK(cFillMsg(n, "f"))
		}
		require.Equal(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, c.executed(r, "pay-T2").State)
		require.EqualValues(t, 4_000, c.Balance(c.Actor("supplier"), Denom))
	})
}

func (c *Chain) executed(r *R1, id string) topics.Command { return r.With(c).Execute(id) }

// A recovery needs each of its parts, and a new trip or a new version undoes
// the approvals that came before it.
func TestC_RecoveryCannotBeShortened(t *testing.T) {
	setup := func(t *testing.T) *R1 {
		r := cVault(NewR1(New(t)), 50_000)
		cRegister(r.Chain, cScope(r.Chain, 1_000_000))
		r.OK(cTrip(r.Chain, risk.State_STATE_EXIT_ONLY))
		r.NextBlock(1)
		return r
	}
	books := pledgeway.Hash([]byte("books"))
	reconcile := func(c *Chain, height int64) *risk.MsgReconcile {
		return &risk.MsgReconcile{Reconciler: c.Actor("buyer").String(), Scope: cRisk, Commitment: books, SnapshotHeight: height}
	}
	request := func(c *Chain) *risk.MsgRequestRecovery {
		return &risk.MsgRequestRecovery{Requester: c.Actor("servicer").String(), Scope: cRisk, TargetState: risk.State_STATE_NORMAL, Snapshot: books, Reason: "x"}
	}
	approve := func(c *Chain, who string, id uint64) *risk.MsgApproveRecovery {
		return &risk.MsgApproveRecovery{Signer: c.Actor(who).String(), RecoveryId: id, TargetState: risk.State_STATE_NORMAL, ScopeVersion: 1}
	}
	r := setup(t)
	c := r.Chain
	cRefused(c, request(c), nil, "nothing is reconciled")
	cRefused(c, reconcile(c, c.Height()-2), nil, "a snapshot from before the trip")
	cRefused(c, reconcile(c, c.Height()+1), nil, "a snapshot from the future")
	c.OK(reconcile(c, c.Height()))
	id := Must[risk.MsgRequestRecoveryResponse](c, request(c)).RecoveryId
	cRefused(c, request(c), nil, "a second request")
	for _, who := range []string{"servicer", "guardian", "funder", "buyer", "mallory"} {
		cRefused(c, approve(c, who, id), pledgeway.ErrUnauthorized, who)
	}
	c.OK(approve(c, "recovery1", id))
	c.OK(approve(c, "recovery1", id))
	finalize := &risk.MsgFinalizeRecovery{Signer: c.Actor("funder").String(), RecoveryId: id}
	c.Fork(t, "one member twice", func(t *testing.T, c *Chain) {
		c.NextBlock(5)
		cRefused(c, finalize, pledgeway.ErrUnauthorized)
	})
	c.OK(approve(c, "recovery2", id))
	c.Fork(t, "a new trip", func(t *testing.T, c *Chain) {
		c.NextBlock(4)
		c.OK(cTrip(c, risk.State_STATE_HALTED))
		c.NextBlock(2)
		cRefused(c, finalize, nil)
		c.Fails(cWithdraw(c, "w", 1), pledgeway.ErrHeld)
	})
	c.Fork(t, "a new version", func(t *testing.T, c *Chain) {
		v := cVersion(c)
		v.Budgets[0].Capacity = cInt(999_999)
		require.True(t, cUpdated(c, v).Active)
		c.NextBlock(5)
		cRefused(c, finalize, pledgeway.ErrUnauthorized)
	})
	c.Fork(t, "too late", func(t *testing.T, c *Chain) {
		c.NextBlock(60)
		cRefused(c, finalize, nil)
		c.Fails(cWithdraw(c, "w", 1), pledgeway.ErrHeld)
	})
	c.Fork(t, "a restart", func(t *testing.T, c *Chain) {
		cRestart(c)
		cRefused(c, finalize, pledgeway.ErrState)
		c.NextBlock(5)
		c.OK(finalize)
		c.OK(cWithdraw(c, "w", 1))
	})
}

// Two ways out share one budget, a failed payment returns its part, and no
// change of version gives more.
func TestC_RiskCapacityCannotBeMadeUp(t *testing.T) {
	r := cVault(NewR1(New(t)), 50_000)
	c := r.Chain
	cRegister(c, cScope(c, 10_000))
	n := cReserved(r, "C1", "supplier", 6_000)
	bSubmit(n, "C1")
	restore := c.FailTransfers(c.Actor("supplier"))
	cRefused(c, cFillMsg(n, "f"), nil, "a failed transfer")
	restore()
	c.OK(cFillMsg(n, "f"))
	cRefused(c, cWithdraw(c, "w1", 5_000), pledgeway.ErrHeld)
	c.OK(cWithdraw(c, "w2", 4_000))
	cRefused(c, cWithdraw(c, "w3", 1), pledgeway.ErrHeld)
	start := c.Height()

	for name, edit := range map[string]func(*risk.ScopeVersion){
		"a renamed budget": func(v *risk.ScopeVersion) {
			v.Budgets[0].Id = "fresh"
			v.Actions[0].Budgets, v.Actions[1].Budgets = []string{"fresh"}, []string{"fresh"}
		},
		"a group of its own": func(v *risk.ScopeVersion) {
			b := v.Budgets[0]
			b.Id = "own"
			v.Budgets = append(v.Budgets, b)
			v.Actions[1].Budgets = []string{"own"}
		},
		"more capacity": func(v *risk.ScopeVersion) {
			v.Budgets[0].Capacity, v.Budgets[0].MaxBoundaryBurst = cInt(20_000), cInt(20_000)
		},
		"a shorter window": func(v *risk.ScopeVersion) { v.Budgets[0].Window = 5 },
		"narrow buckets":   func(v *risk.ScopeVersion) { v.Budgets[0].BucketWidth = 1 },
		"seconds":          func(v *risk.ScopeVersion) { v.Budgets[0].Unit = risk.WindowUnit_WINDOW_UNIT_SECONDS },
		"a fixed window":   func(v *risk.ScopeVersion) { v.Budgets[0].Algorithm = risk.WindowAlgorithm_WINDOW_ALGORITHM_FIXED },
		"no budgets":       func(v *risk.ScopeVersion) { v.Actions[1].Budgets = nil },
		"another handler":  func(v *risk.ScopeVersion) { v.Handler.Address = c.Actor("mallory").String() },
		"a new verifier": func(v *risk.ScopeVersion) {
			v.Verifiers = append(v.Verifiers, risk.Handler{Address: c.Actor("mallory").String(), Code: v.Handler.Code})
		},
		"a weaker recovery": func(v *risk.ScopeVersion) { v.Recovery.Threshold = 1 },
		"another guardian":  func(v *risk.ScopeVersion) { v.Recovery.Guardian = c.Actor("funder").String() },
		"swapped names": func(v *risk.ScopeVersion) {
			v.Actions[1].Name, v.Actions[2].Name = v.Actions[2].Name, v.Actions[1].Name
		},
	} {
		c.Fork(t, name, func(t *testing.T, c *Chain) {
			v := cVersion(c)
			edit(&v)
			res, err := cUpdate(c, v)
			if err == nil {
				require.False(t, res.Active, "it took effect at once")
			}
			c.Fails(cWithdraw(c, "x", 1), pledgeway.ErrHeld)
			c.NextBlock(6)
			c.Fails(cWithdraw(c, "x", 1), pledgeway.ErrHeld)
		})
	}
	c.Fork(t, "a wider bucket and a longer window", func(t *testing.T, c *Chain) {
		v := cVersion(c)
		v.Budgets[0].Window, v.Budgets[0].BucketWidth = 40, 10
		require.True(t, cUpdated(c, v).Active)
		for c.Height() < start+39 {
			c.Fails(cWithdraw(c, "x", 1), pledgeway.ErrHeld)
			c.NextBlock(1)
		}
		c.NextBlock(20)
		c.OK(cWithdraw(c, "x", 10_000))
	})
	c.Fork(t, "a restart", func(t *testing.T, c *Chain) {
		cRestart(c)
		for c.Height() < start+19 {
			c.Fails(cWithdraw(c, "x", 1), pledgeway.ErrHeld)
			c.NextBlock(1)
		}
		c.NextBlock(6)
		c.OK(cWithdraw(c, "x", 10_000))
	})
}

// A looser version waits for the recovery authority, its delay and a scope
// that is not tripped, whatever the order of events.
func TestC_LooserVersionWaitsForTheTrip(t *testing.T) {
	r := cVault(NewR1(New(t)), 50_000)
	c := r.Chain
	cRegister(c, cScope(c, 10_000))
	v := cVersion(c)
	v.Actions[1].Permitted = []risk.State{risk.State_STATE_NORMAL, risk.State_STATE_RESTRICTED, risk.State_STATE_EXIT_ONLY}
	res := cUpdated(c, v)
	require.False(t, res.Active)
	approve := func(who string) *risk.MsgApproveScopeVersion {
		return &risk.MsgApproveScopeVersion{Signer: c.Actor(who).String(), Scope: cRisk, Commitment: res.Commitment}
	}
	cRefused(c, approve("funder"), pledgeway.ErrUnauthorized)
	cRefused(c, approve("guardian"), pledgeway.ErrUnauthorized)
	c.OK(approve("recovery1"))
	c.OK(approve("recovery2"))
	c.NextBlock(4)
	require.EqualValues(t, 2, cVersion(c).Version, "active before its delay")
	c.OK(cTrip(c, risk.State_STATE_RESTRICTED))
	cRestart(c)
	c.NextBlock(10)
	require.EqualValues(t, 2, cVersion(c).Version, "active in a tripped scope")
	c.Fails(cWithdraw(c, "w", 1), pledgeway.ErrHeld)
	done := cRecovery(c, "clear")
	c.NextBlock(5)
	c.OK(done)
	c.NextBlock(2)
	require.EqualValues(t, 3, cVersion(c).Version, "it takes effect once the scope is normal")
	c.OK(cTrip(c, risk.State_STATE_RESTRICTED))
	c.OK(cWithdraw(c, "w", 1))
}

// Reaching a budget trigger holds the vault at once, and a transaction that
// fails cannot hide a trip that others caused.
func TestC_BudgetTriggerHolds(t *testing.T) {
	r := cVault(NewR1(New(t)), 50_000)
	c := r.Chain
	v := cScope(c, 10_000)
	v.Triggers = []risk.Trigger{{Id: "drain", Kind: risk.TriggerKind_TRIGGER_KIND_BUDGET, Budget: "outflow", Bound: cInt(8_000), ClearBound: cInt(1_000), TargetState: risk.State_STATE_EXIT_ONLY}}
	cRegister(c, v)
	c.OK(cWithdraw(c, "w1", 7_999))
	c.OK(cWithdraw(c, "w2", 1))
	cRefused(c, cWithdraw(c, "w3", 1), pledgeway.ErrHeld, "in the block of the trip")
	cEachFork(t, c, func(t *testing.T, c *Chain) {
		// The window empties, and the trip stays.
		c.NextBlock(40)
		require.Equal(t, risk.State_STATE_EXIT_ONLY, cState(c))
		c.Fails(cWithdraw(c, "w3", 1), pledgeway.ErrHeld)
		done := cRecovery(c, "clear")
		c.NextBlock(5)
		c.OK(done)
		c.OK(cWithdraw(c, "w3", 7_999))
	})
}

// The guardian sees a second attack while a recovery from the first is on its
// way and trips again, for another reason. The answer is a success, so the
// vault must not open by itself afterwards.
func TestC_RepeatedTripStopsARecovery(t *testing.T) {
	c := cVault(NewR1(New(t)), 50_000).Chain
	cRegister(c, cScope(c, 1_000_000))
	c.OK(cTrip(c, risk.State_STATE_EXIT_ONLY))
	c.NextBlock(1)
	finalize := cRecovery(c, "books")
	c.NextBlock(4)
	again := cTrip(c, risk.State_STATE_EXIT_ONLY)
	again.Reason = "a second attack"
	c.OK(again)
	c.NextBlock(2)
	c.Fails(finalize, nil, "the recovery that the guardian tried to stop")
	c.Fails(cWithdraw(c, "w", 1), pledgeway.ErrHeld)
}

func cEachFork(t *testing.T, c *Chain, f func(t *testing.T, c *Chain)) {
	c.Fork(t, "running", f)
	c.Fork(t, "restarted", func(t *testing.T, c *Chain) { cRestart(c); f(t, c) })
}

func cRecovering(c *Chain) bool {
	c.t.Helper()
	res, err := risk.NewQueryClient(c.QueryHelper).EffectiveState(c.Ctx, &risk.QueryEffectiveStateRequest{Scope: cRisk})
	require.NoError(c.t, err)
	return res.RecoveryPending
}

// Every kind of repeated trip ends an open recovery for good: its approvals,
// its finalization and the snapshot it was based on. What is no trip does
// not, or anybody could keep a scope closed.
func TestC_AnyTripEndsARecovery(t *testing.T) {
	c := cVault(NewR1(New(t)), 50_000).Chain
	v := cScope(c, 10_000)
	all := []risk.State{risk.State_STATE_NORMAL, risk.State_STATE_RESTRICTED, risk.State_STATE_EXIT_ONLY, risk.State_STATE_HALTED}
	v.Actions[1].Permitted = all[:3] // withdrawals go on in exit_only and use up the budget
	v.Signals = []risk.Signal{{Name: "loss", SchemaVersion: 1, Unit: Denom, Producer: c.Actor("erp").String(), Source: "books", MaxAgeSeconds: 100_000, MaxFutureSkewSeconds: 30,
		StaleState: risk.State_STATE_RESTRICTED, ConflictState: risk.State_STATE_RESTRICTED, History: 8}}
	v.Triggers = []risk.Trigger{
		{Id: "drain", Kind: risk.TriggerKind_TRIGGER_KIND_BUDGET, Budget: "outflow", Bound: cInt(8_000), ClearBound: cInt(1_000), TargetState: all[2]},
		{Id: "loss", Kind: risk.TriggerKind_TRIGGER_KIND_ABOVE, Signal: "loss", Bound: cInt(100), ClearBound: cInt(10), TargetState: all[2]},
	}
	cRegister(c, v)
	revision := uint64(0)
	signal := func(c *Chain, value int64) *risk.MsgSubmitSignal {
		revision++
		return &risk.MsgSubmitSignal{Producer: c.Actor("erp").String(), Scope: cRisk, Observation: risk.Observation{
			Signal: "loss", SchemaVersion: 1, Unit: Denom, Revision: revision, Value: cInt(value), ObservedUnixTime: c.Unix(), Commitment: sum([]byte("books"))}}
	}
	reached := signal(c, 100)
	c.OK(reached)
	c.OK(cWithdraw(c, "first", 8_000))
	c.OK(cTrip(c, all[2]))
	c.NextBlock(30) // the window is empty again
	low := signal(c, 0)
	c.OK(low)
	finalize := cRecovery(c, "books")
	conflict := *low
	conflict.Observation.Value = cInt(1)
	byAnyone := &risk.MsgTrip{Signer: c.Actor("mallory").String(), Scope: cRisk, Trigger: "loss", Reason: "x"}
	for name, trip := range map[string]func(c *Chain) sdk.Msg{
		"guardian, same state":   func(c *Chain) sdk.Msg { return cTrip(c, all[2]) },
		"guardian, lesser state": func(c *Chain) sdk.Msg { return cTrip(c, all[1]) },
		"guardian, stricter":     func(c *Chain) sdk.Msg { return cTrip(c, all[3]) },
		"signal, at the bound":   func(c *Chain) sdk.Msg { return signal(c, 100) },
		"signal, in conflict":    func(*Chain) sdk.Msg { return &conflict },
		"budget, reached again":  func(c *Chain) sdk.Msg { return cWithdraw(c, "again", 8_000) },
	} {
		for _, restart := range []bool{false, true} {
			c.Fork(t, fmt.Sprint(name, ", restart ", restart), func(t *testing.T, c *Chain) {
				c.NextBlock(2)
				before := cState(c)
				c.OK(trip(c))
				if restart {
					cRestart(c)
				}
				c.NextBlock(1)
				require.False(t, cRecovering(c))
				require.GreaterOrEqual(t, cState(c), before, "a trip loosened the scope")
				if name == "signal, at the bound" || name == "signal, in conflict" {
					c.OK(signal(c, 0)) // it looks harmless again
				}
				c.NextBlock(4)
				cRefused(c, finalize, nil)
				for _, who := range []string{"recovery1", "recovery2", "recovery3"} {
					cRefused(c, &risk.MsgApproveRecovery{Signer: c.Actor(who).String(), RecoveryId: finalize.RecoveryId, TargetState: all[0], ScopeVersion: 1}, nil, who)
				}
				// The old snapshot knows nothing of the trip either.
				cRefused(c, &risk.MsgRequestRecovery{Requester: c.Actor("servicer").String(), Scope: cRisk, TargetState: all[0], Snapshot: pledgeway.Hash([]byte("books")), Reason: "x"}, nil)
				// A payment cannot carry the old recovery out on the way.
				c.Fails(&collateral.MsgWithdraw{Signer: c.Actor("mallory").String(), OperationId: "x", Vault: "fund/main", Amount: sdk.NewInt64Coin(Denom, 1), Recipient: c.Actor("mallory").String()}, nil)
				c.NextBlock(30)
				c.OK(signal(c, 0))
				again := cRecovery(c, "new books")
				cRefused(c, again, nil, "before the new delay")
				c.NextBlock(5)
				c.OK(again)
				require.Equal(t, all[0], cState(c))
			})
		}
	}
	for name, msg := range map[string]sdk.Msg{
		"an old observation again": reached, "the last one again": low, "a stranger's claim": byAnyone,
		"a stranger as guardian": &risk.MsgTrip{Signer: c.Actor("mallory").String(), Scope: cRisk, TargetState: all[3], Reason: "x"},
		"a small withdrawal":     cWithdraw(c, "small", 10),
	} {
		c.Fork(t, name, func(t *testing.T, c *Chain) {
			c.NextBlock(2)
			_, _ = c.Tx(msg)
			c.NextBlock(3)
			c.OK(finalize)
		})
	}
}

// Random payments by every path, trips, recoveries, version changes and
// restarts. The rules checked are the design's: nothing leaves while tripped,
// and no 20 blocks together pay more than the capacity then in force.
func TestC_RandomBreaker(t *testing.T) {
	for _, seed := range cSeeds(11, 12, 13) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { cRandomBreaker(t, seed) })
	}
}

func cRandomBreaker(t *testing.T, seed int64) {
	type out struct{ height, amount int64 }
	rng := rand.New(rand.NewSource(seed))
	c := New(t)
	r := cVault(NewR1(c), 1_000_000)
	vault := int64(Advance + 1_000_000)
	capacity := int64(10_000)
	cRegister(c, cScope(c, capacity))
	mandate := cGrant(c, cTerms(c, "one", 1_000_000, 1_000_000, "supplier"))
	var outs []out
	var ready, queue []*R1
	var pending *risk.MsgFinalizeRecovery
	var ended []*risk.MsgFinalizeRecovery
	var pendingAt, looser int64
	var commitment []byte
	tripped := false
	counts := map[string]int{}
	inWindow := func(blocks int64) (sum int64) {
		for _, o := range outs {
			if o.height > c.Height()-blocks {
				sum += o.amount
			}
		}
		return sum
	}
	judge := func(step int, amount int64, err error) {
		t.Helper()
		if err != nil {
			require.True(t, cIsHeld(err), "step %d: %v", step, err)
			counts["held"]++
			// 25 blocks hold every bucket that can still count.
			require.True(t, tripped || inWindow(25)+amount > capacity, "step %d: held without a reason", step)
			return
		}
		require.False(t, tripped, "step %d: paid while tripped", step)
		outs = append(outs, out{c.Height(), amount})
		vault -= amount
		counts["paid"]++
		require.LessOrEqual(t, inWindow(20), capacity, "step %d: over the capacity", step)
	}
	for step := range 1200 {
		// Do not know better than the chain whether the looser version is on.
		if looser != 0 {
			v := cVersion(c)
			if v.Budgets[0].Capacity.Int64() == looser {
				capacity, looser = looser, 0
				counts["loosened"]++
				require.False(t, tripped, "step %d: loosened while tripped", step)
			}
		}
		amount := 1 + rng.Int63n(4_000)
		switch op := rng.Intn(24); {
		case op < 6:
			_, err := c.Tx(cWithdraw(c, fmt.Sprint("w", step), amount))
			judge(step, amount, err)
		case op < 9:
			n := cReserved(r, fmt.Sprint("B", step), "supplier", amount)
			if rng.Intn(2) == 0 {
				bSubmit(n, fmt.Sprint("B", step))
			} else {
				cOpen(n, mandate, fmt.Sprint(step))
			}
			if rng.Intn(2) == 0 {
				bEnqueue(n, "pay-"+n.Intent[:20], "f")
				queue = append(queue, n)
			} else {
				ready = append(ready, n)
			}
		case op < 12 && len(ready) > 0:
			i := rng.Intn(len(ready))
			n := ready[i]
			_, err := c.Tx(cFillMsg(n, "f"))
			judge(step, n.Terms.Advance.Int64(), err)
			if err == nil {
				ready = append(ready[:i], ready[i+1:]...)
				_, _ = c.Tx(cFillMsg(n, "f"))
				_, _ = c.Tx(cFillMsg(n, "g"))
			}
		case op < 15 && len(queue) > 0:
			i := rng.Intn(len(queue))
			n := queue[i]
			cmd := n.Execute("pay-" + n.Intent[:20])
			var err error
			switch cmd.State {
			case topics.CommandState_COMMAND_STATE_PENDING:
				err = pledgeway.ErrHeld
				require.Contains(t, cmd.LastAttempt.Reason, "risk_")
			case topics.CommandState_COMMAND_STATE_SUCCEEDED:
				queue = append(queue[:i], queue[i+1:]...)
			default:
				t.Fatalf("step %d: %v", step, cmd)
			}
			judge(step, n.Terms.Advance.Int64(), err)
		case op == 15 && rng.Intn(2) == 0:
			// Any trip ends an open recovery, also one that is no stricter.
			// Without a recovery, a trip has to be at least as strict.
			target, was, open := risk.State(2+rng.Intn(3)), cState(c), cRecovering(c)
			_, err := c.Tx(cTrip(c, target))
			require.Equal(t, open || target >= was, err == nil, "step %d: from %s to %s: %v", step, was, target, err)
			if err != nil {
				break
			}
			require.Equal(t, max(target, was), cState(c), "step %d", step)
			require.False(t, cRecovering(c), "step %d: a recovery outlived a trip", step)
			tripped = true
			counts["trips"]++
			if pending != nil {
				ended, pending = append(ended, pending), nil
				counts["stopped"]++
			}
		case (op == 16 || op > 21) && tripped && pending == nil:
			if _, err := c.Tx(&risk.MsgReconcile{Reconciler: c.Actor("buyer").String(), Scope: cRisk, Commitment: pledgeway.Hash([]byte("probe")), SnapshotHeight: c.Height()}); err != nil {
				t.Fatal(err)
			}
			if !cRecovering(c) {
				pending, pendingAt = cRecovery(c, fmt.Sprint("clear ", step)), c.Height()+5
			}
		case op < 19 && len(ended) > 0 && rng.Intn(3) == 0:
			_, err := c.Tx(ended[rng.Intn(len(ended))])
			require.Error(t, err, "step %d: a recovery that a trip ended", step)
		case op < 19 && pending != nil:
			_, err := c.Tx(pending)
			require.False(t, err == nil && c.Height() < pendingAt, "step %d: recovered early", step)
			if err == nil {
				tripped, pending = false, nil
				counts["recovered"]++
			} else if c.Height() >= pendingAt {
				pending = nil // a new version or the expiry ended it
			}
		case op == 19 && rng.Intn(3) == 0:
			v := cVersion(c)
			if looser != 0 {
				break
			}
			if rng.Intn(2) == 0 {
				next := capacity - rng.Int63n(capacity/4)
				v.Budgets[0].Capacity, v.Budgets[0].MaxBoundaryBurst = cInt(next), cInt(next)
				require.True(t, cUpdated(c, v).Active)
				capacity = next
				counts["tightened"]++
				break
			}
			next := capacity + 1 + rng.Int63n(4_000)
			v.Budgets[0].Capacity, v.Budgets[0].MaxBoundaryBurst = cInt(next), cInt(next)
			res := cUpdated(c, v)
			require.False(t, res.Active)
			looser, commitment = next, res.Commitment
			for _, who := range []string{"recovery1", "recovery3"} {
				c.OK(&risk.MsgApproveScopeVersion{Signer: c.Actor(who).String(), Scope: cRisk, Commitment: commitment})
			}
		case op == 20 && rng.Intn(5) == 0:
			cRestart(c)
			counts["restarts"]++
		case op > 20:
			c.NextBlock(1 + rng.Int63n(4))
		}
		require.Equal(t, vault, c.Balance(c.Escrow(), Denom), "step %d: vault", step)
		require.Equal(t, tripped, cState(c) != risk.State_STATE_NORMAL, "step %d: state", step)
	}
	bSolvent(c, r.Vault)
	t.Log(counts)
	for _, k := range []string{"paid", "held", "trips", "stopped", "recovered", "tightened"} {
		require.NotZero(t, counts[k], k)
	}
}

// A second vault's payments do not fall under the first one's scope, and the
// first one's cannot be routed through it.
func TestC_ScopesAreSeparate(t *testing.T) {
	r := cVault(NewR1(New(t)), 50_000)
	c := r.Chain
	second := bVault(r, "second", 9_000, nil)
	cRegister(c, cScope(c, 10_000))
	c.OK(cTrip(c, risk.State_STATE_HALTED))
	before := bSnap(c)
	c.OK(bWithdrawMsg(c, "funder", "s1", second, 9_000, "funder"))
	bMoved(c, before, map[string]int64{"funder": 9_000, bEscrow: -9_000})
	cRefused(c, bWithdrawMsg(c, "funder", "s2", second, 1, "funder"), nil)
	cRefused(c, cWithdraw(c, "s1", 1), nil)
	res, err := c.Collateral().Available(c.Ctx, &collateral.QueryAvailableRequest{Vault: r.Vault, Denom: Denom})
	require.NoError(t, err)
	require.EqualValues(t, 50_000, res.Available.Int64())
}
