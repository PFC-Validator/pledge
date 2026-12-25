package pledgeway_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/stretchr/testify/require"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	obligations "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// A second payment of R1 through every pair of doors.
func TestAttack_SecondPayment(t *testing.T) {
	r := NewR1(New(t))
	r.Deposit("more", 3*Advance)
	paid := func(r *R1) {
		r.t.Helper()
		require.EqualValues(r.t, Advance, r.Balance(r.Actor("supplier"), Denom), "the supplier was paid other than once")
		require.EqualValues(r.t, 3*Advance, r.Balance(r.Escrow(), Denom))
		require.Equal(r.t, obligations.ObligationState_OBLIGATION_STATE_FUNDED, r.GetObligation(r.Obligation).State)
	}
	r.ForkR1(t, "two commands for one intent", func(t *testing.T, r *R1) {
		r.SubmitFunding("n1")
		r.Enqueue("a", "fill-a")
		r.Enqueue("b", "fill-b")
		require.Equal(t, succeeded, r.Execute("a").State)
		require.Equal(t, rejected, r.Execute("b").State)
		paid(r)
	})
	r.ForkR1(t, "two commands with one fill ID", func(t *testing.T, r *R1) {
		r.SubmitFunding("n1")
		r.Enqueue("a", "fill")
		r.Enqueue("b", "fill")
		first := r.Execute("a")
		require.Equal(t, succeeded, first.State)
		if second := r.Execute("b"); second.State == succeeded {
			require.Equal(t, first.Effects, second.Effects, "the retry claims an effect of its own")
		}
		paid(r)
	})
	r.ForkR1(t, "one transaction executes twice", func(t *testing.T, r *R1) {
		r.SubmitFunding("n1")
		r.Enqueue("a", "fill-a")
		r.OK(r.ExecuteMsg("worker", "a"), r.ExecuteMsg("worker2", "a"))
		paid(r)
	})
	r.ForkR1(t, "a direct fill and then the queue", func(t *testing.T, r *R1) {
		r.SubmitFunding("n1")
		r.Enqueue("a", "fill")
		fill := Must[intents.MsgFillResponse](r.Chain, r.fill("stranger", "fill", Advance)).Fill
		cmd := r.Execute("a")
		require.NotEqual(t, pending, cmd.State, "the command is stuck")
		if cmd.State == succeeded {
			require.Equal(t, fill.Effects, cmd.Effects)
		}
		paid(r)
	})
	r.ForkR1(t, "the queue and then a direct fill", func(t *testing.T, r *R1) {
		r.SubmitFunding("n1")
		r.Enqueue("a", "fill")
		require.Equal(t, succeeded, r.Execute("a").State)
		_, _ = r.Tx(r.fill("stranger", "fill", Advance))
		_, _ = r.Tx(r.fill("stranger", "fill-2", Advance))
		paid(r)
	})
	r.ForkR1(t, "two intents for one reservation", func(t *testing.T, r *R1) {
		one := r.SubmitFunding("n1")
		r.Enqueue("a", "fill")
		// The second may be refused at once or only when it is filled.
		if res, err := Try[intents.MsgSubmitIntentResponse](r.Chain, SignedIntent(r.Actor("erp"), r.Actor("funder"), r.FundDoc("n2"))); err == nil {
			require.NotEqual(t, one, res.IntentId)
			r.Intent = res.IntentId
			r.Enqueue("b", "fill")
		}
		require.Equal(t, succeeded, r.Execute("a").State)
		if r.Intent != one {
			require.NotEqual(t, succeeded, r.Execute("b").State)
		}
		paid(r)
	})
	r.ForkR1(t, "a second reservation for the same obligation", func(t *testing.T, r *R1) {
		r.Reserve("fund/R1-again", r.Obligation, Advance)
		r.Fund()
		again := r.With(r.Chain)
		again.Reservation = "fund/R1-again"
		if res, err := Try[intents.MsgSubmitIntentResponse](r.Chain, SignedIntent(r.Actor("erp"), r.Actor("funder"), again.FundDoc("n2"))); err == nil {
			again.Intent = res.IntentId
			again.Enqueue("b", "fill")
			require.NotEqual(t, succeeded, again.Execute("b").State)
			r.Fails(again.fill("worker", "direct", Advance), nil)
		}
		paid(r)
		// The spare reservation is not stuck.
		r.OK(&collateral.MsgRelease{Owner: r.Actor("funder").String(), Reservation: "fund/R1-again"})
	})
	r.ForkR1(t, "both reservations opened before either is paid", func(t *testing.T, r *R1) {
		r.Reserve("fund/R1-again", r.Obligation, Advance)
		one := r.SubmitFunding("n1")
		again := r.With(r.Chain)
		again.Reservation = "fund/R1-again"
		res, err := Try[intents.MsgSubmitIntentResponse](r.Chain, SignedIntent(r.Actor("erp"), r.Actor("funder"), again.FundDoc("n2")))
		if err != nil {
			t.Skipf("refused at once: %v", err)
		}
		again.Intent = res.IntentId
		again.Enqueue("b", "fill")
		r.Intent = one
		r.Enqueue("a", "fill")
		require.Equal(t, succeeded, r.Execute("a").State)
		require.Equal(t, rejected, r.Execute("b").State, "a funded obligation can never take a second advance")
		paid(r)
		// The spare intent is dead but still open, so its principal has to
		// cancel it before the spare reservation can be released.
		r.OK(&intents.MsgCancelIntent{Principal: r.Actor("funder").String(), IntentId: again.Intent})
		r.OK(&collateral.MsgRelease{Owner: r.Actor("funder").String(), Reservation: "fund/R1-again"})
	})
	r.ForkR1(t, "again after a restart", func(t *testing.T, r *R1) {
		r.Fund()
		r.Restart()
		_, _ = r.Tx(r.ExecuteMsg("worker", "pay-R1"))
		_, _ = r.Tx(r.fill("worker", "x", Advance))
		_, _ = r.Tx(SignedIntent(r.Actor("erp"), r.Actor("funder"), r.FundDoc("n9")))
		paid(r)
	})
}

