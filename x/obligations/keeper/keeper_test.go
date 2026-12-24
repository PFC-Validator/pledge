package keeper_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/stretchr/testify/require"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

const (
	proposed  = types.ObligationState_OBLIGATION_STATE_PROPOSED
	approved  = types.ObligationState_OBLIGATION_STATE_APPROVED
	funded    = types.ObligationState_OBLIGATION_STATE_FUNDED
	closed    = types.ObligationState_OBLIGATION_STATE_CLOSED
	cancelled = types.ObligationState_OBLIGATION_STATE_CANCELLED
)

// The shared fixture: 95,000 advanced on 100,000, all of it cleared, then
// 60,000 and 40,000 remitted.
func TestSharedFixture(t *testing.T) {
	f := newFixture(t)
	f.funded(r1)
	require.Equal(t, int64(95_000), f.has(supplier))
	require.Equal(t, "collateral", f.get(r1).Funding.Module)

	receipt := f.receipt(100_000)
	require.NoError(t, f.collect(receipt, to(r1, 100_000)))
	require.Zero(t, f.has(funder), "clearing moves no money")
	require.Equal(t, int64(10_000_000), f.has(servicer))
	res, err := f.query.Obligation(f.ctx, &types.QueryObligationRequest{Id: r1})
	require.NoError(t, err)
	require.Equal(t, "100000 0", res.Tiers[0].Due.String()+" "+res.Tiers[0].Paid.String())

	done, err := f.remit(f.send(funder, 60_000), to(r1, 60_000))
	require.NoError(t, err)
	require.Empty(t, done)
	requireState(t, f, r1, funded)
	require.ErrorIs(t, f.collect(receipt, to(r1, 1)), pledgeway.ErrInsufficient)

	last := f.send(funder, 40_000)
	done, err = f.remit(last, to(r1, 40_000))
	require.NoError(t, err)
	require.Equal(t, []string{r1}, done)
	requireState(t, f, r1, closed)
	require.Equal(t, int64(100_000), f.has(funder))
	_, err = f.remit(last, to(r1, 1))
	require.Error(t, err)
	_, err = f.msgs.Close(f.ctx, &types.MsgClose{Signer: servicer, Obligation: r1})
	require.ErrorIs(t, err, pledgeway.ErrState)

	var kinds []types.EntryKind
	for _, e := range f.journal(r1) {
		kinds = append(kinds, e.Kind)
	}
	require.Equal(t, []types.EntryKind{
		types.EntryKind_ENTRY_KIND_OPENED, types.EntryKind_ENTRY_KIND_APPROVED, types.EntryKind_ENTRY_KIND_FUNDED, types.EntryKind_ENTRY_KIND_COLLECTED,
		types.EntryKind_ENTRY_KIND_REMITTED, types.EntryKind_ENTRY_KIND_REMITTED, types.EntryKind_ENTRY_KIND_CLOSED,
	}, kinds)
	f.check()
}

func TestOpen(t *testing.T) {
	f := newFixture(t)
	open := func(signer, id string, change ...func(*types.Terms)) ([]byte, error) {
		res, err := f.msgs.OpenObligation(f.ctx, &types.MsgOpenObligation{Signer: signer, Id: id, Terms: terms(change...)})
		if err != nil {
			return nil, err
		}
		return res.Commitment, nil
	}
	first, err := open(supplier, r1)
	require.NoError(t, err)
	res, err := f.query.Commitment(f.ctx, &types.QueryCommitmentRequest{Id: r1, Terms: terms()})
	require.NoError(t, err)
	require.Equal(t, first, res.Commitment)

	again, err := open(supplier, r1)
	require.NoError(t, err)
	require.Equal(t, first, again)
	require.Len(t, f.journal(r1), 1)
	_, err = open(supplier, r1, func(t *types.Terms) { t.Advance = sdkmath.NewInt(94_999) })
	require.ErrorIs(t, err, pledgeway.ErrConflict)
	_, err = open(funder, r1)
	require.ErrorIs(t, err, pledgeway.ErrConflict)

	for name, c := range map[string]struct {
		signer, id string
		change     func(*types.Terms)
	}{
		"a stranger":            {stranger, r2, func(*types.Terms) {}},
		"the resolver":          {resolver, r2, func(*types.Terms) {}},
		"a bad ID":              {supplier, "R2", func(*types.Terms) {}},
		"an unknown issuer":     {supplier, r2, func(t *types.Terms) { t.BuyerIssuer = "ns/nobody" }},
		"an unfit buyer issuer": {supplier, r2, func(t *types.Terms) { t.BuyerIssuer = "ns/bank" }},
		"an unfit servicer":     {supplier, r2, func(t *types.Terms) { t.ServicerIssuer = "ns/buyer" }},
		"another namespace":     {supplier, "other/R2", func(t *types.Terms) { t.BuyerIssuer, t.ServicerIssuer = "other/buyer", "other/bank" }},
		"a blocked recipient":   {supplier, r2, func(t *types.Terms) { t.Waterfall[0].Recipient = blocked }},
		"the pool as supplier":  {funder, r2, func(t *types.Terms) { t.Supplier = pool }},
		"too many tiers": {supplier, r2, func(t *types.Terms) {
			for range 8 {
				t.Waterfall = append([]types.Tier{{Recipient: funder, Bps: 1}}, t.Waterfall...)
			}
		}},
	} {
		_, err := open(c.signer, c.id, c.change)
		require.Error(t, err, name)
	}

	p := types.DefaultParams()
	p.ServicingFeeBps, p.ServicingFeeRecipient = 50, treasury
	_, err = f.msgs.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: stranger, Params: p})
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)
	_, err = f.msgs.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: authority, Params: p})
	require.NoError(t, err)
	_, err = open(supplier, r2)
	require.ErrorContains(t, err, "servicing fee")
	_, err = open(supplier, r2, func(t *types.Terms) {
		t.Waterfall = []types.Tier{{Recipient: treasury, Bps: 50}, {Recipient: funder}}
	})
	require.NoError(t, err)
	_, err = open(supplier, r1)
	require.NoError(t, err, "a retry is judged by the terms it had")
	f.check()
}

