package pledgeway_test

import (
	"fmt"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	obligations "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

const (
	bFundedState   = obligations.ObligationState_OBLIGATION_STATE_FUNDED
	bApprovedState = obligations.ObligationState_OBLIGATION_STATE_APPROVED
	bClosedState   = obligations.ObligationState_OBLIGATION_STATE_CLOSED
)

// OB1 and B05: an approved claim funds once, for exactly the advance.
func TestOB1_FundsOnce(t *testing.T) {
	bEach(t, func(t *testing.T) *R1 {
		r := NewR1(New(t))
		bSubmit(r, "n1")
		bEnqueue(r, "pay", "f1")
		return r
	}, func(t *testing.T, r *R1) {
		c, before := r.Chain, bSnap(r.Chain)
		r.RequireUnpaid()
		for name, fail := range map[string]func(c *Chain) func(){
			"denom disabled": func(c *Chain) func() {
				c.FreezeSends(Denom, true)
				return func() { c.FreezeSends(Denom, false) }
			},
			"escrow short": func(c *Chain) func() { return c.BreakEscrow(Denom) },
		} {
			repair := fail(c)
			bPending(r, "pay")
			repair()
			r.RequireUnpaid()
			require.Equal(t, bApprovedState, bOb(c, r.Obligation).State, name)
			bUnmoved(c, before)
		}
		cmd := bPaid(r, "pay")
		c.RequireEvent("ObligationFunded", r.Obligation)
		r.RequirePaidOnce()
		paid := map[string]int64{bEscrow: -Advance, "supplier": Advance}
		bMoved(c, before, paid)

		o := bOb(c, r.Obligation)
		require.Equal(t, bFundedState, o.State)
		require.EqualValues(t, Face, o.Terms.Face.Int64())
		require.Equal(t, r.Approval, o.Approval)
		require.NotNil(t, o.Funding)
		require.NotEmpty(t, o.Funding.TxHash)
		require.Equal(t, [3]int64{0, 0, 0}, bTotals(c, r.Obligation))
		j := bJournal(c, r.Obligation)
		n, total := bCount(j, obligations.EntryKind_ENTRY_KIND_FUNDED)
		require.Equal(t, 1, n)
		require.EqualValues(t, Advance, total)
		last := j[len(j)-1]
		require.Equal(t, Denom, last.Unit)
		require.Equal(t, r.Terms.Supplier, last.Party)

		require.Equal(t, cmd, bPaid(r, "pay"), "redelivery")
		bRefused(c, bFill(c, "worker", r.Intent, "f2", Advance), nil)
		c.Restart()
		require.Equal(t, cmd.Effects, bPaid(r, "pay").Effects)
		bMoved(c, before, paid)
		require.Equal(t, j, bJournal(c, r.Obligation))
	})
}

// OB1 and B03: the buyer approves exact terms of one obligation.
func TestOB1_ApprovalBindsTerms(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	approve := func(id, evidence string) *obligations.MsgApprove {
		return &obligations.MsgApprove{Signer: c.Actor("stranger").String(), Obligation: id, AttestationId: evidence}
	}
	res, err := c.Attestations().VerifyAt(c.Ctx, &attestation.QueryVerifyAtRequest{Id: r.Approval, Height: c.Height()})
	require.NoError(t, err)
	require.True(t, res.Verification.Valid)
	require.Equal(t, r.Terms, bOb(c, r.Obligation).Terms)
	require.Equal(t, r.Commitment, bOb(c, r.Obligation).Commitment)

	terms := r.Terms
	terms.Supplier = c.Actor("supplier2").String()
	commitment := r.Open("trade/R2", terms)
	bRefused(c, approve("trade/R2", r.Approval), nil, "R1's evidence approved R2")

	c.Fork(t, "each altered field", func(t *testing.T, c *Chain) {
		r := r.With(c)
		for i, edit := range []func(s *attestation.Statement, a *obligations.BuyerApproval){
			func(_ *attestation.Statement, a *obligations.BuyerApproval) { a.Supplier = r.Terms.Supplier },
			func(_ *attestation.Statement, a *obligations.BuyerApproval) { a.Commitment = r.Commitment },
			func(_ *attestation.Statement, a *obligations.BuyerApproval) { a.Advance = sdkmath.NewInt(Advance - 1) },
			func(_ *attestation.Statement, a *obligations.BuyerApproval) { a.Face = sdkmath.NewInt(Face + 1) },
			func(_ *attestation.Statement, a *obligations.BuyerApproval) { a.SettlementDenom = Denom2 },
			func(_ *attestation.Statement, a *obligations.BuyerApproval) { a.Obligation = r.Obligation },
			func(s *attestation.Statement, _ *obligations.BuyerApproval) { s.Subject = r.Obligation },
		} {
			a := obligations.BuyerApproval{Obligation: "trade/R2", Commitment: commitment, Supplier: terms.Supplier, SettlementDenom: Denom, Face: terms.Face, Advance: terms.Advance}
			s := r.ApprovalStatement("trade/R2", terms, commitment, "bad-"+string(rune('a'+i)))
			edit(&s, &a)
			s.Claims = BuyerApprovalClaim(a)
			sub, err := Try[attestation.MsgSubmitAttestationResponse](c, r.Relay("stranger", s, r.BuyerKey))
			if err == nil {
				bRefused(c, approve("trade/R2", sub.Id), nil, "edit %d", i)
			}
		}
		// The servicer is not the buyer, whatever it may attest.
		c.OK(r.RegisterIssuer("trade/other", "mallory", NewKey("other-1"), []string{SchemaApproval}, []string{"trade/*"}))
		s := r.ApprovalStatement("trade/R2", terms, commitment, "forged")
		s.Issuer = "trade/other"
		bRefused(c, approve("trade/R2", r.Attest(s, NewKey("other-1"))), nil, "another issuer approved")
	})
	c.Fork(t, "a rotated key's approval still funds", func(t *testing.T, c *Chain) {
		r := r.With(c)
		c.NextBlock(1)
		c.OK(&attestation.MsgRotateKey{Signer: c.Actor("buyer").String(), Issuer: r.Issuer, NewKey: NewKey("buyer-2").Record(), RetireKeyId: r.BuyerKey.ID})
		c.Fails(r.Relay("stranger", r.ApprovalStatement("trade/R2", terms, commitment, "late"), r.BuyerKey), nil)
		c.NextBlock(1)
		r.Fund()
		r.RequirePaidOnce()
	})
	c.Fork(t, "terms cannot be opened again", func(t *testing.T, c *Chain) {
		bRefused(c, &obligations.MsgOpenObligation{Signer: r.Terms.Servicer, Id: r.Obligation, Terms: terms}, nil)
		bRefused(c, &obligations.MsgOpenObligation{Signer: c.Actor("mallory").String(), Id: "trade/R3", Terms: terms}, pledgeway.ErrUnauthorized)
	})
}

// OB1, B05: the approval is revoked, or lapses, between enqueue and execution.
func TestOB1_ApprovalGoneBeforeFunding(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	bSubmit(r, "n1")
	bEnqueue(r, "pay", "f1")
	c.Fork(t, "revoked", func(t *testing.T, c *Chain) {
		r := r.With(c)
		c.NextBlock(1)
		c.OK(bRevoke(c, "buyer", r.Approval))
		money := bSnap(c)
		cmd := r.Execute("pay")
		require.NotEqual(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, cmd.State)
		bRefused(c, bFill(c, "worker", r.Intent, "direct", Advance), nil)
		bUnmoved(c, money)
		require.Zero(t, c.Balance(c.Actor("supplier"), Denom))
		require.EqualValues(t, Advance, r.GetIntent().Intent.Remaining.Int64())
		require.EqualValues(t, Advance, r.GetReservation(r.Reservation).Remaining.Int64())
		c.OK(bCancelIntent(r))
		c.OK(bReleaseMsg(r))
		require.Equal(t, [3]int64{Advance, Advance, 0}, r.GetAvailable())
	})
	c.Fork(t, "signed with a key that was compromised by then", func(t *testing.T, c *Chain) {
		r := r.With(c)
		at := c.Height()
		c.NextBlock(1)
		c.OK(&attestation.MsgReportKey{Signer: c.Actor("issuer-recovery").String(), Issuer: r.Issuer, KeyId: r.BuyerKey.ID, CompromisedHeight: at})
		money := bSnap(c)
		require.NotEqual(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, r.Execute("pay").State)
		bUnmoved(c, money)
	})
	c.Fork(t, "expired", func(t *testing.T, c *Chain) {
		n := bOnlyOpen(r.With(c), "short")
		s := n.ApprovalStatement(n.Obligation, n.Terms, n.Commitment, "short")
		s.Expires = c.In(5)
		n.Approval = n.Attest(s, n.BuyerKey)
		c.OK(&obligations.MsgApprove{Signer: c.Actor("stranger").String(), Obligation: n.Obligation, AttestationId: n.Approval})
		c.OK(bDepositMsg(c, "funder", "d", n.Vault, Advance), bReserveMsg(n, n.Reservation, Advance))
		bSubmit(n, "n2")
		bEnqueue(n, "pay-short", "f1")
		c.NextBlock(5)
		money := bSnap(c)
		require.NotEqual(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, n.Execute("pay-short").State)
		bUnmoved(c, money)
	})
}

// bOnlyOpen opens a copy of R1 without an approval.
func bOnlyOpen(r *R1, name string) *R1 {
	n := *r
	n.Obligation, n.Reservation, n.Intent, n.Approval = "trade/"+name, "fund/"+name, "", ""
	n.Commitment = n.Open(n.Obligation, n.Terms)
	return &n
}

// OB2 and B06: 100,000 cleared, then 60,000 and 40,000 remitted.
func TestOB2_PartialProceeds(t *testing.T) {
	bEach(t, func(t *testing.T) *R1 {
		r := NewR1(New(t))
		r.Fund()
		return r
	}, func(t *testing.T, r *R1) {
		c, start := r.Chain, bSnap(r.Chain)
		receipt := bReceipt(r, "bank-1", Face)
		require.Zero(t, bCollect(r, "c1", receipt, bAlloc(r.Obligation, Face)))
		c.RequireEvent("CollectionAllocated", r.Obligation)
		bUnmoved(c, start)
		require.Equal(t, [3]int64{Face, Face, 0}, bTotals(c, r.Obligation))
		due, paid := bTiers(c, r.Obligation)
		require.Equal(t, []int64{Face}, due)
		require.Equal(t, []int64{0}, paid)
		bRefused(c, bClose(c, "servicer", r.Obligation), nil, "closed with nothing remitted")

		tx1 := bTransfer(c, "t1", "funder", 60_000)
		bMoved(c, start, map[string]int64{"servicer": -60_000, "funder": 60_000})
		require.Equal(t, [3]int64{Face, Face, 0}, bTotals(c, r.Obligation), "a transfer counted before it was recorded")
		res := bRemit(c, "m1", tx1, bAlloc(r.Obligation, 60_000))
		c.RequireEvent("ProceedsRemitted", r.Obligation)
		require.Empty(t, res.Closed)
		require.Zero(t, res.Unallocated.Int64())
		require.Equal(t, [3]int64{Face, Face, 60_000}, bTotals(c, r.Obligation))
		require.Equal(t, bFundedState, bOb(c, r.Obligation).State)
		due, paid = bTiers(c, r.Obligation)
		require.EqualValues(t, 40_000, due[0]-paid[0])
		bRefused(c, bClose(c, "servicer", r.Obligation), nil, "closed with 40,000 open")

		// New command IDs do not make used sources new.
		bRefused(c, r.CollectMsg("c2", receipt, bAlloc(r.Obligation, 1)), pledgeway.ErrInsufficient)
		bRefused(c, bRemitMsg(c, "m2", tx1, bAlloc(r.Obligation, 1)), pledgeway.ErrInsufficient)
		wrong := bTransfer(c, "t-wrong", "supplier", 40_000)
		bRefused(c, bRemitMsg(c, "m2", wrong, bAlloc(r.Obligation, 40_000)), nil, "a payment to the supplier satisfied the funder")
		require.EqualValues(t, 40_000, bUse(c, wrong).Unallocated.Int64())
		bRefused(c, bRemitMsg(c, "m2", "no-such-transfer", bAlloc(r.Obligation, 40_000)), nil)
		c.Restart()

		tx2 := bTransfer(c, "t2", "funder", 40_000)
		res = bRemit(c, "m2", tx2, bAlloc(r.Obligation, 40_000))
		require.Equal(t, []string{r.Obligation}, res.Closed)
		c.RequireEvent("ObligationClosed", r.Obligation)
		o := bOb(c, r.Obligation)
		require.Equal(t, bClosedState, o.State)
		require.Equal(t, c.Height(), o.ClosedHeight)
		moved := map[string]int64{"servicer": -140_000, "funder": 100_000, "supplier": 40_000}
		bMoved(c, start, moved)

		// Exact retries answer as they did, and closure happens once.
		require.Equal(t, res, bRemit(c, "m2", tx2, bAlloc(r.Obligation, 40_000)))
		require.Zero(t, bCollect(r, "c1", receipt, bAlloc(r.Obligation, Face)))
		require.Equal(t, tx1, bTransfer(c, "t1", "funder", 60_000))
		bMoved(c, start, moved)
		bRefused(c, bClose(c, "servicer", r.Obligation), nil)
		j := bJournal(c, r.Obligation)
		n, total := bCount(j, obligations.EntryKind_ENTRY_KIND_COLLECTED)
		require.Equal(t, 1, n)
		require.EqualValues(t, Face, total)
		n, total = bCount(j, obligations.EntryKind_ENTRY_KIND_REMITTED)
		require.Equal(t, 2, n)
		require.EqualValues(t, Face, total)
		n, _ = bCount(j, obligations.EntryKind_ENTRY_KIND_CLOSED)
		require.Equal(t, 1, n)
	})
}

// OB2: one receipt is split between two obligations and never beyond itself.
func TestOB2_SplitReceipt(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	r.Fund()
	r2 := bFunded(r, "R2", "supplier2", 50_000, 47_500, nil)
	receipt := bReceipt(r, "batch", 120_000)
	bRefused(c, r.CollectMsg("c0", receipt, bAlloc(r.Obligation, Face), bAlloc(r2.Obligation, 20_001)), nil)
	require.EqualValues(t, 30_000, bCollect(r, "c1", receipt, bAlloc(r.Obligation, 70_000), bAlloc(r2.Obligation, 20_000)))
	use := bUse(c, receipt)
	require.EqualValues(t, 30_000, use.Unallocated.Int64())
	require.EqualValues(t, 120_000, use.Use.Total.Int64())
	bRefused(c, r.CollectMsg("c2", receipt, bAlloc(r.Obligation, 30_000), bAlloc(r2.Obligation, 1)), nil)
	bRefused(c, r.CollectMsg("c2", receipt, bAlloc(r2.Obligation, 30_001)), nil)
	require.Zero(t, bCollect(r, "c2", receipt, bAlloc(r.Obligation, 30_000)))
	bRefused(c, r.CollectMsg("c3", receipt, bAlloc(r2.Obligation, 1)), nil)
	require.EqualValues(t, 100_000, bTotals(c, r.Obligation)[1])
	require.EqualValues(t, 20_000, bTotals(c, r2.Obligation)[1])

	// One transfer settles both, once.
	before := bSnap(c)
	tx := bTransfer(c, "t", "funder", 120_000)
	bRefused(c, bRemitMsg(c, "m0", tx, bAlloc(r.Obligation, 100_000), bAlloc(r2.Obligation, 20_001)), nil)
	res := bRemit(c, "m1", tx, bAlloc(r.Obligation, 100_000), bAlloc(r2.Obligation, 20_000))
	require.Equal(t, []string{r.Obligation}, res.Closed)
	require.Zero(t, res.Unallocated.Int64())
	bRefused(c, bRemitMsg(c, "m2", tx, bAlloc(r2.Obligation, 1)), nil)
	require.Equal(t, bFundedState, bOb(c, r2.Obligation).State, "R2 has 30,000 still to collect")
	bMoved(c, before, map[string]int64{"servicer": -120_000, "funder": 120_000})
}

// OB2: GetUnallocated reports what is left of a receipt, also when nothing
// was allocated yet.
func TestOB2_UnallocatedReceipt(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	require.EqualValues(t, Face, bUse(c, bReceipt(r, "bank-1", Face)).Unallocated.Int64())
	require.EqualValues(t, 500, bUse(c, bTransfer(c, "t", "funder", 500)).Unallocated.Int64())
}

// The waterfall pays a servicing share, the funder's fixed part and the
// supplier's residual, to the cent.
func TestOB2_Waterfall(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	n := bFunded(r, "W", "supplier2", 99_999, 90_000, func(terms *obligations.Terms) {
		terms.Waterfall = []obligations.Tier{
			{Recipient: terms.Servicer, Bps: 125, Fixed: sdkmath.ZeroInt(), Label: "servicing"},
			{Recipient: terms.Funder, Fixed: sdkmath.NewInt(91_000), Label: "funder"},
			{Recipient: terms.Supplier, Fixed: sdkmath.ZeroInt(), Label: "residual"},
		}
	})
	bCollect(r, "c1", bReceipt(r, "b1", 50_000), bAlloc(n.Obligation, 50_000))
	due, _ := bTiers(c, n.Obligation)
	require.Equal(t, []int64{625, 49_375, 0}, due)
	tx := bTransfer(c, "t0", "supplier2", 10)
	bRefused(c, bRemitMsg(c, "m0", tx, bTierAlloc(n.Obligation, 2, 10)), nil, "the residual was paid before the funder")
	bRefused(c, bRemitMsg(c, "m0", tx, bTierAlloc(n.Obligation, 1, 10)), nil)
	bRefused(c, bRemitMsg(c, "m0", tx, bTierAlloc(n.Obligation, 3, 10)), nil)

	bCollect(r, "c2", bReceipt(r, "b2", 49_999), bAlloc(n.Obligation, 49_999))
	due, _ = bTiers(c, n.Obligation)
	require.EqualValues(t, 99_999, due[0]+due[1]+due[2])
	require.InDelta(t, 1249.9875, due[0], 1)
	require.EqualValues(t, 91_000, due[1])
	for i, to := range []string{"servicer", "funder", "supplier2"} {
		amount := due[i]
		if to == "supplier2" {
			amount -= 10
			require.Empty(t, bRemit(c, "m0", tx, bTierAlloc(n.Obligation, 2, 10)).Closed)
		}
		over := bTransfer(c, "over-"+to, to, amount+1)
		bRefused(c, bRemitMsg(c, "o-"+to, over, bTierAlloc(n.Obligation, uint32(i), amount+1)), nil, "a tier was overpaid")
		res := bRemit(c, "m-"+to, over, bTierAlloc(n.Obligation, uint32(i), amount))
		require.EqualValues(t, 1, res.Unallocated.Int64())
		require.Equal(t, i == 2, len(res.Closed) == 1)
	}
	require.Equal(t, bClosedState, bOb(c, n.Obligation).State)
}

// OB3 and B06: a posted receipt is revoked. The history stays, an exception
// opens, and closing needs the resolver.
func TestOB3_RevokedReceipt(t *testing.T) {
	bEach(t, func(t *testing.T) *R1 {
		r := NewR1(New(t))
		r.Fund()
		r.Collect("bank-1", Face)
		return r
	}, func(t *testing.T, r *R1) {
		c := r.Chain
		receipt := bUseByJournal(r)
		bRemit(c, "m1", bTransfer(c, "t1", "funder", 60_000), bAlloc(r.Obligation, 60_000))
		before, history := bSnap(c), bJournal(c, r.Obligation)
		bRefused(c, bRevoke(c, "mallory", receipt), nil)
		c.OK(bRevoke(c, "servicer", receipt))
		c.RequireEvent("ExceptionOpened", r.Obligation)
		bUnmoved(c, before)
		all, open := bExceptions(c, r.Obligation)
		require.Equal(t, 1, open)
		require.Equal(t, "receipt_revoked", all[0].Kind)
		require.Equal(t, receipt, all[0].Reference)
		after := bJournal(c, r.Obligation)
		require.Equal(t, history, after[:len(history)], "the original postings changed")
		require.True(t, bUse(c, receipt).Use.Superseded)

		// Paying the rest does not close it while the exception is open.
		tx := bTransfer(c, "t2", "funder", 40_000)
		if res, err := Try[obligations.MsgRecordRemittanceResponse](c, bRemitMsg(c, "m2", tx, bAlloc(r.Obligation, 40_000))); err == nil {
			require.Empty(t, res.Closed)
		}
		for _, who := range []string{"servicer", "resolver"} {
			bRefused(c, bClose(c, who, r.Obligation), nil)
		}
		for _, who := range []string{"servicer", "funder", "supplier", "buyer", "mallory"} {
			bRefused(c, bResolve(c, who, "s1", all[0].Id, true), pledgeway.ErrUnauthorized, who)
		}
		c.Restart()

		c.OK(bResolve(c, "resolver", "s1", all[0].Id, true))
		require.EqualValues(t, 0, bTotals(c, r.Obligation)[1])
		n, total := bCount(bJournal(c, r.Obligation), obligations.EntryKind_ENTRY_KIND_REVERSED)
		require.Equal(t, 1, n)
		require.EqualValues(t, -Face, total)
		j := bJournal(c, r.Obligation)
		require.Equal(t, history, j[:len(history)])
		c.OK(bResolve(c, "resolver", "s1", all[0].Id, true)) // an exact retry
		require.Equal(t, j, bJournal(c, r.Obligation))
		bRefused(c, bResolve(c, "resolver", "s2", all[0].Id, true), nil, "reversed twice")
		bRefused(c, bClose(c, "servicer", r.Obligation), nil, "closed with nothing collected")
		bRefused(c, r.CollectMsg("c9", receipt, bAlloc(r.Obligation, 1)), nil, "a revoked receipt was posted")

		// The bank confirms the money under a new record: now it can close.
		bCollect(r, "c2", bReceipt(r, "bank-2", Face), bAlloc(r.Obligation, Face))
		due, paid := bTiers(c, r.Obligation)
		require.EqualValues(t, Face, due[0])
		if left := due[0] - paid[0]; left > 0 {
			bRemit(c, "m3", tx, bAlloc(r.Obligation, left))
		}
		// Reversing under a remittance that had been paid left an exception
		// of its own, which the resolver settles too.
		all, _ = bExceptions(c, r.Obligation)
		for i, e := range all {
			if e.State == obligations.ExceptionState_EXCEPTION_STATE_OPEN {
				bRefused(c, bClose(c, "servicer", r.Obligation), nil)
				c.OK(bResolve(c, "resolver", fmt.Sprintf("s-end-%d", i), e.Id, false))
			}
		}
		if bOb(c, r.Obligation).State != bClosedState {
			c.OK(bClose(c, "servicer", r.Obligation))
		}
		_, open = bExceptions(c, r.Obligation)
		require.Zero(t, open)
		bMoved(c, before, map[string]int64{"servicer": -40_000, "funder": 40_000})
	})
}

// bUseByJournal finds the receipt behind the obligation's first collection.
func bUseByJournal(r *R1) string {
	for _, e := range bJournal(r.Chain, r.Obligation) {
		if e.Kind == obligations.EntryKind_ENTRY_KIND_COLLECTED {
			return e.Reference
		}
	}
	r.t.Fatal("no collection in the journal")
	return ""
}

// OB3: an approval revoked after funding leaves the bank transfer and opens
// an exception.
func TestOB3_ApprovalRevokedAfterFunding(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	r.Fund()
	before, history := bSnap(c), bJournal(c, r.Obligation)
	c.OK(bRevoke(c, "buyer", r.Approval))
	bUnmoved(c, before)
	all, open := bExceptions(c, r.Obligation)
	require.Equal(t, 1, open)
	require.Equal(t, "approval_revoked", all[0].Kind)
	o := bOb(c, r.Obligation)
	require.Equal(t, bFundedState, o.State)
	require.NotNil(t, o.Funding)
	require.Equal(t, history, bJournal(c, r.Obligation)[:len(history)])

	r.Collect("bank-1", Face)
	res := bRemit(c, "m", bTransfer(c, "t", "funder", Face), bAlloc(r.Obligation, Face))
	require.Empty(t, res.Closed)
	bRefused(c, bClose(c, "servicer", r.Obligation), nil)
	c.OK(bResolve(c, "resolver", "s", all[0].Id, false))
	if bOb(c, r.Obligation).State != bClosedState {
		c.OK(bClose(c, "servicer", r.Obligation))
	}
}

// OB3: a corrected receipt keeps both versions and opens an exception.
func TestOB3_CorrectedReceipt(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	r.Fund()
	old := r.Collect("bank-1", Face)
	fix := r.ReceiptStatement("bank-1", 90_000)
	fix.Corrects = old
	id := r.Attest(fix, r.ServicerKey)
	require.NotEqual(t, old, id)
	all, open := bExceptions(c, r.Obligation)
	require.Equal(t, 1, open)
	require.Equal(t, "receipt_corrected", all[0].Kind)
	res, err := c.Attestations().Attestation(c.Ctx, &attestation.QueryAttestationRequest{Id: old})
	require.NoError(t, err)
	require.Equal(t, id, res.Attestation.CorrectedBy)
	// Both versions together must never count 190,000 for one bank record.
	_, _ = c.Tx(r.CollectMsg("c2", id, bAlloc(r.Obligation, 90_000)))
	require.LessOrEqual(t, bTotals(c, r.Obligation)[1], int64(Face))
	bRefused(c, bClose(c, "servicer", r.Obligation), nil)
	c.OK(bResolve(c, "resolver", "s", all[0].Id, true))
	if bTotals(c, r.Obligation)[1] == 0 {
		bCollect(r, "c3", id, bAlloc(r.Obligation, 90_000))
	}
	require.EqualValues(t, 90_000, bTotals(c, r.Obligation)[1])
	require.Empty(t, bRemit(c, "m", bTransfer(c, "t", "funder", 90_000), bAlloc(r.Obligation, 90_000)).Closed)

	// The last 10,000 is a credit note, which only the resolver may post.
	bRefused(c, bClose(c, "servicer", r.Obligation), nil)
	bRefused(c, bAdjust(c, "servicer", "a", r.Obligation, "credit_note", 10_000), pledgeway.ErrUnauthorized)
	before := bSnap(c)
	c.OK(bAdjust(c, "resolver", "a", r.Obligation, "credit_note", 10_000))
	c.OK(bAdjust(c, "resolver", "a", r.Obligation, "credit_note", 10_000)) // a retry
	require.EqualValues(t, 10_000, bOb(c, r.Obligation).Adjusted.Int64())
	if bOb(c, r.Obligation).State != bClosedState {
		c.OK(bClose(c, "servicer", r.Obligation))
	}
	bUnmoved(c, before)
}

// OB3: a missed due date by itself changes nothing, and late money counts.
func TestOB3_MissedDueDate(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	r.Fund()
	money, state := bSnap(c), c.State("obligations")
	c.SkipTime(time.Unix(r.Terms.DueUnixTime+86_400, 0).Sub(c.Ctx.BlockTime()))
	c.NextBlock(3)
	bUnmoved(c, money)
	require.Equal(t, state, c.State("obligations"))
	bRefused(c, bClose(c, "servicer", r.Obligation), nil)
	r.Collect("late", Face)
	res := bRemit(c, "m", bTransfer(c, "t", "funder", Face), bAlloc(r.Obligation, Face))
	require.Equal(t, []string{r.Obligation}, res.Closed)
}

// OB3: a dispute by a party blocks closure until the resolver decides.
func TestOB3_Dispute(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	r.Fund()
	dispute := func(who string) *obligations.MsgDispute {
		return &obligations.MsgDispute{Signer: c.Actor(who).String(), Obligation: r.Obligation, Reason: "short delivery"}
	}
	bRefused(c, dispute("mallory"), pledgeway.ErrUnauthorized)
	id := Must[obligations.MsgDisputeResponse](c, dispute("supplier")).ExceptionId
	r.Collect("bank-1", Face)
	require.Empty(t, bRemit(c, "m", bTransfer(c, "t", "funder", Face), bAlloc(r.Obligation, Face)).Closed)
	bRefused(c, bClose(c, "servicer", r.Obligation), nil)
	bRefused(c, bResolve(c, "supplier", "s", id, false), nil)
	before := bSnap(c)
	c.OK(bResolve(c, "resolver", "s", id, false))
	require.EqualValues(t, Face, bTotals(c, r.Obligation)[1], "resolving a dispute reversed a collection")
	if bOb(c, r.Obligation).State != bClosedState {
		c.OK(bClose(c, "resolver", r.Obligation))
	}
	bUnmoved(c, before)
}

// Funding twice: other intents, other reservations, other fill IDs, other
// commands, other publishers' types and all of them in one transaction.
func TestAttack_FundTwice(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	c.OK(bDepositMsg(c, "funder", "extra", r.Vault, 2*Advance))
	bSubmit(r, "n1")
	bEnqueue(r, "pay", "f1")
	bEnqueue(r, "pay-dup", "f1")
	bEnqueue(r, "pay-new-fill", "f2")
	ready := []string{"pay-dup", "pay-new-fill"}

	spare := *r
	spare.Reservation = "fund/spare"
	if _, err := c.Tx(bReserveMsg(&spare, spare.Reservation, Advance)); err == nil {
		res, err := Try[intents.MsgSubmitIntentResponse](c, SignedIntent(c.Actor("erp"), c.Actor("funder"), bFundDoc(&spare, "n2", nil)))
		if err == nil {
			c.OK(bEnqueueMsg(r, "pay-spare", "f1", res.IntentId))
			ready = append(ready, "pay-spare")
		}
	}
	if res, err := Try[intents.MsgSubmitIntentResponse](c, SignedIntent(c.Actor("erp"), c.Actor("funder"), bFundDoc(r, "n3", nil))); err == nil {
		c.OK(bEnqueueMsg(r, "pay-again", "f1", res.IntentId))
		ready = append(ready, "pay-again")
	}
	c.OK(&intents.MsgRegisterType{Publisher: c.Actor("operator").String(), Name: "trade/fund2", Version: 1, Schema: FundSchema, Handler: "obligations.fund", FillRule: intents.FillRule_FILL_RULE_PARTIAL})
	partial := bFundDoc(r, "n4", func(d *intents.IntentDoc, _ *obligations.FundPayload) {
		d.Type, d.Quantity = "trade/fund2", sdkmath.NewInt(2*Advance)
	})
	if res, err := Try[intents.MsgSubmitIntentResponse](c, SignedIntent(c.Actor("erp"), c.Actor("funder"), partial)); err == nil {
		for _, id := range []string{"p1", "p2"} {
			c.OK(bEnqueueMsg(r, id, id, res.IntentId))
			ready = append(ready, id)
		}
	}

	once := map[string]int64{bEscrow: -Advance, "supplier": Advance}
	before := bSnap(c)
	for i := range append([]string{"pay"}, ready...) {
		c.Fork(t, "in any order", func(t *testing.T, c *Chain) {
			r := r.With(c)
			all := append([]string{"pay"}, ready...)
			won := ""
			for j := range all {
				cmd := all[(i+j)%len(all)]
				if r.Execute(cmd).State == topics.CommandState_COMMAND_STATE_SUCCEEDED && won == "" {
					won = cmd
				}
			}
			require.NotEmpty(t, won)
			c.Restart()
			for _, cmd := range all {
				r.Execute(cmd)
			}
			bMoved(c, before, once)
			n, _ := bCount(bJournal(c, r.Obligation), obligations.EntryKind_ENTRY_KIND_FUNDED)
			require.Equal(t, 1, n)
			bSolvent(c, r.Vault)
		})
	}
	c.Fork(t, "all in one transaction", func(t *testing.T, c *Chain) {
		r := r.With(c)
		msgs := []sdk.Msg{r.ExecuteMsg("worker", "pay"), r.ExecuteMsg("worker2", "pay")}
		for _, id := range ready {
			msgs = append(msgs, r.ExecuteMsg("worker", id))
		}
		c.OK(msgs...)
		bMoved(c, before, once)
	})
	c.Fork(t, "a transaction that fails later pays nothing", func(t *testing.T, c *Chain) {
		r := r.With(c)
		_, err := c.Tx(r.ExecuteMsg("worker", "pay"), bWithdrawMsg(c, "mallory", "w", r.Vault, 1, "mallory"))
		require.Error(t, err)
		bUnmoved(c, before)
		require.Equal(t, topics.CommandState_COMMAND_STATE_PENDING, r.Command("pay").State)
		bPaid(r, "pay")
		bMoved(c, before, once)
	})
}

// Redirecting the advance: every field of the signed instruction is checked
// against the obligation, the reservation and the approval.
func TestAttack_RedirectAdvance(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	bad := c.Actor("mallory").String()
	other := bInvoice(r, "R2", "supplier2", Face, Advance, nil)
	c.OK(bDepositMsg(c, "funder", "d2", r.Vault, Advance), bReserveMsg(other, other.Reservation, Advance))
	vault2 := bVault(r, "second", Advance, nil)

	for name, edit := range map[string]func(*intents.IntentDoc, *obligations.FundPayload){
		"supplier":          func(_ *intents.IntentDoc, p *obligations.FundPayload) { p.Supplier = bad },
		"other obligation":  func(_ *intents.IntentDoc, p *obligations.FundPayload) { p.Obligation = other.Obligation },
		"other reservation": func(_ *intents.IntentDoc, p *obligations.FundPayload) { p.Reservation = other.Reservation },
		"other approval":    func(_ *intents.IntentDoc, p *obligations.FundPayload) { p.Approval = other.Approval },
		"other vault":       func(_ *intents.IntentDoc, p *obligations.FundPayload) { p.Vault = vault2 },
		"larger amount":     func(d *intents.IntentDoc, p *obligations.FundPayload) { p.Amount = sdkmath.NewInt(Advance + 1) },
		"smaller amount": func(d *intents.IntentDoc, p *obligations.FundPayload) {
			p.Amount, d.Quantity = sdkmath.NewInt(1), sdkmath.NewInt(1)
		},
		"amount vs quantity": func(d *intents.IntentDoc, _ *obligations.FundPayload) { d.Quantity = sdkmath.NewInt(2 * Advance) },
		"denom":              func(d *intents.IntentDoc, p *obligations.FundPayload) { p.Denom, d.Denom = Denom2, Denom2 },
	} {
		c.Fork(t, name, func(t *testing.T, c *Chain) {
			r := r.With(c)
			doc, before := bFundDoc(r, "bad", edit), bSnap(c)
			res, err := Try[intents.MsgSubmitIntentResponse](c, SignedIntent(c.Actor("erp"), c.Actor("funder"), doc))
			if err == nil {
				_, err = c.Tx(bFill(c, "worker", res.IntentId, "f", doc.Quantity.Int64()))
				require.Error(t, err)
			}
			bUnmoved(c, before)
		})
	}
	c.Fork(t, "signed by someone else", func(t *testing.T, c *Chain) {
		r, before := r.With(c), bSnap(c)
		doc := bFundDoc(r, "bad", func(d *intents.IntentDoc, _ *obligations.FundPayload) { d.Principal = bad })
		if res, err := Try[intents.MsgSubmitIntentResponse](c, SignedIntent(c.Actor("erp"), c.Actor("mallory"), doc)); err == nil {
			c.Fails(bFill(c, "worker", res.IntentId, "f", Advance), nil)
		}
		forged := SignedIntent(c.Actor("erp"), c.Actor("mallory"), bFundDoc(r, "bad", nil))
		bRefused(c, forged, nil, "the funder's name with another key")
		bUnmoved(c, before)
		c.OK(bReleaseMsg(r)) // a stranger's intent must not lock the funder's money
	})
	c.Fork(t, "a changed command body", func(t *testing.T, c *Chain) {
		r := r.With(c)
		bSubmit(r, "n1")
		bEnqueue(r, "pay", "f1")
		bRefused(c, bEnqueueMsg(r, "pay", "f2", r.Intent), pledgeway.ErrConflict)
		bRefused(c, r.ExecuteMsg("mallory", "pay"), pledgeway.ErrUnauthorized)
		bRefused(c, r.ExecuteMsg("supplier", "pay"), pledgeway.ErrUnauthorized)
	})
}

// Freeing a reservation while its payment can still happen, and paying from
// one that was freed.
func TestAttack_ReservationUnderPayment(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	bSubmit(r, "n1")
	bEnqueue(r, "pay", "f1")
	c.Fork(t, "release", func(t *testing.T, c *Chain) {
		r := r.With(c)
		bRefused(c, bReleaseMsg(r), nil)
		c.Restart()
		bRefused(c, bReleaseMsg(r), nil)
		bRefused(c, bWithdrawMsg(c, "funder", "w", r.Vault, 1, "funder"), nil)
		bPaid(r, "pay")
		bRefused(c, bReleaseMsg(r), nil)
	})
	c.Fork(t, "a cancelled command does not free it, a cancelled intent does", func(t *testing.T, c *Chain) {
		r, before := r.With(c), bSnap(c)
		c.OK(&topics.MsgCancelCommand{Signer: c.Actor("erp").String(), Topic: r.Topic, CommandId: "pay"})
		bRefused(c, bReleaseMsg(r), nil)
		c.OK(bCancelIntent(r))
		c.OK(bReleaseMsg(r))
		bRefused(c, bFill(c, "worker", r.Intent, "late", Advance), nil)
		bUnmoved(c, before)
	})
	c.Fork(t, "an intent past its deadline", func(t *testing.T, c *Chain) {
		n := bInvoice(r.With(c), "R2", "supplier2", Face, Advance, nil)
		c.OK(bDepositMsg(c, "funder", "d2", n.Vault, Advance), bReserveMsg(n, n.Reservation, Advance))
		doc := bFundDoc(n, "n2", func(d *intents.IntentDoc, _ *obligations.FundPayload) { d.Deadline = c.In(3) })
		n.Intent = Must[intents.MsgSubmitIntentResponse](c, SignedIntent(c.Actor("erp"), c.Actor("funder"), doc)).IntentId
		bEnqueue(n, "pay-2", "f")
		c.NextBlock(3)
		before := bSnap(c)
		require.NotEqual(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, n.Execute("pay-2").State, "paid at the deadline")
		c.OK(&intents.MsgExpireIntent{Signer: c.Actor("stranger").String(), IntentId: n.Intent})
		c.OK(bReleaseMsg(n))
		bUnmoved(c, before)
		bSolvent(c, n.Vault)
	})
	c.Fork(t, "a reservation past its deadline cannot pay", func(t *testing.T, c *Chain) {
		n := bInvoice(r.With(c), "R2", "supplier2", Face, Advance, nil)
		msg := bReserveMsg(n, n.Reservation, Advance)
		msg.Expires = c.In(3)
		c.OK(bDepositMsg(c, "funder", "d2", n.Vault, Advance), msg)
		if _, err := Try[intents.MsgSubmitIntentResponse](c, SignedIntent(c.Actor("erp"), c.Actor("funder"), bFundDoc(n, "n2", nil))); err != nil {
			return
		}
		n.Intent = IntentID(bFundDoc(n, "n2", nil))
		bEnqueue(n, "pay-2", "f")
		c.NextBlock(3)
		before := bSnap(c)
		require.NotEqual(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, n.Execute("pay-2").State)
		_, _ = c.Tx(&collateral.MsgExpire{Signer: c.Actor("stranger").String(), Reservation: n.Reservation})
		n.Execute("pay-2")
		bUnmoved(c, before)
		bSolvent(c, n.Vault)
	})
	c.Fork(t, "a cancelled obligation is never paid", func(t *testing.T, c *Chain) {
		r, before := r.With(c), bSnap(c)
		cancel := &obligations.MsgCancelObligation{Signer: c.Actor("funder").String(), Obligation: r.Obligation, Reason: "changed our minds"}
		_, err := c.Tx(cancel)
		r.Execute("pay")
		if err == nil {
			bUnmoved(c, before)
		} else {
			bRefused(c, cancel, nil, "a paid obligation was cancelled")
			bMoved(c, before, map[string]int64{bEscrow: -Advance, "supplier": Advance})
		}
	})
	c.Fork(t, "the committed order decides a cancel and a fill", func(t *testing.T, c *Chain) {
		before := bSnap(c)
		c.Fork(t, "fill first", func(t *testing.T, c *Chain) {
			r := r.With(c)
			bPaid(r, "pay")
			bRefused(c, bCancelIntent(r), nil)
			bMoved(c, before, map[string]int64{bEscrow: -Advance, "supplier": Advance})
		})
		c.Fork(t, "cancel first", func(t *testing.T, c *Chain) {
			r := r.With(c)
			bRefused(c, &intents.MsgCancelIntent{Principal: c.Actor("mallory").String(), IntentId: r.Intent}, pledgeway.ErrUnauthorized)
			require.EqualValues(t, Advance, Must[intents.MsgCancelIntentResponse](c, bCancelIntent(r)).Released.Int64())
			bRejected(r, "pay")
		})
	})
}

// Allocating one receipt or one transfer more than once.
func TestAttack_AllocateTwice(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	r.Fund()
	r2 := bFunded(r, "R2", "supplier2", Face, Advance, nil)
	receipt := bReceipt(r, "bank-1", Face)

	c.Fork(t, "inside one message", func(t *testing.T, c *Chain) {
		r := r.With(c)
		for _, allocs := range [][]obligations.Allocation{
			{bAlloc(r.Obligation, 60_000), bAlloc(r.Obligation, 60_000)},
			{bAlloc(r.Obligation, 150_000), bAlloc(r2.Obligation, -50_000)},
			{bAlloc(r.Obligation, 0)},
			{},
			{bAlloc(r.Obligation, Face+1)},
			{bAlloc("trade/none", 1)},
		} {
			bRefused(c, r.CollectMsg("c", receipt, allocs...), nil, "%v", allocs)
		}
		bCollect(r, "c", receipt, bAlloc(r.Obligation, 60_000))
		tx := bTransfer(c, "t", "funder", 50_000)
		for _, allocs := range [][]obligations.Allocation{
			{bAlloc(r.Obligation, 30_000), bAlloc(r.Obligation, 30_000)},
			{bAlloc(r.Obligation, 60_000), bAlloc(r2.Obligation, -10_000)},
			{bAlloc(r.Obligation, 0)},
			{},
			{bAlloc(r2.Obligation, 1)}, // R2 has collected nothing
		} {
			bRefused(c, bRemitMsg(c, "m", tx, allocs...), nil, "%v", allocs)
		}
	})
	c.Fork(t, "a new signature, key or source name for the same record", func(t *testing.T, c *Chain) {
		r := r.With(c)
		bCollect(r, "c", receipt, bAlloc(r.Obligation, Face))
		again := Must[attestation.MsgSubmitAttestationResponse](c, r.Relay("mallory", r.ReceiptStatement("bank-1", Face), r.ServicerKey))
		require.True(t, again.Existing)
		require.Equal(t, receipt, again.Id)
		bRefused(c, r.Relay("stranger", r.ReceiptStatement("bank-1", Face-1), r.ServicerKey), nil)
		c.OK(&attestation.MsgRotateKey{Signer: c.Actor("servicer").String(), Issuer: r.Servicer, NewKey: NewKey("servicer-2").Record()})
		c.NextBlock(1)
		s := r.ReceiptStatement("bank-1", Face)
		if res, err := Try[attestation.MsgSubmitAttestationResponse](c, r.Relay("stranger", s, NewKey("servicer-2"))); err == nil {
			require.Equal(t, receipt, res.Id)
		}
		bRefused(c, r.CollectMsg("c2", receipt, bAlloc(r2.Obligation, 1)), nil)
	})
	c.Fork(t, "by someone who is not the servicer, or of the wrong kind", func(t *testing.T, c *Chain) {
		r := r.With(c)
		msg := r.CollectMsg("c", receipt, bAlloc(r.Obligation, Face))
		msg.Servicer = c.Actor("mallory").String()
		bRefused(c, msg, pledgeway.ErrUnauthorized)
		bRefused(c, r.CollectMsg("c", r.Approval, bAlloc(r.Obligation, 1)), nil, "an approval counted as a receipt")
		euro := r.ReceiptStatement("bank-eur", Face)
		euro.Claims = ReceiptClaim("EUR", Face)
		bRefused(c, r.CollectMsg("c", r.Attest(euro, r.ServicerKey), bAlloc(r.Obligation, 1)), nil)
		bCollect(r, "c", receipt, bAlloc(r.Obligation, Face))
		msg2 := bTransferMsg(c, "servicer", "eur", "funder", Face)
		msg2.Amount.Denom = Denom2
		tx := Must[obligations.MsgTransferResponse](c, msg2).TransferId
		bRefused(c, bRemitMsg(c, "m", tx, bAlloc(r.Obligation, Face)), nil, "another asset satisfied the remittance")
		tx = bTransfer(c, "ok", "funder", Face)
		stranger := bRemitMsg(c, "m", tx, bAlloc(r.Obligation, Face))
		stranger.Servicer = c.Actor("mallory").String()
		bRefused(c, stranger, pledgeway.ErrUnauthorized)
	})
	c.Fork(t, "transfers retried after a bank failure", func(t *testing.T, c *Chain) {
		msg := bTransferMsg(c, "servicer", "t", "funder", 10_000)
		c.FreezeSends(Denom, true)
		bRefused(c, msg, nil)
		c.FreezeSends(Denom, false)
		before := bSnap(c)
		id := Must[obligations.MsgTransferResponse](c, msg).TransferId
		c.Restart()
		require.Equal(t, id, Must[obligations.MsgTransferResponse](c, msg).TransferId)
		bMoved(c, before, map[string]int64{"servicer": -10_000, "funder": 10_000})
		msg.Amount = sdk.NewInt64Coin(Denom, 10_001)
		bRefused(c, msg, pledgeway.ErrConflict)
		blocked := bTransferMsg(c, "servicer", "g", "funder", 1)
		blocked.Beneficiary = c.Gov()
		bRefused(c, blocked, nil)
		// The same ID of another payer is another transfer.
		id2 := Must[obligations.MsgTransferResponse](c, bTransferMsg(c, "mallory", "t", "funder", 10_000)).TransferId
		require.NotEqual(t, id, id2)
	})
}

// Closing with money missing.
func TestAttack_CloseShort(t *testing.T) {
	c := New(t)
	r := NewR1(c)

	c.Fork(t, "before it was funded", func(t *testing.T, c *Chain) {
		r := r.With(c)
		id := bReceipt(r, "bank-1", Face)
		if _, err := c.Tx(r.CollectMsg("c", id, bAlloc(r.Obligation, Face))); err == nil {
			_, _ = c.Tx(bRemitMsg(c, "m", bTransfer(c, "t", "funder", Face), bAlloc(r.Obligation, Face)))
		}
		_, _ = c.Tx(bClose(c, "servicer", r.Obligation))
		require.NotEqual(t, bClosedState, bOb(c, r.Obligation).State, "closed although the supplier was never paid")
	})

	r.Fund()
	c.Fork(t, "remitting without collecting", func(t *testing.T, c *Chain) {
		_, _ = c.Tx(bRemitMsg(c, "m", bTransfer(c, "t", "funder", Face), bAlloc(r.Obligation, Face)))
		_, _ = c.Tx(bClose(c, "servicer", r.Obligation))
		require.NotEqual(t, bClosedState, bOb(c, r.Obligation).State)
	})
	c.Fork(t, "a write-off by anyone but the resolver", func(t *testing.T, c *Chain) {
		for _, who := range []string{"servicer", "supplier", "funder", "buyer", "mallory"} {
			bRefused(c, bAdjust(c, who, "a", r.Obligation, "write_off", Face), pledgeway.ErrUnauthorized, who)
		}
		bRefused(c, bAdjust(c, "resolver", "a", r.Obligation, "gift", 1), nil)
		bRefused(c, bAdjust(c, "resolver", "a", r.Obligation, "write_off", 0), nil)
		bRefused(c, bAdjust(c, "resolver", "a", r.Obligation, "write_off", Face+1), nil)
	})
	c.Fork(t, "a write-off below what was collected", func(t *testing.T, c *Chain) {
		r := r.With(c)
		r.Collect("bank-1", 70_000)
		bRefused(c, bAdjust(c, "resolver", "a", r.Obligation, "write_off", 30_001), nil)
		c.OK(bAdjust(c, "resolver", "a", r.Obligation, "write_off", 30_000))
		for _, who := range []string{"servicer", "resolver"} {
			bRefused(c, bClose(c, who, r.Obligation), nil, "closed while 70,000 is owed to the funder")
		}
		res := bRemit(c, "m", bTransfer(c, "t", "funder", 70_000), bAlloc(r.Obligation, 70_000))
		require.Equal(t, []string{r.Obligation}, res.Closed)
	})
	c.Fork(t, "a full write-off closes on request, and only then", func(t *testing.T, c *Chain) {
		before := bSnap(c)
		c.OK(bAdjust(c, "resolver", "a", r.Obligation, "write_off", Face))
		bRefused(c, bClose(c, "mallory", r.Obligation), pledgeway.ErrUnauthorized)
		if bOb(c, r.Obligation).State != bClosedState {
			c.OK(bClose(c, "resolver", r.Obligation))
		}
		bUnmoved(c, before)
	})
	c.Fork(t, "a receipt revoked just before the last remittance", func(t *testing.T, c *Chain) {
		r := r.With(c)
		id := r.Collect("bank-1", Face)
		tx := bTransfer(c, "t", "funder", Face)
		c.OK(bRevoke(c, "servicer", id))
		_, _ = c.Tx(bRemitMsg(c, "m", tx, bAlloc(r.Obligation, Face)))
		require.NotEqual(t, bClosedState, bOb(c, r.Obligation).State)
		bRefused(c, bClose(c, "servicer", r.Obligation), nil)
	})
	c.Fork(t, "a revocation after closing is still reported", func(t *testing.T, c *Chain) {
		r := r.With(c)
		id := r.Collect("bank-1", Face)
		bRemit(c, "m", bTransfer(c, "t", "funder", Face), bAlloc(r.Obligation, Face))
		before, history := bSnap(c), bJournal(c, r.Obligation)
		c.OK(bRevoke(c, "servicer", id))
		bUnmoved(c, before)
		_, open := bExceptions(c, r.Obligation)
		require.Equal(t, 1, open)
		require.Equal(t, history, bJournal(c, r.Obligation)[:len(history)])
	})
}

// A claim in another currency needs a conversion record, and one conversion
// backs one collection.
func TestAttack_Conversion(t *testing.T) {
	c := New(t)
	r := NewR1(c)
	euro := func(terms *obligations.Terms) { terms.Currency, terms.SameUnit = "EUR", false }
	a := bFunded(r, "E1", "supplier", Face, Advance, euro)
	b := bFunded(r, "E2", "supplier2", Face, Advance, euro)
	receipt := func(source string) string {
		s := r.ReceiptStatement(source, Face)
		s.Subject, s.Claims = a.Obligation, ReceiptClaim("EUR", Face)
		return r.Attest(s, r.ServicerKey)
	}
	convert := func(source string, edit func(*obligations.ConversionRecord)) string {
		rec := obligations.ConversionRecord{Currency: "EUR", CurrencyAmount: sdkmath.NewInt(Face), Denom: Denom, DenomAmount: sdkmath.NewInt(108_000), Fee: sdkmath.NewInt(2_000)}
		if edit != nil {
			edit(&rec)
		}
		s := r.ReceiptStatement(source, Face)
		s.Schema, s.Subject, s.Claims = SchemaConversion, a.Obligation, ConversionClaim(rec)
		return r.Attest(s, r.ServicerKey)
	}
	with := func(ob, conversion string, settled int64) obligations.Allocation {
		return obligations.Allocation{Obligation: ob, Amount: sdkmath.NewInt(Face), SettlementAmount: sdkmath.NewInt(settled), Conversion: conversion}
	}
	first, second := receipt("eur-1"), receipt("eur-2")
	conv := convert("fx-1", nil)
	bRefused(c, r.CollectMsg("c", first, bAlloc(a.Obligation, Face)), nil, "no conversion")
	bRefused(c, r.CollectMsg("c", first, with(a.Obligation, conv, 107_999)), nil, "less than the record says")
	bRefused(c, r.CollectMsg("c", first, with(a.Obligation, conv, 110_000)), nil, "the fee was not deducted")
	bRefused(c, r.CollectMsg("c", first, with(a.Obligation, r.Approval, 108_000)), nil, "an approval as a conversion")
	bad := convert("fx-2", func(rec *obligations.ConversionRecord) { rec.Denom = Denom2 })
	bRefused(c, r.CollectMsg("c", first, with(a.Obligation, bad, 108_000)), nil)
	bad = convert("fx-3", func(rec *obligations.ConversionRecord) { rec.Currency = "USD" })
	bRefused(c, r.CollectMsg("c", first, with(a.Obligation, bad, 108_000)), nil)

	bCollect(r, "c1", first, with(a.Obligation, conv, 108_000))
	require.Equal(t, [3]int64{Face, 108_000, 0}, bTotals(c, a.Obligation))
	bRefused(c, r.CollectMsg("c2", second, with(b.Obligation, conv, 108_000)), nil, "one conversion backed two collections")
	res := bRemit(c, "m", bTransfer(c, "t", "funder", 108_000), bAlloc(a.Obligation, 108_000))
	require.Equal(t, []string{a.Obligation}, res.Closed)
}