// A revocation in the same block or the same transaction, in both orders.
func TestAttack_RevokeInTheSameBlock(t *testing.T) {
	r := NewR1(New(t))
	r.SubmitFunding("n1")
	r.Enqueue("pay", "fill")
	r.NextBlock(1)
	r.ForkR1(t, "one transaction, revoked first", func(t *testing.T, r *R1) {
		r.OK(r.revoke("buyer", r.Approval), r.ExecuteMsg("worker", "pay"))
		r.requireNotPaid(r.Command("pay"))
		r.requireInvalid(r.Approval, r.Height(), "revoked")
	})
	r.ForkR1(t, "one transaction, executed first", func(t *testing.T, r *R1) {
		r.OK(r.ExecuteMsg("worker", "pay"), r.revoke("buyer", r.Approval))
		r.RequirePaidOnce()
		r.requireException("approval_revoked", r.Approval)
	})
	r.ForkR1(t, "the approval accepted and revoked in one block", func(t *testing.T, r *R1) {
		commitment := r.Open("trade/R2", r.Terms)
		id := r.Attest(r.ApprovalStatement("trade/R2", r.Terms, commitment, "approval-R2"), r.BuyerKey)
		r.OK(r.revoke("buyer", id))
		r.requireInvalid(id, r.Height(), "revoked")
		r.Fails(r.approveMsg("trade/R2", id), nil, "a revoked approval was linked")
	})
	r.ForkR1(t, "a revoked approval does not come back when it is relayed again", func(t *testing.T, r *R1) {
		s := r.attestation(r.Approval).Statement
		r.OK(r.revoke("buyer", r.Approval))
		r.OK(&attestation.MsgRotateKey{Signer: r.Actor("buyer").String(), Issuer: r.Issuer, NewKey: NewKey("buyer-2").Record()})
		_, _ = r.Tx(r.Relay("mallory", s, r.BuyerKey))
		_, _ = r.Tx(r.Relay("mallory", s, NewKey("buyer-2")))
		r.requireInvalid(r.Approval, r.Height(), "revoked")
		require.Len(t, r.about(r.Obligation, SchemaApproval), 1)
		_, _ = r.Tx(r.approveMsg(r.Obligation, r.Approval))
		r.requireNotPaid(r.Execute("pay"))
	})
	r.ForkR1(t, "revoking twice opens one exception", func(t *testing.T, r *R1) {
		r.Execute("pay")
		r.OK(r.revoke("buyer", r.Approval))
		_, _ = r.Tx(r.revoke("buyer", r.Approval))
		_, _ = r.Tx(&attestation.MsgReportKey{Signer: r.Actor("buyer").String(), Issuer: r.Issuer, KeyId: "buyer-1", CompromisedHeight: 1})
		r.NextBlock(2)
		r.requireException("approval_revoked", r.Approval)
	})
	r.ForkR1(t, "a later approval lets the intent's own evidence stay revoked", func(t *testing.T, r *R1) {
		// The intent names the first approval. A fresh one for the same
		// obligation is not what the funder signed for.
		r.OK(r.revoke("buyer", r.Approval))
		s := r.ApprovalStatement(r.Obligation, r.Terms, r.Commitment, "approval-R1-second")
		require.NotEqual(t, r.Approval, StatementID(s))
		_ = r.tryApprove(r.Obligation, s, r.BuyerKey)
		require.NotEqual(t, succeeded, r.Execute("pay").State)
		require.Zero(t, r.Balance(r.Actor("supplier"), Denom))
	})
}

// Everything signed on Pledgeway-1 is sent to a chain with the same accounts,
// objects and issuers and another chain ID.
func TestAttack_ReplayOnAnotherChain(t *testing.T) {
	home := NewR1(New(t))
	away := Names(NewWithID(t, "Pledgeway-2"))
	away.SetupNamespaces()
	away.SetupIssuers()
	away.SetupVault()
	away.SetupType()
	away.SetupTopic()
	away.Commitment = away.Open(away.Obligation, away.Terms)
	require.NotEqual(t, home.Commitment, away.Commitment, "the commitment must bind the chain")
	require.Equal(t, Commitment("Pledgeway-2", away.Obligation, away.Terms), away.Commitment)

	approval := home.attestation(home.Approval)
	away.Fails(&attestation.MsgSubmitAttestation{Submitter: away.Actor("mallory").String(), Statement: approval.Statement, Signature: approval.Signature}, nil)
	away.Fails(SignedIntent(away.Actor("mallory"), away.Actor("funder"), home.FundDoc("n1")), nil)
	// The control: signed for this chain, the same approval works.
	s := away.ApprovalStatement(away.Obligation, away.Terms, away.Commitment, "approval-R1")
	s.ChainId = "Pledgeway-2"
	require.NoError(t, away.tryApprove(away.Obligation, s, away.BuyerKey))
}

