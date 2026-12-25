package pledgeway_test

import (
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	obligations "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// PL1: the permitted transfer commits. The same transfer by a different
// principal or above capacity debits nothing. A bank failure rolls capacity
// back.
func TestPL1_ScopedWithdrawal(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	vault := bVault(r, "pl1", 50_000, func(rules *policy.Rules) {
		rules.Grants = []policy.Grant{bGrant(c, "second", 8_000, bWithdraw)}
		rules.Budgets = bCap(10_000, 0)
	})
	get := func(c *Chain, who, op string, amount int64) *collateral.MsgWithdraw {
		return bWithdrawMsg(c, who, op, vault, amount, "stranger")
	}

	c.Fork(t, "the permitted transfer commits and charges once", func(t *testing.T, c *Chain) {
		before := bSnap(c)
		first := Must[collateral.MsgWithdrawResponse](c, get(c, "second", "w1", 6_000))
		require.EqualValues(t, 44_000, first.Available.Int64())
		c.RequireEvent("BudgetConsumed")
		bMoved(c, before, map[string]int64{bEscrow: -6_000, "stranger": 6_000})
		require.EqualValues(t, 4_000, bBudget(c, vault))
		require.Equal(t, [3]int64{44_000, 44_000, 0}, bLedger(c, vault))

		// The exact retry returns the first answer and moves nothing.
		again := Must[collateral.MsgWithdrawResponse](c, get(c, "second", "w1", 6_000))
		require.Equal(t, first, again)
		bMoved(c, before, map[string]int64{bEscrow: -6_000, "stranger": 6_000})
		require.EqualValues(t, 4_000, bBudget(c, vault))
		bRefused(c, get(c, "second", "w1", 1), pledgeway.ErrConflict)
		bSolvent(c, vault, r.Vault)
	})
	c.Fork(t, "a different principal gets nothing", func(t *testing.T, c *Chain) {
		for _, who := range []string{"mallory", "guardian", "recovery1", "operator", "stranger"} {
			bRefused(c, get(c, who, "w1", 6_000), nil, who)
		}
	})
	c.Fork(t, "above the grant or the capacity", func(t *testing.T, c *Chain) {
		bRefused(c, get(c, "second", "w1", 8_001), nil)
		c.OK(get(c, "second", "w1", 8_000))
		bRefused(c, get(c, "second", "w2", 2_001), pledgeway.ErrHeld)
		c.OK(get(c, "second", "w2", 2_000))
		bRefused(c, get(c, "second", "w3", 1), pledgeway.ErrHeld)
		require.Zero(t, bBudget(c, vault))
	})
	c.Fork(t, "a grant covers only its action, asset and scope", func(t *testing.T, c *Chain) {
		msg := bReserveMsg(r.With(c), "fund/pl1", 1_000)
		msg.Signer, msg.Vault = c.Actor("second").String(), vault
		bRefused(c, msg, nil)
		other := get(c, "second", "w1", 1_000)
		other.Vault = r.Vault
		bRefused(c, other, nil)
		foreign := get(c, "second", "w1", 1_000)
		foreign.Amount.Denom = Denom2
		bRefused(c, foreign, nil)
	})
	c.Fork(t, "a disabled denom rolls capacity back", func(t *testing.T, c *Chain) {
		c.FreezeSends(Denom, true)
		bRefused(c, get(c, "second", "w1", 6_000), nil)
		require.EqualValues(t, 10_000, bBudget(c, vault))
		c.FreezeSends(Denom, false)
		before := bSnap(c)
		c.OK(get(c, "second", "w1", 6_000)) // the failed try did not use the ID
		bMoved(c, before, map[string]int64{bEscrow: -6_000, "stranger": 6_000})
	})
	c.Fork(t, "a blocked recipient rolls capacity back", func(t *testing.T, c *Chain) {
		msg := get(c, "second", "w1", 6_000)
		msg.Recipient = c.Gov()
		bRefused(c, msg, nil)
		msg.Recipient = c.Escrow().String()
		bRefused(c, msg, nil)
		require.EqualValues(t, 10_000, bBudget(c, vault))
	})
	c.Fork(t, "rules have versions and decisions name them", func(t *testing.T, c *Chain) {
		old := bRules(c, vault)
		res := Must[policy.MsgSetRulesResponse](c, bTighten(c, vault, func(r *policy.Rules) { r.Grants[0].MaxAmount = sdkmath.NewInt(5_000) }))
		require.Equal(t, old.Version+1, res.Version)
		c.RequireEvent("PolicyChanged")
		ask := func(amount int64) policy.Decision {
			d, err := c.Policies().Decision(c.Ctx, &policy.QueryDecisionRequest{Action: policy.Action{
				Scope: vault, Action: bWithdraw, Principal: c.Actor("second").String(), Signer: c.Actor("second").String(),
				Denom: Denom, Amount: sdkmath.NewInt(amount), Recipient: c.Actor("stranger").String(), Operation: "ask",
			}})
			require.NoError(t, err)
			return d.Decision
		}
		d := ask(5_000)
		require.Equal(t, policy.Outcome_OUTCOME_ALLOW, d.Outcome)
		require.Contains(t, d.Rules, policy.RuleRef{Scope: vault, Version: res.Version})
		require.EqualValues(t, 10_000, bBudget(c, vault), "a query reserved capacity")
		d = ask(5_001)
		require.Equal(t, policy.Outcome_OUTCOME_DENY, d.Outcome)
		require.NotEmpty(t, d.Reasons)
		bRefused(c, get(c, "second", "w1", 5_001), pledgeway.ErrDenied)
	})
}

// PL1: the budget is gross. It refills with blocks, never with inflows, and
// never above its capacity.
func TestPL1_GrossBudgetRefill(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	vault := bVault(r, "refill", 50_000, func(rules *policy.Rules) { rules.Budgets = bCap(10_000, 100) })
	c.OK(bWithdrawMsg(c, "funder", "w1", vault, 10_000, "stranger"))
	c.OK(bDepositMsg(c, "funder", "back", vault, 10_000))
	bRefused(c, bWithdrawMsg(c, "funder", "w2", vault, 1, "stranger"), pledgeway.ErrHeld)
	c.NextBlock(5)
	require.EqualValues(t, 500, bBudget(c, vault))
	bRefused(c, bWithdrawMsg(c, "funder", "w2", vault, 501, "stranger"), pledgeway.ErrHeld)
	c.OK(bWithdrawMsg(c, "funder", "w2", vault, 500, "stranger"))
	c.NextBlock(150)
	require.EqualValues(t, 10_000, bBudget(c, vault))
	bRefused(c, bWithdrawMsg(c, "funder", "w3", vault, 10_001, "stranger"), pledgeway.ErrHeld)
	bSolvent(c, vault, r.Vault)
}

// PL2: two delegates ask for 6,000 and 5,000 in one block of a 10,000 budget.
func TestPL2_SharedBudget(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	two := func(rules *policy.Rules) {
		rules.Grants = append(rules.Grants, bGrant(c, "second", 0, bWithdraw), bGrant(c, "worker", 0, bWithdraw))
	}
	vault := bVault(r, "shared", 50_000, func(rules *policy.Rules) { two(rules); rules.Budgets = bCap(10_000, 0) })

	for _, first := range []int64{6_000, 5_000} {
		c.Fork(t, "whichever comes first settles alone", func(t *testing.T, c *Chain) {
			before := bSnap(c)
			c.OK(bWithdrawMsg(c, "second", "w1", vault, first, "stranger"))
			bRefused(c, bWithdrawMsg(c, "worker", "w1", vault, 11_000-first, "stranger"), pledgeway.ErrHeld)
			bMoved(c, before, map[string]int64{bEscrow: -first, "stranger": first})
			require.EqualValues(t, 10_000-first, bBudget(c, vault))
		})
	}
	c.Fork(t, "a failed transfer leaves the bucket alone", func(t *testing.T, c *Chain) {
		msg := bWithdrawMsg(c, "second", "w1", vault, 6_000, "stranger")
		msg.Recipient = c.Gov()
		bRefused(c, msg, nil)
		before := bSnap(c)
		c.OK(bWithdrawMsg(c, "worker", "w1", vault, 5_000, "stranger"))
		bMoved(c, before, map[string]int64{bEscrow: -5_000, "stranger": 5_000})
		require.EqualValues(t, 5_000, bBudget(c, vault))
	})
	c.Fork(t, "one transaction with both keeps neither", func(t *testing.T, c *Chain) {
		before, state := bSnap(c), c.State(bMoneyModules...)
		_, err := c.Tx(bWithdrawMsg(c, "second", "w1", vault, 6_000, "stranger"), bWithdrawMsg(c, "worker", "w1", vault, 5_000, "stranger"))
		require.ErrorIs(t, err, pledgeway.ErrHeld)
		bUnmoved(c, before)
		require.Equal(t, state, c.State(bMoneyModules...))
	})
	c.Fork(t, "a namespace budget covers all its vaults", func(t *testing.T, c *Chain) {
		r := r.With(c)
		a := bVault(r, "a", 20_000, two)
		b := bVault(r, "b", 20_000, two)
		rules := r.VaultRules()
		rules.Scope, rules.Budgets = "fund", bCap(10_000, 0)
		two(&rules)
		c.OK(&policy.MsgSetRules{Signer: c.Actor("funder").String(), Rules: rules})
		before := bSnap(c)
		c.OK(bWithdrawMsg(c, "second", "w1", a, 6_000, "stranger"))
		bRefused(c, bWithdrawMsg(c, "worker", "w1", b, 5_000, "stranger"), pledgeway.ErrHeld)
		bMoved(c, before, map[string]int64{bEscrow: -6_000, "stranger": 6_000})
	})
	c.Fork(t, "queued advances share it too", func(t *testing.T, c *Chain) {
		r := r.With(c)
		r.Vault = vault
		var inv []*R1
		for i, amount := range []int64{6_000, 5_000} {
			n := bInvoice(r, []string{"A", "B"}[i], []string{"supplier", "supplier2"}[i], amount, amount, nil)
			n.OK(bReserveMsg(n, n.Reservation, amount))
			bSubmit(n, "n-"+n.Reservation[5:])
			bEnqueue(n, "pay-"+n.Reservation[5:], "f")
			inv = append(inv, n)
		}
		before := bSnap(c)
		bPaid(inv[0], "pay-A")
		require.Contains(t, bPending(inv[1], "pay-B"), "budget")
		bMoved(c, before, map[string]int64{bEscrow: -6_000, "supplier": 6_000})
		require.EqualValues(t, 4_000, bBudget(c, vault))
		require.Equal(t, collateral.ReservationState_RESERVATION_STATE_ACTIVE, inv[1].GetReservation("fund/B").State)
	})
}

// PL2 and B07: the payee is replaced while a payment is queued, frozen during
// its cooldown, and retried after it. No money moves, and one cancellation
// releases the reservation once.
func TestPL2_ReplacedBeneficiary(t *testing.T) {
	setup := func(t *testing.T) *R1 {
		c := New(t)
		r := NewR1(c)
		c.OK(bTighten(c, r.Vault, func(rules *policy.Rules) { rules.RequireBeneficiary, rules.BeneficiaryCooldownBlocks = true, 10 }))
		c.ToHeight(bAddBeneficiary(c, r.Vault, "supplier"))
		bSubmit(r, "n1")
		bEnqueue(r, "pay-1", "f1")
		return r
	}
	// replace swaps the queued payment for one to supplier2.
	replace := func(r *R1) (n *R1, eligible int64) {
		swap := &collateral.MsgReplaceReservation{
			Owner: r.Actor("funder").String(), Reservation: r.Reservation, NewId: "fund/R1b", Beneficiary: r.Actor("supplier2").String(),
			Purpose: "trade/R1b", Expires: r.In(10_000), Amount: sdkmath.NewInt(Advance),
		}
		eligible = bAddBeneficiary(r.Chain, r.Vault, "supplier2")
		require.Equal(r.t, r.Height()+10, eligible)
		bRefused(r.Chain, swap, pledgeway.ErrState, "replaced a reservation under a live payment")
		r.OK(bCancelIntent(r))
		n = bInvoice(r, "R1b", "supplier2", Face, Advance, nil)
		r.OK(swap)
		bSubmit(n, "n2")
		bEnqueue(n, "pay-2", "f2")
		return n, eligible
	}

	t.Run("frozen", func(t *testing.T) {
		bEach(t, func(t *testing.T) *R1 {
			n, _ := replace(setup(t))
			return n
		}, func(t *testing.T, n *R1) {
			c, before := n.Chain, bSnap(n.Chain)
			bRejected(n, "pay-1") // its intent was cancelled
			require.NotEmpty(t, bPending(n, "pay-2"))
			c.OK(bBlock(c, "guardian", n.Vault, "supplier2", policy.Direction_DIRECTION_DESTINATION))
			c.NextBlock(11)
			require.NotEmpty(t, bPending(n, "pay-2"))
			require.NotEmpty(t, n.Command("pay-2").LastAttempt.Reason)

			c.OK(bCancelIntent(n))
			bRefused(c, bCancelIntent(n), nil)
			bRejected(n, "pay-2")
			res := Must[collateral.MsgReleaseResponse](c, bReleaseMsg(n))
			require.EqualValues(t, Advance, res.Released.Int64())
			c.RequireEvent("ReservationReleased", n.Reservation)
			require.Equal(t, [3]int64{Advance, Advance, 0}, n.GetAvailable())
			bRefused(c, bReleaseMsg(n), nil)
			old := *n
			old.Reservation = "fund/R1"
			bRefused(c, bReleaseMsg(&old), nil, "the replaced reservation was released too")
			require.Equal(t, [3]int64{Advance, Advance, 0}, n.GetAvailable())
			bUnmoved(c, before)
			bSolvent(c, n.Vault)
		})
	})
	t.Run("not frozen", func(t *testing.T) {
		n, eligible := replace(setup(t))
		c, before := n.Chain, bSnap(n.Chain)
		c.ToHeight(eligible - 1)
		bPending(n, "pay-2")
		c.ToHeight(eligible)
		bPaid(n, "pay-2")
		bMoved(c, before, map[string]int64{bEscrow: -Advance, "supplier2": Advance})
	})
	t.Run("removing and adding a beneficiary starts again", func(t *testing.T) {
		r := setup(t)
		c, funder := r.Chain, r.Actor("funder").String()
		c.OK(&policy.MsgRemoveBeneficiary{Signer: funder, Scope: r.Vault, Address: r.Terms.Supplier})
		bPending(r, "pay-1")
		eligible := bAddBeneficiary(c, r.Vault, "supplier")
		bPending(r, "pay-1")
		c.ToHeight(eligible)
		bPaid(r, "pay-1")
	})
}

// PL2: the guardian only tightens. Loosening takes the recovery quorum and
// the delay.
func TestPL2_GuardianAndRecovery(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	bSubmit(r, "n1")
	bEnqueue(r, "pay", "f")

	c.Fork(t, "a pause holds the payment and nothing inbound", func(t *testing.T, c *Chain) {
		r := r.With(c)
		done := bFunded(r, "done", "supplier2", 1_000, 900, nil)
		c.OK(bPause(c, "guardian", r.Vault, "*"))
		c.RequireEvent("ActionPaused", r.Vault)
		require.Contains(t, bPending(r, "pay"), "pause")
		bRefused(c, bWithdrawMsg(c, "funder", "w", r.Vault, 1, "funder"), pledgeway.ErrHeld)

		c.OK(bDepositMsg(c, "funder", "more", r.Vault, 10))
		bCollect(r, "c-done", bReceipt(r, "bank-2", 1_000), bAlloc(done.Obligation, 1_000))
		res := bRemit(c, "rm", bTransfer(c, "tx", "funder", 1_000), bTierAlloc(done.Obligation, 0, 1_000))
		require.Equal(t, []string{done.Obligation}, res.Closed)
		c.OK(bCancelIntent(r))
		require.EqualValues(t, Advance, Must[collateral.MsgReleaseResponse](c, bReleaseMsg(r)).Released.Int64())
	})
	for _, action := range []string{"*", bReserve} {
		c.Fork(t, "a pause of "+action+" stops new reservations", func(t *testing.T, c *Chain) {
			r := r.With(c)
			c.OK(bDepositMsg(c, "funder", "more", r.Vault, 10))
			c.OK(bPause(c, "guardian", r.Vault, action))
			bRefused(c, bReserveMsg(r, "fund/more", 10), pledgeway.ErrHeld)
		})
	}
	c.Fork(t, "the guardian cannot relax, redirect or spend", func(t *testing.T, c *Chain) {
		r := r.With(c)
		g := c.Actor("guardian").String()
		c.OK(bPause(c, "guardian", r.Vault, bConsume))
		lift := policy.Relaxation{LiftPauses: []string{bConsume}}
		bRefused(c, &policy.MsgRequestRelaxation{Signer: g, Scope: r.Vault, Relaxation: lift}, nil)
		rules := bRules(c, r.Vault)
		bRefused(c, &policy.MsgSetRules{Signer: g, Rules: rules}, nil)
		bRefused(c, &policy.MsgAddBeneficiary{Signer: g, Scope: r.Vault, Address: g}, nil)
		bRefused(c, bWithdrawMsg(c, "guardian", "w", r.Vault, 1, "guardian"), nil)
		rel := bReleaseMsg(r)
		rel.Owner = g
		bRefused(c, rel, nil)
		bRefused(c, &collateral.MsgReplaceReservation{Owner: g, Reservation: r.Reservation, NewId: "fund/X", Beneficiary: g, Purpose: r.Obligation, Expires: c.In(100), Amount: sdkmath.NewInt(Advance)}, nil)

		id := Must[policy.MsgRequestRelaxationResponse](c, &policy.MsgRequestRelaxation{Signer: c.Actor("funder").String(), Scope: r.Vault, Relaxation: lift}).ChangeId
		bRefused(c, &policy.MsgApproveRelaxation{Signer: g, ChangeId: id}, nil)
		bRefused(c, &policy.MsgApproveRelaxation{Signer: c.Actor("funder").String(), ChangeId: id}, nil, "the admin approved its own change")
		bPending(r, "pay")
	})
	c.Fork(t, "resuming takes two members and ten blocks", func(t *testing.T, c *Chain) {
		r := r.With(c)
		before := bSnap(c)
		c.OK(bPause(c, "guardian", r.Vault, bConsume))
		req := Must[policy.MsgRequestRelaxationResponse](c, &policy.MsgRequestRelaxation{
			Signer: c.Actor("recovery3").String(), Scope: r.Vault, Relaxation: policy.Relaxation{LiftPauses: []string{bConsume}},
		})
		require.Equal(t, c.Height()+10, req.EligibleHeight)
		approve := func(who string) bool {
			res, err := Try[policy.MsgApproveRelaxationResponse](c, &policy.MsgApproveRelaxation{Signer: c.Actor(who).String(), ChangeId: req.ChangeId})
			return err == nil && res.Applied
		}
		require.False(t, approve("recovery1"))
		c.ToHeight(req.EligibleHeight - 1)
		require.False(t, approve("recovery1"), "one member counted twice")
		require.False(t, approve("recovery2"), "applied before the delay")
		bPending(r, "pay")
		c.NextBlock(1)
		bPending(r, "pay")
		require.True(t, approve("recovery1"))
		require.False(t, approve("recovery2"), "applied twice")
		bPaid(r, "pay")
		bMoved(c, before, map[string]int64{bEscrow: -Advance, "supplier": Advance})
	})
	c.Fork(t, "one member is not enough, ever", func(t *testing.T, c *Chain) {
		r := r.With(c)
		c.OK(bPause(c, "guardian", r.Vault, bConsume))
		id := Must[policy.MsgRequestRelaxationResponse](c, &policy.MsgRequestRelaxation{
			Signer: c.Actor("recovery1").String(), Scope: r.Vault, Relaxation: policy.Relaxation{LiftPauses: []string{bConsume}},
		}).ChangeId
		for range 4 {
			res, err := Try[policy.MsgApproveRelaxationResponse](c, &policy.MsgApproveRelaxation{Signer: c.Actor("recovery1").String(), ChangeId: id})
			require.True(t, err != nil || !res.Applied)
			c.NextBlock(10)
		}
		bPending(r, "pay")
	})
	c.Fork(t, "a cancelled change cannot be approved", func(t *testing.T, c *Chain) {
		r := r.With(c)
		c.OK(bPause(c, "guardian", r.Vault, bConsume))
		id := Must[policy.MsgRequestRelaxationResponse](c, &policy.MsgRequestRelaxation{
			Signer: c.Actor("funder").String(), Scope: r.Vault, Relaxation: policy.Relaxation{LiftPauses: []string{bConsume}},
		}).ChangeId
		c.OK(&policy.MsgApproveRelaxation{Signer: c.Actor("recovery1").String(), ChangeId: id})
		c.OK(&policy.MsgApproveRelaxation{Signer: c.Actor("recovery2").String(), ChangeId: id})
		bRefused(c, &policy.MsgCancelPendingChange{Signer: c.Actor("mallory").String(), ChangeId: id}, nil)
		c.OK(&policy.MsgCancelPendingChange{Signer: c.Actor("guardian").String(), ChangeId: id})
		c.NextBlock(11)
		bRefused(c, &policy.MsgApproveRelaxation{Signer: c.Actor("recovery1").String(), ChangeId: id}, nil)
		bPending(r, "pay")
	})
	c.Fork(t, "a tighter budget keeps the reservation", func(t *testing.T, c *Chain) {
		r := r.With(c)
		c.OK(bTighten(c, r.Vault, func(rules *policy.Rules) { rules.Budgets = bCap(Advance-1, 0) }))
		require.Contains(t, bPending(r, "pay"), "budget")
		require.Equal(t, [3]int64{0, Advance, Advance}, r.GetAvailable())
	})
}

// PL3 with a fixture list: a match committed after the payment was queued
// stops it. A stale required list holds new outflows, while receipts and
// cancellations go on.
func TestPL3_WalletFeeds(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	pub := c.Actor("second").String()
	feeds := []string{"trade/ofac", "trade/house"}
	seq := map[string]uint64{}
	publish := func(c *Chain, feed string, upserts []policy.FeedEntry, removals ...string) {
		c.t.Helper()
		res, err := c.Policies().Feed(c.Ctx, &policy.QueryFeedRequest{Id: feed})
		require.NoError(c.t, err)
		seq[feed] = res.Feed.Sequence + 1
		c.OK(&policy.MsgPublishFeed{Publisher: pub, Id: feed, Sequence: seq[feed], Upserts: upserts, Removals: removals})
	}
	entry := func(feed string, who string, v policy.Verdict) []policy.FeedEntry {
		return []policy.FeedEntry{{Feed: feed, Address: c.Actor(who).String(), Verdict: v, Reason: "fixture"}}
	}
	for _, f := range feeds {
		c.OK(&policy.MsgCreateFeed{Signer: c.Actor("operator").String(), Id: f, Publisher: pub, StaleAfterBlocks: 20})
		publish(c, f, nil)
	}
	c.OK(bTighten(c, r.Vault, func(rules *policy.Rules) { rules.RequiredFeeds = feeds }))
	bSubmit(r, "n1")
	bEnqueue(r, "pay", "f")

	c.Fork(t, "fresh lists without a match pay", func(t *testing.T, c *Chain) {
		before := bSnap(c)
		bPaid(r.With(c), "pay")
		bMoved(c, before, map[string]int64{bEscrow: -Advance, "supplier": Advance})
	})
	c.Fork(t, "a match after enqueue stops it until every list drops it", func(t *testing.T, c *Chain) {
		r := r.With(c)
		publish(c, feeds[0], entry(feeds[0], "supplier", policy.Verdict_VERDICT_BLOCK))
		publish(c, feeds[1], entry(feeds[1], "supplier", policy.Verdict_VERDICT_BLOCK))
		c.NextBlock(1)
		bPending(r, "pay")
		publish(c, feeds[0], nil, c.Actor("supplier").String())
		bPending(r, "pay")
		publish(c, feeds[1], entry(feeds[1], "supplier", policy.Verdict_VERDICT_REVIEW))
		bPending(r, "pay")
		publish(c, feeds[1], nil, c.Actor("supplier").String())
		bPaid(r, "pay")
	})
	c.Fork(t, "a stale list holds outflows only", func(t *testing.T, c *Chain) {
		r := r.With(c)
		done := bFunded(r, "done", "supplier2", 1_000, 900, nil)
		c.NextBlock(15)
		publish(c, feeds[0], nil)
		c.NextBlock(6) // the second list is now 21 blocks old
		bPending(r, "pay")
		bRefused(c, bWithdrawMsg(c, "funder", "w", r.Vault, 1, "funder"), nil)
		c.OK(bDepositMsg(c, "funder", "more", r.Vault, 5))
		bCollect(r, "c-done", bReceipt(r, "bank-2", 1_000), bAlloc(done.Obligation, 1_000))
		c.Fork(t, "until it is refreshed", func(t *testing.T, c *Chain) {
			publish(c, feeds[1], nil)
			bPaid(r.With(c), "pay")
		})
		c.OK(bCancelIntent(r))
		c.OK(bReleaseMsg(r))
		require.Equal(t, [3]int64{Advance + 5, Advance + 5, 0}, r.GetAvailable())
	})
	c.Fork(t, "the guardian cannot unlist and nobody can replay a list", func(t *testing.T, c *Chain) {
		publish(c, feeds[0], entry(feeds[0], "supplier", policy.Verdict_VERDICT_BLOCK))
		last := seq[feeds[0]]
		for _, who := range []string{"guardian", "funder", "operator", "mallory"} {
			bRefused(c, &policy.MsgPublishFeed{Publisher: c.Actor(who).String(), Id: feeds[0], Sequence: last + 1, Removals: []string{c.Actor("supplier").String()}}, nil, who)
		}
		for _, s := range []uint64{0, last - 1, last, last + 2} {
			bRefused(c, &policy.MsgPublishFeed{Publisher: pub, Id: feeds[0], Sequence: s}, nil, s)
		}
		bPending(r.With(c), "pay")
	})
	c.Fork(t, "dropping a required list is a relaxation", func(t *testing.T, c *Chain) {
		bRefused(c, bTighten(c, r.Vault, func(rules *policy.Rules) { rules.RequiredFeeds = feeds[:1] }), nil)
	})
}

// PL2: what stands in the way of a payment, and for how long, survives an
// export into a fresh application.
func TestPL2_AfterImport(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	vault := bVault(r, "kept", 50_000, func(rules *policy.Rules) { rules.Budgets = bCap(10_000, 0) })
	c.OK(bWithdrawMsg(c, "funder", "w1", vault, 6_000, "stranger"))
	bSubmit(r, "n1")
	bEnqueue(r, "pay", "f")
	c.OK(bPause(c, "guardian", r.Vault, bConsume))
	c.OK(bBlock(c, "guardian", r.Vault, "supplier", policy.Direction_DIRECTION_DESTINATION))
	lift := policy.Relaxation{LiftPauses: []string{bConsume}}
	req := Must[policy.MsgRequestRelaxationResponse](c, &policy.MsgRequestRelaxation{Signer: c.Actor("funder").String(), Scope: r.Vault, Relaxation: lift})
	c.OK(&policy.MsgApproveRelaxation{Signer: c.Actor("recovery1").String(), ChangeId: req.ChangeId})

	c.Restart()
	before := bSnap(c)
	require.EqualValues(t, 4_000, bBudget(c, vault))
	bRefused(c, bWithdrawMsg(c, "funder", "w2", vault, 5_000, "stranger"), pledgeway.ErrHeld)
	c.OK(bWithdrawMsg(c, "funder", "w1", vault, 6_000, "stranger")) // the old retry
	bUnmoved(c, before)
	bPending(r, "pay")
	ok := Must[policy.MsgApproveRelaxationResponse](c, &policy.MsgApproveRelaxation{Signer: c.Actor("recovery2").String(), ChangeId: req.ChangeId})
	require.False(t, ok.Applied, "the import dropped the delay")
	c.ToHeight(req.EligibleHeight)
	ok = Must[policy.MsgApproveRelaxationResponse](c, &policy.MsgApproveRelaxation{Signer: c.Actor("recovery2").String(), ChangeId: req.ChangeId})
	require.True(t, ok.Applied)
	bPending(r, "pay") // the pause is gone, the block is not
	blocks, err := c.Policies().BlockedWallets(c.Ctx, &policy.QueryBlockedWalletsRequest{Scope: r.Vault})
	require.NoError(t, err)
	require.Len(t, blocks.Wallets, 1)
	bRelax(c, r.Vault, policy.Relaxation{Unblock: blocks.Wallets})
	bPaid(r, "pay")
	bMoved(c, before, map[string]int64{bEscrow: -Advance, "supplier": Advance})
}

// An attacker, or a mistaken administrator, tries to loosen without the
// quorum.
func TestAttack_PolicyRelaxation(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	vault := bVault(r, "tight", 50_000, func(rules *policy.Rules) {
		rules.Budgets = bCap(10_000, 10)
		rules.RequireBeneficiary, rules.BeneficiaryCooldownBlocks = true, 10
	})
	me := c.Actor("funder").String()

	c.Fork(t, "each loosening through SetRules is refused", func(t *testing.T, c *Chain) {
		for name, edit := range map[string]func(*policy.Rules){
			"larger capacity":      func(p *policy.Rules) { p.Budgets = bCap(10_001, 10) },
			"faster refill":        func(p *policy.Rules) { p.Budgets = bCap(10_000, 11) },
			"no budget":            func(p *policy.Rules) { p.Budgets = nil },
			"budget swapped":       func(p *policy.Rules) { p.Budgets[0].Denom = Denom2 },
			"another grant":        func(p *policy.Rules) { p.Grants = append(p.Grants, bGrant(c, "mallory", 0, bWithdraw)) },
			"no beneficiary check": func(p *policy.Rules) { p.RequireBeneficiary = false },
			"shorter cooldown":     func(p *policy.Rules) { p.BeneficiaryCooldownBlocks = 9 },
			"shorter delay":        func(p *policy.Rules) { p.RelaxationDelayBlocks = 9 },
			"lower quorum":         func(p *policy.Rules) { p.RecoveryThreshold = 1 },
			"own recovery":         func(p *policy.Rules) { p.Recovery = []string{me, c.Actor("mallory").String()} },
			"extra member":         func(p *policy.Rules) { p.Recovery = append(p.Recovery, me) },
			"own guardian":         func(p *policy.Rules) { p.Guardian = me },
			"no guardian":          func(p *policy.Rules) { p.Guardian = "" },
			"another admin":        func(p *policy.Rules) { p.Admin = c.Actor("mallory").String() },
		} {
			msg := bTighten(c, vault, edit)
			msg.Signer = me
			bRefused(c, msg, nil, name)
		}
	})
	c.Fork(t, "setting rules again does not refill the budget", func(t *testing.T, c *Chain) {
		c.ToHeight(bAddBeneficiary(c, vault, "stranger"))
		c.OK(bWithdrawMsg(c, "funder", "w1", vault, 9_000, "stranger"))
		c.OK(bTighten(c, vault, func(p *policy.Rules) { p.Reason = "the same again" }))
		require.EqualValues(t, 1_000, bBudget(c, vault))
		bRefused(c, bWithdrawMsg(c, "funder", "w2", vault, 1_001, "stranger"), pledgeway.ErrHeld)
		c.OK(bTighten(c, vault, func(p *policy.Rules) { p.Budgets = bCap(9_500, 0) }))
		require.LessOrEqual(t, bBudget(c, vault), int64(1_000))
		bRefused(c, bWithdrawMsg(c, "funder", "w2", vault, 1_001, "stranger"), pledgeway.ErrHeld)
	})
	c.Fork(t, "one member listed twice is not a quorum", func(t *testing.T, c *Chain) {
		r := r.With(c)
		rules := r.VaultRules()
		one := c.Actor("recovery1").String()
		rules.Scope, rules.Recovery = "fund/twice", []string{one, one}
		bRefused(c, &policy.MsgSetRules{Signer: me, Rules: rules}, nil)
	})
	c.Fork(t, "a relaxation cannot reach another scope", func(t *testing.T, c *Chain) {
		bad := c.Actor("mallory").String()
		c.OK(&policy.MsgCreateNamespace{Owner: bad, Name: "evil"})
		own := policy.Rules{Scope: "evil", Admin: bad, Guardian: c.Actor("stranger").String(), Recovery: []string{bad}, RecoveryThreshold: 1, RelaxationDelayBlocks: 1, Reason: "mine"}
		c.OK(&policy.MsgSetRules{Signer: bad, Rules: own})
		c.OK(bPause(c, "guardian", vault, "*"))
		c.OK(bBlock(c, "guardian", vault, "stranger", policy.Direction_DIRECTION_DESTINATION))
		blocked, err := c.Policies().BlockedWallets(c.Ctx, &policy.QueryBlockedWalletsRequest{Scope: vault})
		require.NoError(t, err)
		pauses, err := c.Policies().Pauses(c.Ctx, &policy.QueryPausesRequest{Scope: vault})
		require.NoError(t, err)
		loose := bRules(c, vault)
		loose.Admin, loose.Budgets = bad, nil
		for _, relax := range []policy.Relaxation{{Rules: &loose}, {Unblock: blocked.Wallets}, {LiftPauses: []string{"*"}}} {
			bRefused(c, &policy.MsgRequestRelaxation{Signer: bad, Scope: vault, Relaxation: relax}, nil)
			// Under its own scope the request may be taken, but only for itself.
			res, err := Try[policy.MsgRequestRelaxationResponse](c, &policy.MsgRequestRelaxation{Signer: bad, Scope: "evil", Relaxation: relax})
			if err != nil {
				continue
			}
			c.ToHeight(max(c.Height(), res.EligibleHeight))
			_, _ = c.Tx(&policy.MsgApproveRelaxation{Signer: bad, ChangeId: res.ChangeId})
		}
		now, err := c.Policies().BlockedWallets(c.Ctx, &policy.QueryBlockedWalletsRequest{Scope: vault})
		require.NoError(t, err)
		require.Equal(t, blocked.Wallets, now.Wallets)
		still, err := c.Policies().Pauses(c.Ctx, &policy.QueryPausesRequest{Scope: vault})
		require.NoError(t, err)
		require.Equal(t, pauses.Pauses, still.Pauses)
		require.Equal(t, me, bRules(c, vault).Admin)
	})
	c.Fork(t, "an approved change does not apply over later rules", func(t *testing.T, c *Chain) {
		loose := bRules(c, vault)
		loose.Budgets = bCap(40_000, 0)
		req := Must[policy.MsgRequestRelaxationResponse](c, &policy.MsgRequestRelaxation{Signer: me, Scope: vault, Relaxation: policy.Relaxation{Rules: &loose}})
		c.OK(&policy.MsgApproveRelaxation{Signer: c.Actor("recovery1").String(), ChangeId: req.ChangeId})
		c.OK(bTighten(c, vault, func(p *policy.Rules) { p.Budgets = bCap(1_000, 0) }))
		c.ToHeight(req.EligibleHeight)
		_, _ = c.Tx(&policy.MsgApproveRelaxation{Signer: c.Actor("recovery2").String(), ChangeId: req.ChangeId})
		require.LessOrEqual(t, bBudget(c, vault), int64(1_000))
		require.EqualValues(t, 1_000, bRules(c, vault).Budgets[0].Capacity.Int64())
	})
	c.Fork(t, "a second block does not overwrite the first", func(t *testing.T, c *Chain) {
		r := r.With(c)
		bSubmit(r, "n1")
		bEnqueue(r, "pay", "f")
		c.OK(bBlock(c, "guardian", r.Vault, "supplier", policy.Direction_DIRECTION_DESTINATION))
		_, _ = c.Tx(bBlock(c, "guardian", r.Vault, "supplier", policy.Direction_DIRECTION_SOURCE))
		bPending(r, "pay")
	})
	c.Fork(t, "lifting one pause leaves the others", func(t *testing.T, c *Chain) {
		r := r.With(c)
		bSubmit(r, "n1")
		bEnqueue(r, "pay", "f")
		c.OK(bPause(c, "guardian", r.Vault, "*"))
		c.OK(bPause(c, "guardian", r.Vault, bConsume))
		bRelax(c, r.Vault, policy.Relaxation{LiftPauses: []string{bConsume}})
		bPending(r, "pay")
	})
	c.Fork(t, "a frozen source cannot spend", func(t *testing.T, c *Chain) {
		r := r.With(c)
		bSubmit(r, "n1")
		bEnqueue(r, "pay", "f")
		c.OK(bBlock(c, "guardian", r.Vault, "funder", policy.Direction_DIRECTION_SOURCE))
		bPending(r, "pay")
		bRefused(c, bWithdrawMsg(c, "funder", "w", r.Vault, 1, "stranger"), nil)
	})
	c.Fork(t, "vault rules cannot loosen the namespace or the chain", func(t *testing.T, c *Chain) {
		r := r.With(c)
		bSubmit(r, "n1")
		bEnqueue(r, "pay", "f")
		rules := r.VaultRules()
		rules.Scope = "fund"
		c.OK(&policy.MsgSetRules{Signer: me, Rules: rules})
		chain := r.VaultRules()
		chain.Scope, chain.Admin = "*", c.Gov()
		bRefused(c, &policy.MsgSetRules{Signer: me, Rules: chain}, nil)
		c.OK(bPause(c, "guardian", "fund", bConsume))
		bPending(r, "pay")
	})
}

// A failed or repeated attempt never charges the budget, and a success
// charges it once however often it is retried.
func TestAttack_BudgetRetries(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	c.OK(bTighten(c, r.Vault, func(rules *policy.Rules) { rules.Budgets = bCap(Advance, 0) }))
	bSubmit(r, "n1")
	bEnqueue(r, "pay", "f1")
	bEnqueue(r, "pay-again", "f2")
	c.FreezeSends(Denom, true)
	for range 3 {
		bPending(r, "pay")
		c.NextBlock(1)
	}
	require.EqualValues(t, Advance, bBudget(c, r.Vault))
	c.FreezeSends(Denom, false)
	c.SkipTime(time.Second)
	before := bSnap(c)
	first := bPaid(r, "pay")
	require.Zero(t, bBudget(c, r.Vault))
	require.Equal(t, first.Effects, bPaid(r, "pay").Effects)
	bRejected(r, "pay-again")
	bMoved(c, before, map[string]int64{bEscrow: -Advance, "supplier": Advance})
	require.Zero(t, bBudget(c, r.Vault))
	require.Equal(t, intents.IntentState_INTENT_STATE_FILLED, r.GetIntent().Intent.State)
	require.Equal(t, obligations.ObligationState_OBLIGATION_STATE_FUNDED, r.GetObligation(r.Obligation).State)
	require.Equal(t, topics.CommandState_COMMAND_STATE_REJECTED, r.Command("pay-again").State)
}