func TestApprove(t *testing.T) {
	f := newFixture(t)
	f.open(r1)
	f.open(r2)
	approve := func(id, a string) error {
		_, err := f.msgs.Approve(f.ctx, &types.MsgApprove{Signer: stranger, Obligation: id, AttestationId: a})
		return err
	}
	claim := func(c types.BuyerApproval) func(*types.BuyerApproval) { return func(x *types.BuyerApproval) { *x = c } }
	good := types.BuyerApproval{Obligation: r1, Commitment: f.get(r1).Commitment, Supplier: supplier, SettlementDenom: denom, Face: sdkmath.NewInt(100_000), Advance: sdkmath.NewInt(95_000)}
	bad := map[string]string{"for another obligation": f.approval(r2)}
	for name, change := range map[string]func(*types.BuyerApproval){
		"obligation": func(c *types.BuyerApproval) { c.Obligation = r2 }, "commitment": func(c *types.BuyerApproval) { c.Commitment = f.get(r2).Commitment },
		"payee": func(c *types.BuyerApproval) { c.Supplier = stranger }, "denom": func(c *types.BuyerApproval) { c.SettlementDenom = "uother" },
		"face": func(c *types.BuyerApproval) { c.Face = sdkmath.NewInt(100_001) }, "advance": func(c *types.BuyerApproval) { c.Advance = sdkmath.NewInt(1) },
	} {
		c := good
		change(&c)
		bad[name] = f.approval(r1, claim(c))
	}
	bad["subject"] = f.attest("ns/buyer", types.SchemaBuyerApproval, r2, "", &good)
	bad["issuer"] = f.attest("ns/bank", types.SchemaBuyerApproval, r1, "", &good)
	bad["schema"] = f.attest("ns/buyer", types.SchemaClearedReceipt, r1, "", &good)
	bad["audience"] = f.attest("ns/buyer", types.SchemaBuyerApproval, r1, "", &good, func(s *attestation.Statement) { s.Audience = "other" })
	bad["encoding"] = f.attest("ns/buyer", types.SchemaBuyerApproval, r1, "", &good, func(s *attestation.Statement) { s.Claims = append(s.Claims, 0x78, 1) })
	bad["expired"] = f.attest("ns/buyer", types.SchemaBuyerApproval, r1, "", &good, func(s *attestation.Statement) { s.Expires.Height = 10 })
	bad["revoked"] = f.approval(r1)
	f.w.invalid[bad["revoked"]] = attestation.ReasonRevoked
	for name, a := range bad {
		require.ErrorIs(t, approve(r1, a), pledgeway.ErrEvidence, name)
	}
	require.Error(t, approve(r1, "not-an-id"))
	requireState(t, f, r1, proposed)

	a := f.attest("ns/buyer", types.SchemaBuyerApproval, r1, "", &good, func(s *attestation.Statement) { s.Expires.Height = 12 })
	require.NoError(t, approve(r1, a))
	require.NoError(t, approve(r1, a))
	require.Len(t, f.journal(r1), 2)
	require.ErrorIs(t, approve(r1, f.approval(r1)), pledgeway.ErrState)

	// An expired approval cannot fund, and a new one replaces it.
	i := f.intent(r1)
	require.NoError(t, f.k.FundHandler().Open(f.ctx, i))
	f.ctx = f.ctx.WithBlockHeight(12)
	requireErr(t, f.fill(i), pledgeway.ErrEvidence, true)
	require.NoError(t, approve(r1, f.approval(r1)))
	i = f.intent(r1)
	require.NoError(t, f.fill(i))
	f.check()
}