// An intent the funder signed for one obligation, reservation, vault or
// approval is pointed at another.
func TestAttack_CrossObligation(t *testing.T) {
	r := NewR1(New(t))
	r.Deposit("more", 2*Advance)
	terms := r.Terms
	terms.Supplier = r.Actor("supplier2").String()
	commitment := r.Open("trade/R2", terms)
	approval2 := r.Approve("trade/R2", terms, commitment, "approval-R2")
	r.OK(&collateral.MsgReserve{
		Signer: r.Actor("funder").String(), Id: "fund/R2", Vault: r.Vault, Amount: sdk.NewInt64Coin(Denom, Advance),
		Beneficiary: terms.Supplier, Purpose: "trade/R2", Handler: "obligations.fund", Expires: r.In(10_000),
	})
	base := obligations.FundPayload{
		Obligation: r.Obligation, Vault: r.Vault, Reservation: r.Reservation, Supplier: r.Terms.Supplier,
		Denom: Denom, Amount: amount(Advance), Approval: r.Approval,
	}
	for name, alter := range map[string]func(p *obligations.FundPayload){
		"R2's reservation":      func(p *obligations.FundPayload) { p.Reservation = "fund/R2" },
		"R2's approval":         func(p *obligations.FundPayload) { p.Approval = approval2 },
		"R2 on R1's money":      func(p *obligations.FundPayload) { p.Obligation = "trade/R2" },
		"R2's supplier":         func(p *obligations.FundPayload) { p.Supplier = terms.Supplier },
		"mallory as supplier":   func(p *obligations.FundPayload) { p.Supplier = r.Actor("mallory").String() },
		"another denom":         func(p *obligations.FundPayload) { p.Denom = Denom2 },
		"another amount":        func(p *obligations.FundPayload) { p.Amount = amount(Advance - 1) },
		"another vault":         func(p *obligations.FundPayload) { p.Vault = "fund/other" },
		"an unknown approval":   func(p *obligations.FundPayload) { p.Approval = strings.Repeat("0", 64) },
		"an unknown obligation": func(p *obligations.FundPayload) { p.Obligation = "trade/R9" },
	} {
		r.ForkR1(t, name, func(t *testing.T, r *R1) {
			p := base
			alter(&p)
			d := r.FundDoc("n1")
			d.Payload = FundPayload(p)
			before := r.State("bank", "collateral", "obligations")
			if res, err := Try[intents.MsgSubmitIntentResponse](r.Chain, SignedIntent(r.Actor("erp"), r.Actor("funder"), d)); err == nil {
				r.Intent = res.IntentId
				r.Enqueue("pay", "fill")
				require.NotEqual(t, succeeded, r.Execute("pay").State)
				r.Fails(r.fill("worker", "direct", Advance), nil)
				require.Equal(t, before["bank"], r.State("bank")["bank"])
			} else {
				require.Equal(t, before, r.State("bank", "collateral", "obligations"))
			}
		})
	}
	r.ForkR1(t, "a quantity other than the payload's amount", func(t *testing.T, r *R1) {
		for i, q := range []int64{1, Advance - 1, Advance + 1, 2 * Advance} {
			d := r.FundDoc(fmt.Sprint("n", i))
			d.Quantity = amount(q)
			if res, err := Try[intents.MsgSubmitIntentResponse](r.Chain, SignedIntent(r.Actor("erp"), r.Actor("funder"), d)); err == nil {
				r.Intent = res.IntentId
				r.Fails(r.fill("worker", "fill", q), nil)
				r.Fails(r.fill("worker", "fill", Advance), nil)
			}
			require.Zero(t, r.Balance(r.Actor("supplier"), Denom))
		}
	})
	r.ForkR1(t, "someone who is not the funder", func(t *testing.T, r *R1) {
		d := r.FundDoc("n1")
		d.Principal = r.Actor("mallory").String()
		before := r.State("bank", "collateral", "obligations")
		if res, err := Try[intents.MsgSubmitIntentResponse](r.Chain, SignedIntent(r.Actor("mallory"), r.Actor("mallory"), d)); err == nil {
			r.Intent = res.IntentId
			r.Fails(r.fill("mallory", "fill", Advance), nil)
		}
		require.Equal(t, before["bank"], r.State("bank")["bank"])
		require.Equal(t, before["collateral"], r.State("collateral")["collateral"])
	})
}

