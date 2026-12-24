package pledgeway_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	obligations "github.com/terra-money/core/v2/x/obligations/types"
	policy "github.com/terra-money/core/v2/x/policy/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// Steps 1, 2 and 4 of the shared acceptance fixture on a chain that takes
// only signed transactions in real blocks. The node stops and starts between
// the steps.
func TestSharedFixture_LiveSteps124(t *testing.T) {
	c := NewLive(t)
	start := bSnap(c)
	r := NewR1(c)
	bMoved(c, start, map[string]int64{"funder": -Advance, bEscrow: Advance})
	require.Equal(t, bApprovedState, bOb(c, r.Obligation).State)

	// Step 1. The consumer reads the queue, executes, and dies before it
	// saves its cursor.
	entries := func(after uint64) []topics.Entry {
		res, err := c.Topics().Entries(c.Ctx, &topics.QueryEntriesRequest{Topic: r.Topic, After: after, Limit: 100})
		require.NoError(t, err)
		require.False(t, res.Gap)
		return res.Entries
	}
	bSubmit(r, "n1")
	bEnqueue(r, "pay", "f1")
	seen := entries(0)
	cursor := seen[len(seen)-1].Sequence - 1
	require.Equal(t, "pay", entries(cursor)[0].CommandId)
	first := bPaid(r, "pay")
	c.Restart()
	paid := map[string]int64{"funder": -Advance, "supplier": Advance}
	bMoved(c, start, paid)
	replay := entries(cursor)
	require.Equal(t, "pay", replay[0].CommandId)
	require.Equal(t, topics.EntryKind_ENTRY_KIND_RESULT, replay[len(replay)-1].Kind)
	require.Equal(t, first, r.Command("pay"))
	require.Equal(t, first, bPaid(r, "pay"))
	bMoved(c, start, paid)
	r.RequirePaidOnce()

	// Step 2.
	receipt := r.Collect("bank-1", Face)
	bMoved(c, start, paid)
	tx := bTransfer(c, "t1", "funder", 60_000)
	require.Empty(t, bRemit(c, "m1", tx, bAlloc(r.Obligation, 60_000)).Closed)
	due, done := bTiers(c, r.Obligation)
	require.EqualValues(t, 40_000, due[0]-done[0])
	c.Restart()
	c.Fails(bRemitMsg(c, "m2", tx, bAlloc(r.Obligation, 40_000)), nil)
	c.Fails(r.CollectMsg("c2", receipt, bAlloc(r.Obligation, Face)), nil)
	res := bRemit(c, "m2", bTransfer(c, "t2", "funder", 40_000), bAlloc(r.Obligation, 40_000))
	require.Equal(t, []string{r.Obligation}, res.Closed)
	c.Fails(bRemitMsg(c, "m3", tx, bAlloc(r.Obligation, 1)), nil)
	end := map[string]int64{"funder": Face - Advance, "supplier": Advance, "servicer": -Face}
	bMoved(c, start, end)

	// Step 4. A second namespace uses the same modules.
	g := bNewGuarantee(c, c.In(200), true)
	require.Equal(t, [3]int64{5_000, 25_000, 20_000}, bLedger(c, g.Vault))
	c.OK(g.Claim("claimant", "c1", 20_000))
	id, err := g.Pay("c1", "claimant", "p1", 20_000)
	require.NoError(t, err)
	c.OK(bFill(c, "worker", id, "f1", 20_000))
	c.Restart()
	c.OK(bFill(c, "worker", id, "f1", 20_000))
	end["guarantor"], end["claimant"], end[bEscrow] = -25_000, 20_000, 5_000
	bMoved(c, start, end)
	bSolvent(c, r.Vault, g.Vault)
}