func TestFundOnce(t *testing.T) {
	f := newFixture(t)
	f.open(r1)
	h := f.k.FundHandler()
	require.Error(t, h.Open(f.ctx, f.intent(r1)), "not approved")
	f.approve(r1)

	for name, change := range map[string]func(*intents.IntentDoc, *types.FundPayload){
		"principal": func(d *intents.IntentDoc, _ *types.FundPayload) { d.Principal = stranger },
		"quantity":  func(d *intents.IntentDoc, _ *types.FundPayload) { d.Quantity = sdkmath.NewInt(95_001) },
		"denom":     func(d *intents.IntentDoc, _ *types.FundPayload) { d.Denom = "uother" },
		"amount": func(d *intents.IntentDoc, p *types.FundPayload) {
			d.Quantity, p.Amount = sdkmath.NewInt(1), sdkmath.NewInt(1)
		},
		"supplier":    func(_ *intents.IntentDoc, p *types.FundPayload) { p.Supplier = stranger },
		"vault":       func(_ *intents.IntentDoc, p *types.FundPayload) { p.Vault = "ns/other" },
		"reservation": func(_ *intents.IntentDoc, p *types.FundPayload) { p.Reservation = "ns/none" },
		"approval":    func(_ *intents.IntentDoc, p *types.FundPayload) { p.Approval = f.receipt(1) },
		"obligation":  func(_ *intents.IntentDoc, p *types.FundPayload) { p.Obligation = r2 },
	} {
		i := f.intent(r1, change)
		require.Error(t, h.Open(f.ctx, i), name)
		err := f.fill(i)
		require.Error(t, err, name)
		require.True(t, pledgeway.IsTerminal(err), name)
	}
	for name, change := range map[string]func(*collateral.Reservation){
		"purpose": func(r *collateral.Reservation) { r.Purpose = r2 }, "beneficiary": func(r *collateral.Reservation) { r.Beneficiary = stranger },
		"handler": func(r *collateral.Reservation) { r.Handler = expected.HandlerGuarantee }, "remaining": func(r *collateral.Reservation) { r.Remaining = sdkmath.NewInt(94_999) },
		"state": func(r *collateral.Reservation) { r.State = collateral.ReservationState_RESERVATION_STATE_RELEASED },
	} {
		i := f.intent(r1)
		var p types.FundPayload
		require.NoError(t, p.Unmarshal(i.Doc.Payload))
		r, err := f.w.GetReservation(f.ctx, p.Reservation)
		require.NoError(t, err)
		change(&r)
		require.NoError(t, f.w.reservations.Set(f.ctx, r.Id, r))
		require.Error(t, h.Open(f.ctx, i), name)
	}

	one, two := f.intent(r1), f.intent(r1)
	require.NoError(t, h.Open(f.ctx, one))
	require.NoError(t, h.Open(f.ctx, two))
	_, err := h.Fill(f.ctx, one, expected.FillRequest{Quantity: sdkmath.NewInt(1)})
	requireErr(t, err, sdkerrors.ErrInvalidRequest, true)

	// A hold and a failed send change nothing and can be tried again. The
	// handler is called without a cached context, so it must clean up itself.
	before := f.check()
	f.w.hold = true
	_, err = h.Fill(f.ctx, one, expected.FillRequest{Quantity: one.Doc.Quantity})
	requireErr(t, err, pledgeway.ErrHeld, false)
	f.w.hold, f.w.failSends = false, true
	_, err = h.Fill(f.ctx, one, expected.FillRequest{Quantity: one.Doc.Quantity})
	require.ErrorIs(t, err, errSend)
	require.False(t, pledgeway.IsTerminal(err))
	require.Equal(t, before, f.check())
	require.Equal(t, int64(10_000_000), f.has(vault))
	f.w.failSends = false

	// So can a dispute, once it is resolved.
	d, err := f.msgs.Dispute(f.ctx, &types.MsgDispute{Signer: supplier, Obligation: r1, Reason: "wrong invoice"})
	require.NoError(t, err)
	requireErr(t, f.fill(one), pledgeway.ErrState, false)
	require.NoError(t, f.resolve(d.ExceptionId, false))

	require.NoError(t, f.fill(one))
	requireErr(t, f.fill(two), pledgeway.ErrState, true)
	requireErr(t, f.fill(one), pledgeway.ErrState, true)
	require.Equal(t, int64(95_000), f.has(supplier))
	f.check()
}

// A denom's send hook can run any message in the middle of a payment.
func TestSendHookCannotPayAgain(t *testing.T) {
	f := newFixture(t)
	f.open(r1)
	f.approve(r1)
	one, two := f.intent(r1), f.intent(r1)
	h := f.k.FundHandler()
	var inner error
	f.w.onSend = func(ctx sdk.Context) {
		_, inner = h.Fill(ctx, two, expected.FillRequest{Executor: stranger, Quantity: two.Doc.Quantity})
		_, err := f.msgs.Dispute(ctx, &types.MsgDispute{Signer: supplier, Obligation: r1, Reason: "in the middle"})
		require.NoError(t, err)
	}
	require.NoError(t, f.fill(one))
	requireErr(t, inner, pledgeway.ErrState, true)
	require.Equal(t, int64(95_000), f.has(supplier))
	require.Equal(t, uint32(1), f.get(r1).OpenExceptions, "what the hook did is kept")
	require.NotNil(t, f.get(r1).Funding)
	require.Equal(t, f.get(r1).Funding, f.journal(r1)[2].Effect)

	pay := &types.MsgTransfer{Payer: servicer, OperationId: "pay", Beneficiary: funder, Amount: sdk.NewInt64Coin(denom, 9)}
	f.w.onSend = func(ctx sdk.Context) { _, inner = f.msgs.Transfer(ctx, pay) }
	_, err := f.msgs.Transfer(f.ctx, pay)
	require.NoError(t, err)
	require.ErrorIs(t, inner, pledgeway.ErrConflict)
	require.Equal(t, int64(9), f.has(funder))
	f.check()
}

func TestReleaseGuard(t *testing.T) {
	f := newFixture(t)
	f.open(r1)
	f.approve(r1)
	i := f.intent(r1)
	var p types.FundPayload
	require.NoError(t, p.Unmarshal(i.Doc.Payload))
	r := collateral.Reservation{Id: p.Reservation}
	require.NoError(t, f.k.CanRelease(f.ctx, r))
	require.NoError(t, f.k.FundHandler().Open(f.ctx, i))
	require.ErrorIs(t, f.k.CanRelease(f.ctx, r), pledgeway.ErrState)
	require.NoError(t, f.k.CanRelease(f.ctx, collateral.Reservation{Id: p.Reservation + "0"}))
	require.Len(t, f.check().OpenFundings, 1)
	require.NoError(t, f.k.FundHandler().Closed(f.ctx, i))
	require.NoError(t, f.k.CanRelease(f.ctx, r))
}