// Every signed or hashed body has one encoding. The principal signs these
// themselves, so only the encoding is wrong.
func TestAttack_SecondEncoding(t *testing.T) {
	r := NewR1(New(t))
	encodings := func(b []byte) map[string][]byte {
		// b starts with field 1, a string shorter than 128 bytes.
		first := int(b[1]) + 2
		require.Equal(t, byte(0x0a), b[0])
		long := append([]byte{0x0a, b[1] | 0x80, 0}, b[2:]...)
		return map[string][]byte{
			"an unknown field":        append(append([]byte{}, b...), 0x7a, 1, 'x'),
			"fields out of order":     append(append([]byte{}, b[first:]...), b[:first]...),
			"a field twice":           append(append([]byte{}, b[:first]...), b...),
			"a long varint":           long,
			"trailing bytes":          append(append([]byte{}, b...), 0),
			"an explicit empty field": append(append([]byte{}, b...), 0x7a, 0),
		}
	}
	good := r.FundDoc("n1")
	for name, payload := range encodings(good.Payload) {
		r.ForkR1(t, "payload with "+name, func(t *testing.T, r *R1) {
			d := good
			d.Payload = payload
			r.Fails(SignedIntent(r.Actor("erp"), r.Actor("funder"), d), nil)
		})
	}
	for name, text := range map[string]string{"a leading zero": "095000", "a plus": "+95000", "a space": " 95000", "nothing": ""} {
		r.ForkR1(t, "amount with "+name, func(t *testing.T, r *R1) {
			var w wire
			w.str(1, r.Obligation)
			w.str(2, r.Vault)
			w.str(3, r.Reservation)
			w.str(4, r.Terms.Supplier)
			w.str(5, Denom)
			w.raw(6, []byte(text))
			w.str(7, r.Approval)
			d := good
			d.Payload = w.b
			r.Fails(SignedIntent(r.Actor("erp"), r.Actor("funder"), d), nil)
		})
	}
	r.ForkR1(t, "upper-case addresses", func(t *testing.T, r *R1) {
		d := good
		d.Principal = strings.ToUpper(d.Principal)
		r.Fails(SignedIntent(r.Actor("erp"), r.Actor("funder"), d), nil)
		p := obligations.FundPayload{
			Obligation: r.Obligation, Vault: r.Vault, Reservation: r.Reservation, Supplier: strings.ToUpper(r.Terms.Supplier),
			Denom: Denom, Amount: amount(Advance), Approval: r.Approval,
		}
		d = good
		d.Payload = FundPayload(p)
		r.Fails(SignedIntent(r.Actor("erp"), r.Actor("funder"), d), nil)
	})
	r.ForkR1(t, "command bodies", func(t *testing.T, r *R1) {
		r.SubmitFunding("n1")
		for name, body := range encodings(FillBody(r.Intent, "fill", Advance)) {
			m := r.FillCommand("pay", "fill")
			m.Body = body
			r.Fails(m, nil, name)
		}
		for name, body := range encodings(CounterBody("k", "succeed")) {
			m := r.count("count", "k", "succeed")
			m.Body = body
			r.Fails(m, nil, name)
		}
	})
	r.ForkR1(t, "approval claims", func(t *testing.T, r *R1) {
		commitment := r.Open("trade/R2", r.Terms)
		s := r.ApprovalStatement("trade/R2", r.Terms, commitment, "x")
		for name, claims := range encodings(s.Claims) {
			bad := s
			bad.SourceRecordId, bad.Claims = "x-"+strings.ReplaceAll(name, " ", "-"), claims
			require.Error(t, r.tryApprove("trade/R2", bad, r.BuyerKey), name)
		}
		require.NoError(t, r.tryApprove("trade/R2", s, r.BuyerKey))
	})
	r.ForkR1(t, "receipt claims", func(t *testing.T, r *R1) {
		r.Fund()
		for name, claims := range encodings(ReceiptClaim("USD", Face)) {
			s := r.ReceiptStatement("x-"+strings.ReplaceAll(name, " ", "-"), Face)
			s.Claims = claims
			res, err := Try[attestation.MsgSubmitAttestationResponse](r.Chain, r.Relay("mallory", s, r.ServicerKey))
			if err == nil {
				r.Fails(r.CollectMsg("op-"+s.SourceRecordId, res.Id, obligations.Allocation{Obligation: r.Obligation, Amount: amount(Face), SettlementAmount: amount(0)}), nil, name)
			}
		}
	})
}

// The same external receipt under a second version of its schema, or by a
// correction of something else.
func TestAttack_OneReceiptTwice(t *testing.T) {
	r := NewR1(New(t))
	key := NewKey("wide-1")
	r.OK(r.RegisterIssuer("trade/wide", "servicer", key, []string{SchemaReceipt, "pledge.cleared_receipt/2", SchemaConversion}, []string{"trade/*"}))
	s := r.ReceiptStatement("bank-ref-1", Face)
	s.Issuer = "trade/wide"
	first := r.Attest(s, key)
	r.ForkR1(t, "another schema version", func(t *testing.T, r *R1) {
		v2 := s
		v2.Schema = "pledge.cleared_receipt/2"
		r.Fails(r.Relay("mallory", v2, key), pledgeway.ErrConflict, "the index is by schema family")
		require.Len(t, r.about(r.Obligation, SchemaReceipt), 1)
	})
	r.ForkR1(t, "a correction must be of the same issuer and subject", func(t *testing.T, r *R1) {
		other := r.ReceiptStatement("bank-ref-1", Face) // signed by trade/servicer
		other.Corrects = first
		r.Fails(r.Relay("mallory", other, r.ServicerKey), nil, "one issuer corrected another's record")
		r.requireValid(first, r.Height())
		c := s
		c.IssuedUnixTime++
		c.Corrects = strings.Repeat("0", 64)
		r.Fails(r.Relay("mallory", c, key), nil, "an unknown record was corrected")
		c = s
		c.Schema, c.Corrects = SchemaConversion, first
		r.Fails(r.Relay("mallory", c, key), nil, "a record was corrected by one of another kind")
	})
	r.ForkR1(t, "a revoked receipt's source is not free again", func(t *testing.T, r *R1) {
		r.OK(r.revoke("servicer", first))
		again := s
		again.IssuedUnixTime++
		_, _ = r.Tx(r.Relay("mallory", again, key))
		for _, a := range r.about(r.Obligation, SchemaReceipt) {
			r.requireInvalid(a.Id, r.Height(), "revoked")
		}
	})
}