// Step 3: a pause, a revocation and a bank failure between enqueue and
// execution, each on a fresh fixture.
func TestSharedFixture_Step3(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	bSubmit(r, "n1")
	bEnqueue(r, "pay", "f1")
	c.NextBlock(1)
	for name, stop := range map[string]func(c *Chain) (repair func()){
		"pause": func(c *Chain) func() {
			c.OK(bPause(c, "guardian", r.Vault, bConsume))
			return func() { bRelax(c, r.Vault, policy.Relaxation{LiftPauses: []string{bConsume}}) }
		},
		"revoked approval": func(c *Chain) func() {
			c.OK(bRevoke(c, "buyer", r.Approval))
			return nil
		},
		"bank failure": func(c *Chain) func() {
			c.FreezeSends(Denom, true)
			return func() { c.FreezeSends(Denom, false) }
		},
	} {
		c.Fork(t, name, func(t *testing.T, c *Chain) {
			r, before := r.With(c), bSnap(c)
			repair := stop(c)
			state := c.State(bMoneyModules...)
			cmd := r.Execute("pay")
			require.NotEqual(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, cmd.State)
			bUnmoved(c, before)
			require.Equal(t, state, c.State(bMoneyModules...))
			require.Zero(t, c.Balance(c.Actor("supplier"), Denom))
			c.Restart()
			require.Equal(t, state, c.State(bMoneyModules...))
			if repair == nil {
				require.NotEqual(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, r.Execute("pay").State)
				bUnmoved(c, before)
				return
			}
			r.RequireUnpaid()
			repair()
			bPaid(r, "pay")
			r.RequirePaidOnce()
			bMoved(c, before, map[string]int64{bEscrow: -Advance, "supplier": Advance})
		})
	}
}

// The whole path with an export and import after every stage, sending each
// earlier message again each time.
func TestSharedFixture_ImportEverywhere(t *testing.T) {
	c := New(t)
	start := bSnap(c)
	r := NewR1(c)
	moved := map[string]int64{"funder": -Advance, bEscrow: Advance}
	var again []func()
	stage := func(name string, retry func()) {
		c.t.Helper()
		again = append(again, retry)
		c.Restart()
		for _, f := range again {
			f()
		}
		bMoved(c, start, moved)
	}
	deposit := bDepositMsg(c, "funder", "deposit-1", r.Vault, Advance)
	stage("reserved", func() { c.OK(deposit) })

	submit := SignedIntent(c.Actor("erp"), c.Actor("funder"), bFundDoc(r, "n1", nil))
	c.OK(submit)
	r.Intent = IntentID(submit.Doc)
	enqueue := bEnqueueMsg(r, "pay", "f1", r.Intent)
	c.OK(enqueue)
	stage("queued", func() { c.OK(submit, enqueue) })

	first := bPaid(r, "pay")
	moved[bEscrow], moved["supplier"] = 0, Advance
	stage("paid", func() { require.Equal(t, first.Effects, bPaid(r, "pay").Effects) })

	receipt := bReceipt(r, "bank-1", Face)
	collect := r.CollectMsg("c1", receipt, bAlloc(r.Obligation, Face))
	c.OK(collect)
	stage("collected", func() { c.OK(collect) })

	send := bTransferMsg(c, "servicer", "t1", "funder", 60_000)
	tx := Must[obligations.MsgTransferResponse](c, send).TransferId
	remit := bRemitMsg(c, "m1", tx, bAlloc(r.Obligation, 60_000))
	c.OK(remit)
	moved["servicer"], moved["funder"] = -60_000, 60_000-Advance
	stage("part remitted", func() { c.OK(send, remit) })
	c.Fails(bRemitMsg(c, "m1b", tx, bAlloc(r.Obligation, 1)), nil)

	send2 := bTransferMsg(c, "servicer", "t2", "funder", 40_000)
	tx2 := Must[obligations.MsgTransferResponse](c, send2).TransferId
	remit2 := bRemitMsg(c, "m2", tx2, bAlloc(r.Obligation, 40_000))
	require.Equal(t, []string{r.Obligation}, Must[obligations.MsgRecordRemittanceResponse](c, remit2).Closed)
	moved["servicer"], moved["funder"] = -Face, Face-Advance
	stage("closed", func() { c.OK(send2, remit2) })
	require.Equal(t, bClosedState, bOb(c, r.Obligation).State)
	require.Equal(t, collateral.ReservationState_RESERVATION_STATE_CONSUMED, r.GetReservation(r.Reservation).State)
}