func TestApprovalRevoked(t *testing.T) {
	f := newFixture(t)
	f.open(r1)
	a := f.approve(r1)
	i := f.intent(r1)
	require.NoError(t, f.k.FundHandler().Open(f.ctx, i))
	f.invalidate(a, attestation.ReasonRevoked)
	requireState(t, f, r1, proposed)
	requireErr(t, f.fill(i), pledgeway.ErrEvidence, true)
	require.Zero(t, f.has(supplier))
	require.Empty(t, f.exceptions(r1))
	f.check()

	// A new approval needs a new instruction: the old one names the old one.
	f.approve(r1)
	requireErr(t, f.fill(i), pledgeway.ErrEvidence, true)
	require.NoError(t, f.fill(f.intent(r1)))

	f.invalidate(f.get(r1).Approval, attestation.ReasonRevoked)
	f.invalidate(f.get(r1).Approval, attestation.ReasonKeyCompromised)
	found := f.exceptions(r1)
	require.Len(t, found, 1)
	require.Equal(t, types.KindApprovalRevoked, found[0].Kind)
	require.Equal(t, int64(95_000), f.has(supplier), "a payment is history")

	require.NoError(t, f.collect(f.receipt(100_000), to(r1, 100_000)))
	done, err := f.remit(f.send(funder, 100_000), to(r1, 100_000))
	require.NoError(t, err)
	require.Empty(t, done, "the exception blocks closing")
	_, err = f.msgs.Close(f.ctx, &types.MsgClose{Signer: servicer, Obligation: r1})
	require.ErrorIs(t, err, pledgeway.ErrState)
	require.Error(t, f.resolve(found[0].Id, true), "there is no collection to reverse")
	require.NoError(t, f.resolve(found[0].Id, false))
	requireState(t, f, r1, closed)
	require.NoError(t, f.k.AttestationInvalidated(f.ctx, attestation.Attestation{Id: "unknown"}, "revoked"))
	f.check()
}

func TestCancel(t *testing.T) {
	f := newFixture(t)
	f.open(r1)
	f.approve(r1)
	i := f.intent(r1)
	require.NoError(t, f.k.FundHandler().Open(f.ctx, i))
	cancel := func(signer, id string) error {
		_, err := f.msgs.CancelObligation(f.ctx, &types.MsgCancelObligation{Signer: signer, Obligation: id, Reason: "withdrawn"})
		return err
	}
	require.ErrorIs(t, cancel(servicer, r1), pledgeway.ErrUnauthorized)
	require.NoError(t, cancel(funder, r1))
	requireState(t, f, r1, cancelled)
	requireErr(t, f.fill(i), pledgeway.ErrState, true)
	f.funded(r2)
	require.ErrorIs(t, cancel(supplier, r2), pledgeway.ErrState)
	f.check()
}

func TestSplitReceiptAndLeftover(t *testing.T) {
	f := newFixture(t)
	f.funded(r1)
	f.funded(r2)
	receipt := f.receipt(150_000)
	require.NoError(t, f.collect(receipt, to(r1, 100_000), to(r2, 30_000)))
	res, err := f.query.Unallocated(f.ctx, &types.QueryUnallocatedRequest{Source: receipt})
	require.NoError(t, err)
	require.Equal(t, "20000", res.Unallocated.String())
	require.ErrorIs(t, f.collect(receipt, to(r2, 20_001)), pledgeway.ErrInsufficient)
	require.ErrorIs(t, f.collect(f.receipt(100_000), to(r1, 1)), pledgeway.ErrInsufficient, "over the face")
	require.ErrorIs(t, f.collect(f.receipt(100_000), to(r2, 40_000), to(r2, 40_000)), pledgeway.ErrInsufficient, "over the face in two parts")
	require.NoError(t, f.collect(receipt, to(r2, 20_000)))
	f.check()
}

func TestCollectionRefusals(t *testing.T) {
	f := newFixture(t)
	f.funded(r1)
	f.open(r2)
	f.funded("ns/otherbank", func(t *types.Terms) { t.ServicerIssuer = "ns/bank2" })
	f.funded("ns/euro", func(t *types.Terms) { t.Currency = "EUR" })
	f.funded("ns/otherservicer", func(t *types.Terms) { t.Servicer = stranger })
	receipt := f.receipt(100_000)
	set := func(change func(*types.Allocation)) types.Allocation { a := to(r1, 10); change(&a); return a }
	for name, a := range map[string][]types.Allocation{
		"nothing": nil, "zero": {to(r1, 0)}, "negative": {to(r1, -1)}, "no amount": {{Obligation: r1}},
		"not funded": {to(r2, 1)}, "unknown": {to("ns/none", 1)}, "another issuer": {to(r1, 1), to("ns/otherbank", 1)},
		"another currency": {to(r1, 1), to("ns/euro", 1)}, "another servicer": {to(r1, 1), to("ns/otherservicer", 1)},
		"a tier":              {set(func(a *types.Allocation) { a.Tier = 1 })},
		"an assigned entry":   {set(func(a *types.Allocation) { a.Entry = 1 })},
		"an assigned reverse": {set(func(a *types.Allocation) { a.ReversedBy = 1 })},
		"a conversion":        {set(func(a *types.Allocation) { a.Conversion = receipt })},
		"too many":            make([]types.Allocation, 501),
	} {
		require.Error(t, f.collect(receipt, a...), name)
	}
	require.ErrorIs(t, f.collect(f.get(r1).Approval, to(r1, 1)), pledgeway.ErrEvidence)
	f.w.invalid[receipt] = attestation.ReasonRevoked
	require.ErrorIs(t, f.collect(receipt, to(r1, 1)), pledgeway.ErrEvidence)
	require.True(t, f.get(r1).Cleared.IsZero())
	f.check()
}