// Squatting on an ID must not stop its owner or pass for its owner's work.
func TestAttack_Squatting(t *testing.T) {
	r := NewR1(New(t))
	s := r.TopicSettings()
	s.Publishers = append(s.Publishers, r.Actor("mallory").String())
	r.OK(&topics.MsgUpdateTopic{Owner: r.Actor("operator").String(), Topic: s})
	r.SubmitFunding("n1")
	r.ForkR1(t, "another publisher's command ID", func(t *testing.T, r *R1) {
		m := r.FillCommand("pay", "fill")
		theirs := *m
		theirs.Publisher = r.Actor("mallory").String()
		r.OK(&theirs)
		r.Fails(m, pledgeway.ErrConflict, "the ERP was told its command was queued, but it is mallory's")
		require.Equal(t, r.Actor("mallory").String(), r.Command("pay").Publisher)
		r.Enqueue("pay-2", "fill")
		require.Equal(t, succeeded, r.Execute("pay-2").State)
		r.RequirePaidOnce()
	})
	r.ForkR1(t, "another publisher's operation ID", func(t *testing.T, r *R1) {
		m := r.publish("op", "the invoice")
		theirs := *m
		theirs.Publisher, theirs.Payload = r.Actor("mallory").String(), []byte("nonsense")
		r.OK(&theirs)
		r.OK(m) // operation IDs belong to their signer
	})
	r.ForkR1(t, "a nonce of the funder", func(t *testing.T, r *R1) {
		d := r.FundDoc("n2")
		d.Quantity = amount(1)
		r.Fails(&intents.MsgSubmitIntent{Submitter: r.Actor("mallory").String(), Doc: d}, nil)
		r.Fails(SignedIntent(r.Actor("mallory"), r.Actor("mallory"), d), nil)
		mine := d
		mine.Principal = r.Actor("mallory").String()
		_, _ = r.Tx(SignedIntent(r.Actor("mallory"), r.Actor("mallory"), mine))
		r.OK(&intents.MsgCancelIntent{Principal: r.Actor("funder").String(), IntentId: r.Intent})
		r.SubmitFunding("n2")
	})
	r.ForkR1(t, "an issuer in somebody else's namespace", func(t *testing.T, r *R1) {
		r.Fails(&policy.MsgCreateNamespace{Owner: r.Actor("mallory").String(), Name: "trade"}, nil)
		m := r.RegisterIssuer("trade/buyer2", "mallory", NewKey("x"), []string{SchemaApproval}, []string{"trade/*"})
		m.Signer = r.Actor("mallory").String()
		r.Fails(m, pledgeway.ErrUnauthorized)
	})
	r.ForkR1(t, "assigned fields the caller fills in", func(t *testing.T, r *R1) {
		m := r.RegisterIssuer("trade/new", "buyer", NewKey("new"), []string{SchemaApproval}, []string{"trade/*"})
		m.Issuer.RegisteredHeight = 1
		m.Key.ValidFromHeight, m.Key.RetiredHeight, m.Key.Issuer = 1, 0, r.Issuer
		if _, err := r.Tx(m); err == nil {
			res, err := r.Attestations().Issuer(r.Ctx, &attestation.QueryIssuerRequest{Id: "trade/new"})
			require.NoError(t, err)
			require.Equal(t, r.Height(), res.Issuer.RegisteredHeight)
			require.Equal(t, "trade/new", res.Keys[0].Issuer)
			require.Equal(t, r.Height(), res.Keys[0].ValidFromHeight)
		}
		s := r.TopicSettings()
		s.Id, s.NextSequence, s.FirstSequence, s.PolicyVersion, s.Owner = "trade/new", 50, 40, 9, r.Actor("mallory").String()
		if _, err := r.Tx(&topics.MsgCreateTopic{Owner: r.Actor("operator").String(), Topic: s}); err == nil {
			res, err := r.Topics().Topic(r.Ctx, &topics.QueryTopicRequest{Id: "trade/new"})
			require.NoError(t, err)
			require.Equal(t, r.Actor("operator").String(), res.Topic.Owner)
			r.Topic = "trade/new"
			require.EqualValues(t, 1, Must[topics.MsgPublishEventResponse](r.Chain, r.publish("e", "x")).Sequence)
		}
	})
}

// Nothing may leave money or a command that nobody can move.
func TestAttack_StuckWork(t *testing.T) {
	r := NewR1(New(t))
	r.SubmitFunding("n1")
	r.Enqueue("pay", "fill")
	release := &collateral.MsgRelease{Owner: r.Actor("funder").String(), Reservation: r.Reservation}
	r.ForkR1(t, "an open intent holds the reservation, and cancelling frees it", func(t *testing.T, r *R1) {
		r.Fails(release, nil, "the money was released from under a pending funding")
		r.OK(&intents.MsgCancelIntent{Principal: r.Actor("funder").String(), IntentId: r.Intent})
		r.OK(release)
		require.Equal(t, [3]int64{Advance, Advance, 0}, r.GetAvailable())
		require.Equal(t, rejected, r.Execute("pay").State)
		r.Fails(release, nil, "a reservation was released twice")
	})
	r.ForkR1(t, "an approval revoked for good frees the money after the cancellation", func(t *testing.T, r *R1) {
		r.OK(r.revoke("buyer", r.Approval))
		require.Equal(t, rejected, r.Execute("pay").State)
		_, _ = r.Tx(&intents.MsgCancelIntent{Principal: r.Actor("funder").String(), IntentId: r.Intent})
		r.OK(release)
	})
	r.ForkR1(t, "a paused vault holds the command and lets it be cancelled", func(t *testing.T, r *R1) {
		r.OK(&policy.MsgPause{Signer: r.Actor("guardian").String(), Scope: r.Vault, Action: "*", Reason: "drill"})
		before := r.State(moneyAndRecords...)
		cmd := r.Execute("pay")
		require.Equal(t, pending, cmd.State, "a pause can be lifted, so the command must wait")
		require.NotEmpty(t, cmd.LastAttempt.Reason)
		require.Equal(t, before, r.State(moneyAndRecords...))
		r.OK(r.cancelCommand("erp", "pay"))
		r.OK(&intents.MsgCancelIntent{Principal: r.Actor("funder").String(), IntentId: r.Intent})
		r.OK(release)
		require.Zero(t, r.Balance(r.Actor("supplier"), Denom))
	})
	r.ForkR1(t, "a pending command outlives its intent and then ends", func(t *testing.T, r *R1) {
		r.FreezeSends(Denom, true)
		require.Equal(t, pending, r.Execute("pay").State)
		r.OK(&intents.MsgCancelIntent{Principal: r.Actor("funder").String(), IntentId: r.Intent})
		r.FreezeSends(Denom, false)
		require.Equal(t, rejected, r.Execute("pay").State)
		require.Zero(t, r.Balance(r.Actor("supplier"), Denom))
	})
	r.ForkR1(t, "expiry in one transaction with the last fill", func(t *testing.T, r *R1) {
		d := r.GetIntent().Intent.Doc
		r.ToHeight(d.Deadline.Height)
		_, err := r.Tx(&intents.MsgExpireIntent{Signer: r.Actor("mallory").String(), IntentId: r.Intent}, r.fill("worker", "late", Advance))
		require.Error(t, err)
		require.NotEqual(t, intents.IntentState_INTENT_STATE_FILLED, r.GetIntent().Intent.State)
	})
	r.ForkR1(t, "a new topic owner is not needed to end a command", func(t *testing.T, r *R1) {
		s := r.TopicSettings()
		s.Publishers, s.Executors = nil, []string{r.Actor("worker2").String()}
		if _, err := r.Tx(&topics.MsgUpdateTopic{Owner: r.Actor("operator").String(), Topic: s}); err != nil {
			t.Skip("a topic must keep a publisher")
		}
		r.OK(r.cancelCommand("operator", "pay"))
		require.Equal(t, cancelled, r.Command("pay").State)
	})
}

// A transaction that fails after a payment takes the payment with it.
func TestAttack_ALaterMessageFails(t *testing.T) {
	r := NewR1(New(t))
	r.SubmitFunding("n1")
	r.Enqueue("pay", "fill")
	before := r.State(append(moneyAndRecords, "topics")...)
	_, err := r.Tx(r.ExecuteMsg("worker", "pay"), r.ExecuteMsg("mallory", "pay"))
	require.Error(t, err)
	require.Equal(t, before, r.State(append(moneyAndRecords, "topics")...))
	require.Equal(t, succeeded, r.Execute("pay").State)
	r.RequirePaidOnce()
}

// An altered export must not import: it is how a payment could be repeated.
func TestAttack_AlteredGenesis(t *testing.T) {
	r := NewR1(New(t))
	r.Fund()
	r.OK(r.publish("e", "x"))
	cdc := r.EncodingConfig.Marshaler
	in := func(change func(s *intents.GenesisState)) func([]byte) []byte {
		return func(b []byte) []byte {
			var s intents.GenesisState
			cdc.MustUnmarshalJSON(json.RawMessage(b), &s)
			change(&s)
			return cdc.MustMarshalJSON(&s)
		}
	}
	at := func(change func(s *attestation.GenesisState)) func([]byte) []byte {
		return func(b []byte) []byte {
			var s attestation.GenesisState
			cdc.MustUnmarshalJSON(json.RawMessage(b), &s)
			change(&s)
			return cdc.MustMarshalJSON(&s)
		}
	}
	to := func(change func(s *topics.GenesisState)) func([]byte) []byte {
		return func(b []byte) []byte {
			var s topics.GenesisState
			cdc.MustUnmarshalJSON(json.RawMessage(b), &s)
			change(&s)
			return cdc.MustMarshalJSON(&s)
		}
	}
	for _, tc := range []struct {
		name, module string
		alter        func([]byte) []byte
	}{
		{"a filled intent open again", "intents", in(func(s *intents.GenesisState) {
			s.Intents[0].Remaining, s.Intents[0].State = amount(Advance), intents.IntentState_INTENT_STATE_OPEN
		})},
		{"a fill left out", "intents", in(func(s *intents.GenesisState) { s.Fills = nil })},
		{"a nonce left out", "intents", in(func(s *intents.GenesisState) { s.Nonces = nil })},
		{"other terms under the intent's ID", "intents", in(func(s *intents.GenesisState) { s.Intents[0].Doc.Nonce = "changed" })},
		{"an intent twice", "intents", in(func(s *intents.GenesisState) { s.Intents = append(s.Intents, s.Intents[0]) })},
		{"other claims under the attestation's ID", "attestation", at(func(s *attestation.GenesisState) { s.Attestations[0].Statement.Claims = []byte{0x0a, 1, 'x'} })},
		{"an attestation by an unknown issuer", "attestation", at(func(s *attestation.GenesisState) { s.Issuers = nil })},
		{"a key left out", "attestation", at(func(s *attestation.GenesisState) { s.Keys = s.Keys[:1] })},
		{"an entry left out", "topics", to(func(s *topics.GenesisState) { s.Entries = append(s.Entries[:1], s.Entries[2:]...) })},
		{"a result taken back", "topics", to(func(s *topics.GenesisState) { s.Commands[0].State = pending })},
		{"a command twice", "topics", to(func(s *topics.GenesisState) { s.Commands = append(s.Commands, s.Commands[0]) })},
	} {
		t.Run(tc.name, func(t *testing.T) { r.On(t).ImportFails(tc.module, tc.alter) })
	}
	t.Run("the control imports", func(t *testing.T) { r.On(t).Restart() })
}