func TestExactRetries(t *testing.T) {
	f := newFixture(t)
	f.funded(r1)
	pay := &types.MsgTransfer{Payer: servicer, OperationId: "pay", Beneficiary: funder, Amount: sdk.NewInt64Coin(denom, 60_000)}
	first, err := f.msgs.Transfer(f.ctx, pay)
	require.NoError(t, err)
	again, err := f.msgs.Transfer(f.ctx, pay)
	require.NoError(t, err)
	require.Equal(t, first, again)
	require.Equal(t, int64(60_000), f.has(funder))
	changed := *pay
	changed.Amount = sdk.NewInt64Coin(denom, 60_001)
	_, err = f.msgs.Transfer(f.ctx, &changed)
	require.ErrorIs(t, err, pledgeway.ErrConflict)

	collect := &types.MsgRecordCollection{Servicer: servicer, OperationId: "collect", AttestationId: f.receipt(60_000), Allocations: []types.Allocation{to(r1, 60_000)}}
	remit := &types.MsgRecordRemittance{Servicer: servicer, OperationId: "remit", TransferId: first.TransferId, Allocations: []types.Allocation{to(r1, 60_000)}}
	for range 2 {
		_, err = f.msgs.RecordCollection(f.ctx, collect)
		require.NoError(t, err)
		_, err = f.msgs.RecordRemittance(f.ctx, remit)
		require.NoError(t, err)
	}
	require.Equal(t, "60000 60000", f.get(r1).Cleared.String()+" "+f.get(r1).Remitted.String())
	other := *remit
	other.OperationId = "remit-again"
	_, err = f.msgs.RecordRemittance(f.ctx, &other)
	require.ErrorIs(t, err, pledgeway.ErrInsufficient)
	f.check()
}

func TestTransferRefusals(t *testing.T) {
	f := newFixture(t)
	send := func(m types.MsgTransfer) error {
		m.OperationId = f.next("send")
		return f.tx(func(ctx sdk.Context) error { _, err := f.msgs.Transfer(ctx, &m); return err })
	}
	good := types.MsgTransfer{Payer: servicer, Beneficiary: funder, Amount: sdk.NewInt64Coin(denom, 5)}
	for name, change := range map[string]func(*types.MsgTransfer){
		"blocked":        func(m *types.MsgTransfer) { m.Beneficiary = blocked },
		"zero":           func(m *types.MsgTransfer) { m.Amount.Amount = sdkmath.ZeroInt() },
		"negative":       func(m *types.MsgTransfer) { m.Amount.Amount = sdkmath.NewInt(-5) },
		"no amount":      func(m *types.MsgTransfer) { m.Amount = sdk.Coin{} },
		"bad denom":      func(m *types.MsgTransfer) { m.Amount.Denom = "!" },
		"over the funds": func(m *types.MsgTransfer) { m.Amount.Amount = sdkmath.NewInt(10_000_001) },
		"bad servicer":   func(m *types.MsgTransfer) { m.Servicer = "x" },
	} {
		m := good
		change(&m)
		require.Error(t, send(m), name)
	}
	f.w.disabled = true
	require.ErrorIs(t, send(good), errSend)
	f.w.disabled, f.w.failSends = false, true
	require.ErrorIs(t, send(good), errSend)
	f.w.failSends = false
	require.Equal(t, int64(10_000_000), f.has(servicer))
	require.Empty(t, f.check().Transfers)
	require.NoError(t, send(good))
}

// The community pool is a ledger. A payment to its account is credited there
// once, and is undone whole when the credit would not be backed.
func TestThePoolIsCredited(t *testing.T) {
	f := newFixture(t)
	p := types.DefaultParams()
	require.Equal(t, pool, p.ServicingFeeRecipient)
	p.ServicingFeeBps = 10
	_, err := f.msgs.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: authority, Params: p})
	require.NoError(t, err)
	f.funded(r1, func(t *types.Terms) { t.Waterfall = []types.Tier{{Recipient: pool, Bps: 10}, {Recipient: funder}} })
	require.NoError(t, f.collect(f.receipt(100_000), to(r1, 100_000)))

	holds := func(amount int64) {
		t.Helper()
		require.Equal(t, amount, f.has(pool), "the account")
		require.Equal(t, amount, f.has(poolLedger), "the ledger")
	}
	msg := &types.MsgTransfer{Payer: servicer, OperationId: "fee", Beneficiary: pool, Amount: sdk.NewInt64Coin(denom, 100)}
	var id string
	send := func(ctx sdk.Context) error {
		res, err := f.msgs.Transfer(ctx, msg)
		if err == nil {
			id = res.TransferId
		}
		return err
	}
	f.w.redirect = true
	require.ErrorContains(t, f.tx(send), "the community pool received 0")
	f.w.redirect, f.w.disabled = false, true
	require.ErrorIs(t, f.tx(send), errSend)
	f.w.disabled = false
	holds(0)
	require.Equal(t, int64(10_000_000), f.has(servicer))
	require.NoError(t, f.tx(send))
	holds(100)
	require.NoError(t, f.tx(send), "an exact retry pays once")
	holds(100)

	_, err = f.remit(f.send(treasury, 100), to(r1, 100))
	require.Error(t, err, "another account's money is not the pool's")
	_, err = f.remit(id, to(r1, 100))
	require.NoError(t, err)
	rest := to(r1, 99_900)
	rest.Tier = 1
	closed, err := f.remit(f.send(funder, 99_900), rest)
	require.NoError(t, err)
	require.Equal(t, []string{r1}, closed)
	holds(100)
	f.check()
}