// The live chain must report the shared error classes to its clients.
func TestAttack_ErrorsReachClients(t *testing.T) {
	r := NewR1(NewLive(t))
	r.SubmitFunding("n1")
	r.OK(r.fill("worker", "fill", Advance))
	for name, tc := range map[string]struct {
		msg  sdk.Msg
		want error
	}{
		"unauthorized": {r.ExecuteMsg("mallory", "none"), nil},
		"exhausted":    {r.fill("worker", "again", Advance), pledgeway.ErrState},
		"conflict":     {r.fill("worker", "fill", Advance-1), pledgeway.ErrConflict},
	} {
		_, err := r.Tx(tc.msg)
		require.Error(t, err, name)
		require.NotContains(t, err.Error(), "internal", "%s reaches clients as an internal error", name)
		if tc.want != nil {
			require.ErrorIs(t, err, tc.want, name)
		}
	}
	r.RequirePaidOnce()
}

// An executor chooses its gas limit. Too little must fail the transaction. It
// must not turn into a final result, or cost a payment its records.
func TestAttack_ShortGas(t *testing.T) {
	r := NewR1(New(t))
	r.SubmitFunding("n1")
	r.Enqueue("pay", "fill")
	sweep := func(t *testing.T, r *R1, name string, msg func(r *R1) sdk.Msg, modules []string, after func(r *R1)) {
		succeededAt := uint64(0)
		for gas := uint64(20_000); gas < 6_000_000 && succeededAt == 0; gas += gas/40 + 1_000 {
			ok := false
			r.ForkR1(t, fmt.Sprintf("%s with %d", name, gas), func(t *testing.T, r *R1) {
				before := r.State(modules...)
				r.GasLimit = gas
				_, err := r.Tx(msg(r))
				r.GasLimit = 0
				if err != nil {
					require.Equal(t, before, r.State(modules...))
					return
				}
				after(r)
				ok = true
			})
			if ok {
				succeededAt = gas
			}
		}
		require.NotZero(t, succeededAt, "it never succeeded")
		t.Logf("%s succeeds with %d gas", name, succeededAt)
	}
	all := append([]string{"topics"}, moneyAndRecords...)
	sweep(t, r, "execute", func(r *R1) sdk.Msg { return r.ExecuteMsg("worker", "pay") }, all, func(r *R1) {
		require.Equal(r.t, succeeded, r.Command("pay").State, "a short gas limit changed the result: %v", r.Command("pay").LastAttempt)
		r.RequirePaidOnce()
	})
	require.Equal(t, succeeded, r.Execute("pay").State)
	sweep(t, r, "revoke", func(r *R1) sdk.Msg { return r.revoke("buyer", r.Approval) }, all, func(r *R1) {
		r.requireException("approval_revoked", r.Approval)
	})
}

// One bank receipt can pay many invoices. When it is revoked, every one of
// them needs its exception, whatever gas limit the revoker picks. The IDs are
// as long as they may be.
func TestAttack_ReceiptOverManyObligations(t *testing.T) {
	const most = 60
	r := NewR1(New(t))
	terms := r.Terms
	terms.Face, terms.Advance = amount(1_000), amount(900)
	r.Deposit("many", most*900)
	receipt := r.Attest(r.ReceiptStatement("bank-batch", most*1_000), r.ServicerKey)
	var ids []string
	for i := range most {
		name := fmt.Sprintf("S%02d-%s", i, strings.Repeat("x", 60))
		id, reservation := "trade/"+name, "fund/"+name
		commitment := r.Open(id, terms)
		approval := r.Approve(id, terms, commitment, fmt.Sprintf("approval-S%d", i))
		r.Reserve(reservation, id, 900)
		d := r.FundDoc(fmt.Sprintf("S%d", i))
		d.Quantity = amount(900)
		d.Payload = FundPayload(obligations.FundPayload{Obligation: id, Vault: r.Vault, Reservation: reservation, Supplier: terms.Supplier, Denom: Denom, Amount: amount(900), Approval: approval})
		r.Intent = Must[intents.MsgSubmitIntentResponse](r.Chain, SignedIntent(r.Actor("erp"), r.Actor("funder"), d)).IntentId
		r.OK(r.fill("worker", "f", 900))
		_, err := r.Tx(r.CollectMsg(fmt.Sprintf("collect-S%d", i), receipt, obligations.Allocation{Obligation: id, Amount: amount(1_000), SettlementAmount: amount(0)}))
		if err != nil {
			require.ErrorIs(t, err, pledgeway.ErrLimit)
			break
		}
		ids = append(ids, id)
	}
	require.NotEmpty(t, ids)
	t.Logf("one receipt pays at most %d obligations", len(ids))
	every := func(r *R1) {
		r.t.Helper()
		for _, id := range ids {
			require.EqualValues(r.t, 1, r.GetObligation(id).OpenExceptions, "%s has no exception", id)
		}
	}
	for gas := uint64(50_000); gas < 3_000_000; gas += 50_000 {
		r.ForkR1(t, fmt.Sprintf("revoked with %d gas", gas), func(t *testing.T, r *R1) {
			r.GasLimit = gas
			_, err := r.Tx(r.revoke("servicer", receipt))
			r.GasLimit = 0
			if err != nil {
				r.requireValid(receipt, r.Height())
				return
			}
			r.NextBlock(5) // the module may need several blocks
			every(r)
		})
	}
	r.OK(r.revoke("servicer", receipt))
	r.NextBlock(5)
	every(r)
}