func TestRemittanceBelongsToItsTier(t *testing.T) {
	f := newFixture(t)
	f.funded(r1, func(t *types.Terms) {
		t.Waterfall = []types.Tier{{Recipient: treasury, Bps: 100}, {Recipient: funder, Fixed: sdkmath.NewInt(97_000)}, {Recipient: supplier}}
	})
	f.funded("ns/stranger", func(t *types.Terms) { t.Servicer = stranger })
	require.NoError(t, f.collect(f.receipt(100_000), to(r1, 100_000)))
	tier := func(n uint32, amount int64) types.Allocation { a := to(r1, amount); a.Tier = n; return a }
	refuse := func(transfer string, a types.Allocation) {
		t.Helper()
		_, err := f.remit(transfer, a)
		require.Error(t, err)
	}
	toSupplier := f.send(supplier, 97_000)
	refuse(toSupplier, tier(1, 97_000)) // the supplier's money never counts as the funder's
	refuse(toSupplier, tier(2, 2_001))  // more than the tier is due
	refuse(toSupplier, tier(3, 1))
	toFunder := f.send(funder, 90_000)
	refuse(toFunder, tier(1, 90_001)) // more than was sent
	conv := tier(1, 1)
	conv.SettlementAmount = sdkmath.OneInt()
	refuse(toFunder, conv)

	// Another servicer with the same funder cannot claim the payment.
	_, err := f.msgs.RecordRemittance(f.ctx, &types.MsgRecordRemittance{Servicer: stranger, OperationId: "steal", TransferId: toFunder, Allocations: []types.Allocation{to("ns/stranger", 1)}})
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)

	_, err = f.remit(toFunder, tier(1, 90_000))
	require.NoError(t, err)
	_, err = f.remit(toSupplier, tier(2, 2_000))
	require.NoError(t, err)
	_, err = f.remit(f.send(treasury, 1_000), tier(0, 1_000))
	require.NoError(t, err)
	requireState(t, f, r1, funded)
	// A separate collection wallet can pay when it names the servicer.
	res, err := f.msgs.Transfer(f.ctx, &types.MsgTransfer{Payer: stranger, OperationId: "wallet", Beneficiary: funder, Amount: sdk.NewInt64Coin(denom, 7_000), Servicer: servicer})
	require.NoError(t, err)
	done, err := f.remit(res.TransferId, tier(1, 7_000))
	require.NoError(t, err)
	require.Equal(t, []string{r1}, done)
	f.check()
}

func TestConversion(t *testing.T) {
	f := newFixture(t)
	change := func(t *types.Terms) { t.SameUnit, t.Face, t.Currency = false, sdkmath.NewInt(1_000), "EUR" }
	f.funded(r1, change)
	f.funded(r2, change)
	receipt := func(amount int64) string {
		return f.attest("ns/bank", types.SchemaClearedReceipt, "statement", "", &types.ClearedReceipt{Currency: "EUR", Amount: sdkmath.NewInt(amount)})
	}
	conversion := func(from, into int64, change ...func(*types.ConversionRecord)) string {
		c := types.ConversionRecord{Currency: "EUR", CurrencyAmount: sdkmath.NewInt(from), Denom: denom, DenomAmount: sdkmath.NewInt(into), Fee: sdkmath.NewInt(3)}
		for _, ch := range change {
			ch(&c)
		}
		return f.attest("ns/bank", types.SchemaConversion, r1, "", &c)
	}
	with := func(id string, from, into int64, conversion string) types.Allocation {
		a := to(id, from)
		a.SettlementAmount, a.Conversion = sdkmath.NewInt(into), conversion
		return a
	}
	rc, good := receipt(1_000), conversion(600, 60_000)
	require.Error(t, f.collect(rc, to(r1, 600)), "a conversion is required")
	require.Error(t, f.collect(rc, with(r1, 600, 60_001, good)))
	require.Error(t, f.collect(rc, with(r1, 599, 60_000, good)))
	require.Error(t, f.collect(rc, with(r1, 600, 60_000, rc)))
	require.Error(t, f.collect(rc, with(r1, 600, 60_000, conversion(600, 60_000, func(c *types.ConversionRecord) { c.Denom = "uother" }))))
	require.Error(t, f.collect(rc, with(r1, 300, 30_000, good), with(r1, 300, 30_000, good)))
	require.NoError(t, f.collect(rc, with(r1, 600, 60_000, good)))
	require.ErrorIs(t, f.collect(receipt(600), with(r2, 600, 60_000, good)), pledgeway.ErrInsufficient)
	second := conversion(400, 41_000)
	require.NoError(t, f.collect(rc, with(r1, 400, 41_000, second)))
	o := f.get(r1)
	require.Equal(t, "1000 101000", o.Cleared.String()+" "+o.Collected.String())
	f.check()

	// Losing a conversion takes back only the posting that used it, and frees
	// that part of the receipt for a new conversion.
	f.invalidate(second, attestation.ReasonRevoked)
	e := f.exceptions(r1)[0]
	require.Equal(t, types.KindConversionRevoked, e.Kind)
	// The receipt goes too, so both exceptions are about the same posting.
	f.invalidate(rc, attestation.ReasonRevoked)
	require.NoError(t, f.resolve(e.Id, true))
	o = f.get(r1)
	require.Equal(t, "600 60000", o.Cleared.String()+" "+o.Collected.String())
	f.check()
	require.NoError(t, f.resolve(f.exceptions(r1)[1].Id, true))
	require.True(t, f.get(r1).Collected.IsZero())
	require.ErrorIs(t, f.collect(receipt(600), with(r1, 600, 60_000, good)), pledgeway.ErrInsufficient, "a conversion is used once, even if reversed")
	f.check()
}

func TestReceiptRevokedAfterPosting(t *testing.T) {
	f := newFixture(t)
	f.funded(r1)
	f.funded(r2)
	receipt := f.receipt(150_000)
	require.NoError(t, f.collect(receipt, to(r1, 60_000), to(r1, 40_000), to(r2, 10_000)))
	_, err := f.remit(f.send(funder, 70_000), to(r1, 70_000))
	require.NoError(t, err)
	before := f.journal(r1)

	f.invalidate(receipt, attestation.ReasonRevoked)
	f.invalidate(receipt, attestation.ReasonKeyCompromised)
	require.Len(t, f.exceptions(r1), 1)
	require.Len(t, f.exceptions(r2), 1)
	require.Equal(t, "100000", f.get(r1).Cleared.String(), "postings stay until the resolver decides")
	require.Equal(t, before, f.journal(r1)[:len(before)])
	require.ErrorIs(t, f.collect(receipt, to(r2, 1)), pledgeway.ErrEvidence)

	id := f.exceptions(r1)[0].Id
	_, err = f.msgs.Resolve(f.ctx, &types.MsgResolve{Resolver: stranger, OperationId: "x", ExceptionId: id, Resolution: "mine"})
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)
	require.NoError(t, f.resolve(id, true))
	require.ErrorIs(t, f.resolve(id, true), pledgeway.ErrState)
	o := f.get(r1)
	require.Equal(t, "0 0 70000", o.Cleared.String()+" "+o.Collected.String()+" "+o.Remitted.String())
	require.Equal(t, before, f.journal(r1)[:len(before)])
	require.Equal(t, "10000", f.get(r2).Cleared.String(), "each obligation is decided on its own")

	// 70,000 was paid out of money that never came. That is an exception of
	// its own, and no more can be paid until collections cover it.
	over := f.exceptions(r1)[1]
	require.Equal(t, types.KindOverpaid, over.Kind)
	require.Contains(t, over.Reason, "paid 70000 and is due 0")
	require.Equal(t, uint32(1), o.OpenExceptions)
	require.NoError(t, f.collect(f.receipt(75_000), to(r1, 75_000)))
	_, err = f.remit(f.send(funder, 6_000), to(r1, 6_000))
	require.ErrorIs(t, err, pledgeway.ErrInsufficient)
	_, err = f.remit(f.send(funder, 5_000), to(r1, 5_000))
	require.NoError(t, err)
	require.NoError(t, f.collect(f.receipt(25_000), to(r1, 25_000)))
	_, err = f.remit(f.send(funder, 25_000), to(r1, 25_000))
	require.NoError(t, err)
	requireState(t, f, r1, funded)
	require.NoError(t, f.resolve(over.Id, false))
	requireState(t, f, r1, closed)
	f.check()
}

// A corrected receipt is the same money as the one it corrects.
func TestCorrectionIsNotMoreMoney(t *testing.T) {
	f := newFixture(t)
	f.funded(r1)
	f.funded(r2)
	first := f.receipt(100_000)
	require.NoError(t, f.collect(first, to(r1, 100_000)))
	middle := f.correction(95_000, first)
	last := f.correction(90_000, middle)
	require.Equal(t, types.KindReceiptCorrected, f.exceptions(r1)[0].Kind)
	require.ErrorIs(t, f.collect(last, to(r2, 1)), pledgeway.ErrInsufficient)
	require.NoError(t, f.resolve(f.exceptions(r1)[0].Id, true))
	require.NoError(t, f.collect(last, to(r1, 50_000), to(r2, 40_000)))
	require.ErrorIs(t, f.collect(last, to(r2, 1)), pledgeway.ErrInsufficient)
	f.check()
}

func TestRevokedAfterClosing(t *testing.T) {
	f := newFixture(t)
	f.funded(r1)
	receipt := f.receipt(100_000)
	require.NoError(t, f.collect(receipt, to(r1, 100_000)))
	_, err := f.remit(f.send(funder, 100_000), to(r1, 100_000))
	require.NoError(t, err)
	before := f.journal(r1)
	f.invalidate(receipt, attestation.ReasonRevoked)
	o := f.get(r1)
	require.Equal(t, uint32(1), o.OpenExceptions)
	require.Equal(t, int64(10), o.ClosedHeight)
	requireState(t, f, r1, closed)
	require.Equal(t, before, f.journal(r1)[:len(before)])
	f.check()

	require.NoError(t, f.resolve(f.exceptions(r1)[0].Id, true))
	requireState(t, f, r1, funded)
	f.check()
	require.NoError(t, f.collect(f.receipt(100_000), to(r1, 100_000)))
	requireState(t, f, r1, funded)
	require.NoError(t, f.resolve(f.exceptions(r1)[1].Id, false))
	requireState(t, f, r1, closed)
	f.check()
}