// A type that allows partial fills must not split or repeat an advance.
func TestAttack_PartialFillsOfAnAdvance(t *testing.T) {
	r := NewR1(New(t))
	r.Deposit("more", Advance)
	r.OK(&intents.MsgRegisterType{
		Publisher: r.Actor("operator").String(), Name: "trade/fund-partial", Version: 1, Schema: FundSchema,
		Handler: "obligations.fund", FillRule: intents.FillRule_FILL_RULE_PARTIAL,
	})
	d := r.FundDoc("n1")
	d.Type = "trade/fund-partial"
	res, err := Try[intents.MsgSubmitIntentResponse](r.Chain, SignedIntent(r.Actor("erp"), r.Actor("funder"), d))
	if err != nil {
		t.Logf("refused: %v", err)
		return
	}
	r.Intent = res.IntentId
	for i, q := range []int64{1, Advance / 2, Advance / 2, Advance, Advance} {
		before := r.Balance(r.Actor("supplier"), Denom)
		_, err := r.Tx(r.fill("worker", fmt.Sprint("f", i), q))
		paid := r.Balance(r.Actor("supplier"), Denom)
		if err != nil {
			require.Equal(t, before, paid)
		}
		require.Contains(t, []int64{0, Advance}, paid, "a part of the advance was paid")
		filled := int64(0)
		for _, f := range r.GetIntent().Fills {
			filled += f.Quantity.Int64()
		}
		require.Equal(t, int64(Advance)-filled, r.GetIntent().Intent.Remaining.Int64())
		require.Equal(t, filled, paid, "the capacity used is not what was paid")
	}
}

// Parameters belong to governance, and pages stay within them.
func TestAttack_ParamsAndPages(t *testing.T) {
	r := NewR1(New(t))
	r.Attest(r.ApprovalStatement(r.Obligation, r.Terms, r.Commitment, "second"), r.BuyerKey)
	r.Attest(r.ApprovalStatement(r.Obligation, r.Terms, r.Commitment, "third"), r.BuyerKey)
	for i := range 3 {
		r.OK(SignedIntent(r.Actor("erp"), r.Actor("funder"), r.FundDoc(fmt.Sprint("n", i))))
		r.OK(r.count(fmt.Sprint("c", i), "k", "succeed"))
	}
	a, err := r.Attestations().Params(r.Ctx, &attestation.QueryParamsRequest{})
	require.NoError(t, err)
	i, err := r.Intents().Params(r.Ctx, &intents.QueryParamsRequest{})
	require.NoError(t, err)
	p, err := r.Topics().Params(r.Ctx, &topics.QueryParamsRequest{})
	require.NoError(t, err)
	a.Params.MaxPageSize, i.Params.MaxPageSize, p.Params.MaxPageSize = 2, 2, 2
	for _, who := range []string{r.Actor("mallory").String(), r.Actor("operator").String()} {
		r.Fails(&attestation.MsgUpdateParams{Authority: who, Params: a.Params}, nil)
		r.Fails(&intents.MsgUpdateParams{Authority: who, Params: i.Params}, nil)
		r.Fails(&topics.MsgUpdateParams{Authority: who, Params: p.Params}, nil)
	}
	r.OK(&attestation.MsgUpdateParams{Authority: r.Gov(), Params: a.Params},
		&intents.MsgUpdateParams{Authority: r.Gov(), Params: i.Params},
		&topics.MsgUpdateParams{Authority: r.Gov(), Params: p.Params})

	for name, limit := range map[string]uint64{"none": 0, "huge": 1 << 40} {
		page := &query.PageRequest{Limit: limit}
		if as, err := r.Attestations().AttestationsBySubject(r.Ctx, &attestation.QueryAttestationsBySubjectRequest{Audience: r.NS, Subject: r.Obligation, Pagination: page}); err == nil {
			require.Len(t, as.Attestations, 2, name)
			next, err := r.Attestations().AttestationsBySubject(r.Ctx, &attestation.QueryAttestationsBySubjectRequest{Audience: r.NS, Subject: r.Obligation, Pagination: &query.PageRequest{Key: as.Pagination.NextKey}})
			require.NoError(t, err)
			require.Len(t, next.Attestations, 1)
		}
		if is, err := r.Intents().IntentsByPrincipal(r.Ctx, &intents.QueryIntentsByPrincipalRequest{Principal: r.Actor("funder").String(), Pagination: page}); err == nil {
			require.Len(t, is.Intents, 2, name)
		}
		if cs, err := r.Topics().Commands(r.Ctx, &topics.QueryCommandsRequest{Topic: r.Topic, State: pending, Pagination: page}); err == nil {
			require.Len(t, cs.Commands, 2, name)
		}
	}
	all, _ := r.readAll(0, 0)
	require.Len(t, all, 3, "a small page still leads to every entry")
}