func TestAdjustAndClose(t *testing.T) {
	f := newFixture(t)
	f.funded(r1)
	adjust := func(amount int64, kind string) error {
		return f.tx(func(ctx sdk.Context) error {
			_, err := f.msgs.Adjust(ctx, &types.MsgAdjust{Resolver: resolver, OperationId: f.next("adjust"), Obligation: r1, Amount: sdkmath.NewInt(amount), Kind: kind, Reason: "agreed"})
			return err
		})
	}
	closeIt := func(signer string) error {
		_, err := f.msgs.Close(f.ctx, &types.MsgClose{Signer: signer, Obligation: r1})
		return err
	}
	// Being late changes nothing, and a late payment still collects.
	f.ctx = f.ctx.WithBlockTime(f.ctx.BlockTime().AddDate(5, 0, 0))
	require.NoError(t, f.collect(f.receipt(70_000), to(r1, 70_000)))
	require.ErrorIs(t, closeIt(servicer), pledgeway.ErrState)
	require.Error(t, adjust(0, types.AdjustCreditNote))
	require.Error(t, adjust(1, "gift"))
	require.ErrorIs(t, adjust(30_001, types.AdjustWriteOff), pledgeway.ErrInsufficient)
	require.NoError(t, adjust(-500, types.AdjustCharge))
	require.NoError(t, adjust(30_500, types.AdjustWriteOff))
	require.ErrorIs(t, closeIt(servicer), pledgeway.ErrState, "70,000 is still owed to the funder")
	_, err := f.remit(f.send(funder, 69_000), to(r1, 69_000))
	require.NoError(t, err)
	require.NoError(t, adjust(-1, types.AdjustCharge))
	_, err = f.remit(f.send(funder, 1_000), to(r1, 1_000))
	require.NoError(t, err)
	require.NoError(t, adjust(1, types.AdjustCreditNote))
	requireState(t, f, r1, funded)
	require.ErrorIs(t, closeIt(supplier), pledgeway.ErrUnauthorized)
	require.NoError(t, closeIt(resolver))
	requireState(t, f, r1, closed)
	require.ErrorIs(t, closeIt(resolver), pledgeway.ErrState)
	require.ErrorIs(t, adjust(1, types.AdjustCreditNote), pledgeway.ErrState)
	f.check()
}

func TestDispute(t *testing.T) {
	f := newFixture(t)
	f.funded(r1)
	dispute := func(signer, reason string) (uint64, error) {
		res, err := f.msgs.Dispute(f.ctx, &types.MsgDispute{Signer: signer, Obligation: r1, Reason: reason})
		if err != nil {
			return 0, err
		}
		return res.ExceptionId, nil
	}
	_, err := dispute(stranger, "x")
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)
	_, err = dispute(funder, "")
	require.Error(t, err)
	id, err := dispute(funder, "short delivery")
	require.NoError(t, err)
	again, err := dispute(funder, "short delivery")
	require.NoError(t, err)
	require.Equal(t, id, again)
	_, err = dispute(funder, "and more")
	require.ErrorIs(t, err, pledgeway.ErrState)
	other, err := dispute(supplier, "no")
	require.NoError(t, err)
	require.NoError(t, f.resolve(id, false))
	third, err := dispute(funder, "short delivery")
	require.NoError(t, err)
	require.Greater(t, third, other)
	require.Equal(t, uint32(2), f.get(r1).OpenExceptions)
	f.check()
}

func TestQueriesArePaged(t *testing.T) {
	f := newFixture(t)
	p := types.DefaultParams()
	p.MaxPageSize = 2
	_, err := f.msgs.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: authority, Params: p})
	require.NoError(t, err)
	for _, id := range []string{r1, r2, "ns/R3"} {
		f.funded(id)
	}
	first, err := f.query.Obligations(f.ctx, &types.QueryObligationsRequest{Namespace: "ns", Pagination: &query.PageRequest{Limit: 100}})
	require.NoError(t, err)
	require.Len(t, first.Obligations, 2)
	require.Equal(t, terms().Normalize(), first.Obligations[0].Terms)
	second, err := f.query.Obligations(f.ctx, &types.QueryObligationsRequest{Namespace: "ns", Pagination: &query.PageRequest{Key: first.Pagination.NextKey}})
	require.NoError(t, err)
	require.Len(t, second.Obligations, 1)
	none, err := f.query.Obligations(f.ctx, &types.QueryObligationsRequest{Namespace: "n"})
	require.NoError(t, err)
	require.Empty(t, none.Obligations)
	journal, err := f.query.Journal(f.ctx, &types.QueryJournalRequest{Obligation: r1})
	require.NoError(t, err)
	require.Len(t, journal.Entries, 2)
	journal, err = f.query.Journal(f.ctx, &types.QueryJournalRequest{Obligation: r1, Pagination: &query.PageRequest{Key: journal.Pagination.NextKey}})
	require.NoError(t, err)
	require.Equal(t, uint64(3), journal.Entries[0].Sequence)
	for _, err := range []error{
		func() error {
			_, err := f.query.Obligation(f.ctx, &types.QueryObligationRequest{Id: "ns/none"})
			return err
		}(),
		func() error {
			_, err := f.query.Journal(f.ctx, &types.QueryJournalRequest{Obligation: "ns/none"})
			return err
		}(),
		func() error {
			_, err := f.query.Unallocated(f.ctx, &types.QueryUnallocatedRequest{Source: "none"})
			return err
		}(),
		func() error { _, err := f.query.Transfer(f.ctx, &types.QueryTransferRequest{Id: "none"}); return err }(),
		func() error {
			_, err := f.query.Exceptions(f.ctx, &types.QueryExceptionsRequest{Obligation: "x"})
			return err
		}(),
	} {
		require.ErrorContains(t, err, "NotFound")
	}
}
