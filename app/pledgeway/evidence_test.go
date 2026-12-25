package pledgeway_test

import (
	"crypto/ed25519"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	obligations "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

func amount(n int64) sdkmath.Int { return sdkmath.NewInt(n) }

// EV1, B03 and the first acceptance bullet of specs/evidence.md.
func TestEV1_OneBuyerCanApproveR1(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		accepted := r.attestation(r.Approval).AcceptedHeight
		restart()

		r.Claim(t, "the accepted commitment and key ID can be read", func(t *testing.T, r *R1) {
			a := r.attestation(r.Approval)
			require.Equal(t, Commitment(ChainID, r.Obligation, r.Terms), r.Commitment, "the documented commitment")
			require.Equal(t, "buyer-1", a.Statement.KeyId)
			require.Equal(t, r.Actor("stranger").String(), a.Submitter, "a relay may submit")
			require.Equal(t, StatementID(a.Statement), a.Id)
			require.Equal(t, r.Approval, a.Id)
			require.Equal(t, BuyerApprovalClaim(obligations.BuyerApproval{
				Obligation: r.Obligation, Commitment: r.Commitment, Supplier: r.Actor("supplier").String(),
				SettlementDenom: Denom, Face: amount(Face), Advance: amount(Advance),
			}), a.Statement.Claims)
			require.True(t, ed25519.Verify(r.BuyerKey.Pub, StatementBytes(a.Statement), a.Signature), "the stored signature still verifies")
			o := r.GetObligation(r.Obligation)
			require.Equal(t, obligations.ObligationState_OBLIGATION_STATE_APPROVED, o.State)
			require.Equal(t, r.Approval, o.Approval)
			require.Equal(t, r.Commitment, o.Commitment)
			require.Equal(t, r.Terms, o.Terms)
		})

		r.Claim(t, "the chain publishes the same signing bytes", func(t *testing.T, r *R1) {
			s := r.attestation(r.Approval).Statement
			res, err := r.Attestations().SigningBytes(r.Ctx, &attestation.QuerySigningBytesRequest{Statement: s})
			require.NoError(t, err)
			require.Equal(t, StatementBytes(s), res.SigningBytes)
			require.Equal(t, r.Approval, res.Id)
		})

		r.Claim(t, "it verifies at its approval height and not before", func(t *testing.T, r *R1) {
			r.requireValid(r.Approval, accepted)
			r.requireValid(r.Approval, r.Height())
			r.requireInvalid(r.Approval, accepted-1, "not_yet_accepted")
		})

		r.Claim(t, "a changed payee fails", func(t *testing.T, r *R1) {
			signed := r.Relay("mallory", r.ApprovalStatement(r.Obligation, r.Terms, r.Commitment, "approval-new"), r.BuyerKey)
			forged := *signed
			terms := r.Terms
			terms.Supplier = r.Actor("mallory").String()
			forged.Statement.Claims = r.ApprovalStatement(r.Obligation, terms, r.Commitment, "approval-new").Claims
			r.Fails(&forged, nil, "the signature does not cover the new payee")

			again := r.ApprovalStatement(r.Obligation, terms, r.Commitment, "approval-R1")
			r.Fails(r.Relay("mallory", again, r.BuyerKey), pledgeway.ErrConflict, "the source ID already has other contents")
		})

		// R2 has R1's terms, so that only the ID keeps them apart.
		r.Claim(t, "the same evidence fails for R2", func(t *testing.T, r *R1) {
			commitment := r.Open("trade/R2", r.Terms)
			require.NotEqual(t, r.Commitment, commitment)
			r.Fails(r.approveMsg("trade/R2", r.Approval), nil, "R1's approval was linked to R2")

			replay := attestation.MsgSubmitAttestation{Submitter: r.Actor("mallory").String(), Statement: r.attestation(r.Approval).Statement, Signature: r.attestation(r.Approval).Signature}
			replay.Statement.Subject = "trade/R2"
			r.Fails(&replay, nil, "the subject is signed")
			require.Equal(t, obligations.ObligationState_OBLIGATION_STATE_PROPOSED, r.GetObligation("trade/R2").State)

			// The control: R2's own approval works.
			r.Approve("trade/R2", r.Terms, commitment, "approval-R2")
			require.Equal(t, obligations.ObligationState_OBLIGATION_STATE_APPROVED, r.GetObligation("trade/R2").State)
		})

		r.Claim(t, "an approval whose claim names other terms does not approve", func(t *testing.T, r *R1) {
			terms := r.Terms
			terms.Supplier = r.Actor("supplier2").String()
			commitment := r.Open("trade/R3", terms)
			for name, claim := range map[string]obligations.BuyerApproval{
				"payee":   {Obligation: "trade/R3", Commitment: commitment, Supplier: r.Actor("supplier").String(), SettlementDenom: Denom, Face: amount(Face), Advance: amount(Advance)},
				"denom":   {Obligation: "trade/R3", Commitment: commitment, Supplier: terms.Supplier, SettlementDenom: Denom2, Face: amount(Face), Advance: amount(Advance)},
				"advance": {Obligation: "trade/R3", Commitment: commitment, Supplier: terms.Supplier, SettlementDenom: Denom, Face: amount(Face), Advance: amount(Advance + 1)},
				"face":    {Obligation: "trade/R3", Commitment: commitment, Supplier: terms.Supplier, SettlementDenom: Denom, Face: amount(Face + 1), Advance: amount(Advance)},
				"terms":   {Obligation: "trade/R3", Commitment: r.Commitment, Supplier: terms.Supplier, SettlementDenom: Denom, Face: amount(Face), Advance: amount(Advance)},
				"ID":      {Obligation: "trade/R1", Commitment: commitment, Supplier: terms.Supplier, SettlementDenom: Denom, Face: amount(Face), Advance: amount(Advance)},
			} {
				s := r.ApprovalStatement("trade/R3", terms, commitment, "approval-R3-"+name)
				s.Claims = BuyerApprovalClaim(claim)
				require.Error(t, r.tryApprove("trade/R3", s, r.BuyerKey), "the claim has another %s", name)
			}
			require.Equal(t, obligations.ObligationState_OBLIGATION_STATE_PROPOSED, r.GetObligation("trade/R3").State)
		})

		r.Claim(t, "the same evidence fails in another namespace", func(t *testing.T, r *R1) {
			replay := attestation.MsgSubmitAttestation{Submitter: r.Actor("mallory").String(), Statement: r.attestation(r.Approval).Statement, Signature: r.attestation(r.Approval).Signature}
			replay.Statement.Audience = "elsewhere"
			r.Fails(&replay, nil, "the audience is signed")

			// A second namespace with an issuer of the same name and key.
			r.OK(&policy.MsgCreateNamespace{Owner: r.Actor("second").String(), Name: "elsewhere"})
			for id, schemas := range map[string][]string{"elsewhere/buyer": {SchemaApproval}, "elsewhere/servicer": {SchemaReceipt}} {
				register := r.RegisterIssuer(id, "buyer", r.BuyerKey, schemas, []string{"elsewhere/*"})
				register.Signer = r.Actor("second").String()
				r.OK(register)
			}
			terms := r.Terms
			terms.BuyerIssuer, terms.ServicerIssuer = "elsewhere/buyer", "elsewhere/servicer"
			commitment := r.Open("elsewhere/R1", terms)
			r.Fails(r.approveMsg("elsewhere/R1", r.Approval), nil, "the approval is for another namespace")

			// Even when the trade buyer signs exactly the other namespace's
			// claim for the trade audience, the other namespace cannot use it.
			s := r.ApprovalStatement("elsewhere/R1", terms, commitment, "approval-elsewhere")
			require.Error(t, r.tryApprove("elsewhere/R1", s, r.BuyerKey), "the statement's audience is trade")
			require.Equal(t, obligations.ObligationState_OBLIGATION_STATE_PROPOSED, r.GetObligation("elsewhere/R1").State)
		})

		r.Claim(t, "the same evidence fails on another chain", func(t *testing.T, r *R1) {
			s := r.ApprovalStatement(r.Obligation, r.Terms, r.Commitment, "approval-chain")
			s.ChainId = "Pledgeway-2"
			r.Fails(r.Relay("mallory", s, r.BuyerKey), nil, "a statement for another chain was accepted")
			s.ChainId = ""
			r.Fails(r.Relay("mallory", s, r.BuyerKey), nil, "a statement for no chain was accepted")
		})

		r.Claim(t, "the original stays valid and is not counted twice", func(t *testing.T, r *R1) {
			r.requireValid(r.Approval, r.Height())
			require.Len(t, r.about(r.Obligation, SchemaApproval), 1)
			r.RequireUnpaid()
		})
	})
}

func TestEV1_OnlyRegisteredAuthorityCounts(t *testing.T) {
	r := NewR1(New(t))
	base := func(source string) attestation.Statement {
		return r.ApprovalStatement(r.Obligation, r.Terms, r.Commitment, source)
	}

	r.Claim(t, "only the namespace owner registers an issuer", func(t *testing.T, r *R1) {
		m := r.RegisterIssuer("trade/fake", "mallory", NewKey("fake"), []string{SchemaApproval}, []string{"trade/*"})
		m.Signer = r.Actor("mallory").String()
		r.Fails(m, pledgeway.ErrUnauthorized)
		again := r.RegisterIssuer(r.Issuer, "mallory", NewKey("fake"), []string{SchemaApproval}, []string{"trade/*"})
		r.Fails(again, nil, "an issuer ID was registered twice")
	})
	r.Claim(t, "an unregistered key cannot sign", func(t *testing.T, r *R1) {
		r.Fails(r.Relay("mallory", base("k1"), NewKey("unknown")), nil)
		wrong := NewKey("mallory")
		wrong.ID = "buyer-1"
		r.Fails(r.Relay("mallory", base("k2"), wrong), nil, "a signature by other key material passed")
	})
	r.Claim(t, "a schema or subject outside the scope fails", func(t *testing.T, r *R1) {
		s := base("scope-1")
		s.Schema = SchemaReceipt
		r.Fails(r.Relay("mallory", s, r.BuyerKey), nil, "the buyer may not attest receipts")
		s = base("scope-2")
		s.Schema = "pledge.buyer_approval/2"
		r.Fails(r.Relay("mallory", s, r.BuyerKey), nil, "version 2 is not registered")
		s = base("scope-3")
		s.Subject = "elsewhere/R1"
		r.Fails(r.Relay("mallory", s, r.BuyerKey), nil, "the subject is outside the scope")
	})
	r.Claim(t, "an exact subject scope covers only that subject", func(t *testing.T, r *R1) {
		key := NewKey("narrow-1")
		r.OK(r.RegisterIssuer("trade/narrow", "buyer", key, []string{SchemaApproval}, []string{"trade/R1"}))
		s := base("narrow")
		s.Issuer, s.Subject = "trade/narrow", "trade/R10"
		r.Fails(r.Relay("mallory", s, key), nil)
		s.Subject = "trade/R1"
		r.OK(r.Relay("mallory", s, key))
	})
	r.Claim(t, "a statement expires at equality", func(t *testing.T, r *R1) {
		s := base("expiry")
		s.Expires = r.In(2)
		id := r.Attest(s, r.BuyerKey)
		late := base("expiry-late")
		late.Expires = r.In(2)
		r.NextBlock(1)
		r.requireValid(id, r.Height())
		r.NextBlock(1)
		r.requireInvalid(id, r.Height(), "expired")
		r.requireValid(id, r.Height()-1)
		r.Fails(r.Relay("mallory", late, r.BuyerKey), nil, "an expired statement was accepted")

		s = base("expiry-time")
		s.Expires = pledgeway.Deadline{UnixTime: r.Unix() + 10}
		id = r.Attest(s, r.BuyerKey)
		r.NextBlock(1)
		r.requireValid(id, r.Height())
		r.NextBlock(1)
		r.requireInvalid(id, r.Height(), "expired")
		r.requireValid(id, r.Height()-1)
	})
	r.Claim(t, "both key types work and a secp256k1 signature must be low-s", func(t *testing.T, r *R1) {
		key := NewSecpKey("secp-1")
		r.OK(r.RegisterIssuer("trade/secp", "buyer", key, []string{SchemaApproval}, []string{"trade/*"}))
		s := base("secp")
		s.Issuer = "trade/secp"
		good := r.Relay("stranger", s, key)
		bad := *good
		bad.Signature = highS(good.Signature)
		r.Fails(&bad, nil, "a high-s signature was accepted")
		r.OK(good)
	})
}

// EV2, B05 and the second half of the third acceptance bullet.
func TestEV2_RevokedBeforeExecutionPaysNothing(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		r.SubmitFunding("n1")
		r.Enqueue("pay", "fill")
		restart()
		accepted := r.attestation(r.Approval).AcceptedHeight
		r.Fails(r.revoke("mallory", r.Approval), pledgeway.ErrUnauthorized)
		r.Fails(r.revoke("supplier", r.Approval), pledgeway.ErrUnauthorized)
		r.NextBlock(1)
		r.requireValid(r.Approval, r.Height())
		r.OK(r.revoke("buyer", r.Approval))
		r.RequireEvent("EvidenceRevoked", r.Approval)
		revoked := r.Height()
		restart()

		r.Claim(t, "execution pays nothing and says why", func(t *testing.T, r *R1) {
			cmd := r.Execute("pay")
			r.requireNotPaid(cmd)
			require.Equal(t, topics.CommandState_COMMAND_STATE_REJECTED, cmd.State, "no later change can make a revoked approval good")
			require.NotEmpty(t, cmd.Reason)
		})
		r.Claim(t, "no other way pays either", func(t *testing.T, r *R1) {
			r.Fails(r.fill("worker", "direct", Advance), nil)
			r.Enqueue("pay-again", "fill-again")
			r.requireNotPaid(r.Execute("pay-again"))
			r.requireNotPaid(r.Execute("pay"))
		})
		r.Claim(t, "the record keeps its terms and both answers", func(t *testing.T, r *R1) {
			a := r.attestation(r.Approval)
			require.Equal(t, revoked, a.RevokedHeight)
			require.Equal(t, "invoice withdrawn", a.RevokeReason)
			require.Equal(t, "buyer-1", a.Statement.KeyId)
			r.requireValid(r.Approval, accepted)
			r.requireInvalid(r.Approval, revoked, "revoked")
			r.requireInvalid(r.Approval, r.Height(), "revoked")
		})
	})
}

func TestEV2_AnApprovalThatExpiredPaysNothing(t *testing.T) {
	r := NewR1(New(t))
	commitment := r.Open("trade/R2", r.Terms)
	s := r.ApprovalStatement("trade/R2", r.Terms, commitment, "short")
	s.Expires = r.In(3)
	r.Deposit("d2", Advance)
	r.Reserve("fund/R2", "trade/R2", Advance)
	two := r.With(r.Chain)
	two.Obligation, two.Reservation = "trade/R2", "fund/R2"
	two.Approval = r.Attest(s, r.BuyerKey)
	r.OK(r.approveMsg("trade/R2", two.Approval))
	two.SubmitFunding("n2")
	two.Enqueue("pay", "fill")
	two.ForkR1(t, "one block before", func(t *testing.T, r *R1) {
		r.NextBlock(2)
		require.Equal(t, succeeded, r.Execute("pay").State)
	})
	two.ForkR1(t, "at the expiry", func(t *testing.T, r *R1) {
		r.NextBlock(3)
		require.Equal(t, rejected, r.Execute("pay").State)
		r.Fails(r.fill("worker", "direct", Advance), nil)
		require.Zero(t, r.Balance(r.Actor("supplier"), Denom))
	})
}

func TestEV2_RecoveryAccountMayRevoke(t *testing.T) {
	r := NewR1(New(t))
	r.OK(r.revoke("issuer-recovery", r.Approval))
	r.requireInvalid(r.Approval, r.Height(), "revoked")
}

func TestEV2_RevokedAfterFundingKeepsTheMoneyAndOpensAnException(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		r.Fund()
		restart()
		journal := r.Journal()
		bank := r.Balance(r.Actor("funder"), Denom)
		r.OK(r.revoke("buyer", r.Approval))
		restart()
		r.RequirePaidOnce()
		require.Equal(t, bank, r.Balance(r.Actor("funder"), Denom))
		require.Equal(t, journal, r.Journal()[:len(journal)], "the original postings stay")
		r.requireException("approval_revoked", r.Approval)
		require.Equal(t, obligations.ObligationState_OBLIGATION_STATE_FUNDED, r.GetObligation(r.Obligation).State)
	})
}

func TestEV2_RotatedKeyKeepsHistory(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		accepted := r.attestation(r.Approval).AcceptedHeight
		next := NewKey("buyer-2")
		rotate := &attestation.MsgRotateKey{Signer: r.Actor("buyer").String(), Issuer: r.Issuer, NewKey: next.Record(), RetireKeyId: "buyer-1"}
		stolen := *rotate
		stolen.Signer = r.Actor("mallory").String()
		stolen.NewKey = NewKey("mallory").Record()
		r.Fails(&stolen, pledgeway.ErrUnauthorized)
		r.OK(rotate)
		r.RequireEvent("IssuerChanged", r.Issuer)
		retired := r.Height()
		restart()

		r.Claim(t, "the historical signature verifies at its height", func(t *testing.T, r *R1) {
			r.requireValid(r.Approval, accepted)
			r.requireValid(r.Approval, r.Height())
			res, err := r.Attestations().Issuer(r.Ctx, &attestation.QueryIssuerRequest{Id: r.Issuer})
			require.NoError(t, err)
			require.Len(t, res.Keys, 2)
			for _, k := range res.Keys {
				require.Equal(t, r.Issuer, k.Issuer)
				if k.KeyId == "buyer-1" {
					require.Equal(t, retired, k.RetiredHeight)
					require.Less(t, k.ValidFromHeight, accepted+1)
					a := r.attestation(r.Approval)
					require.True(t, ed25519.Verify(k.PublicKey, StatementBytes(a.Statement), a.Signature))
				} else {
					require.Equal(t, "buyer-2", k.KeyId)
					require.Equal(t, retired, k.ValidFromHeight)
					require.Zero(t, k.RetiredHeight)
				}
			}
		})
		r.Claim(t, "the retired key signs nothing new", func(t *testing.T, r *R1) {
			s := r.ApprovalStatement(r.Obligation, r.Terms, r.Commitment, "after-rotation")
			r.Fails(r.Relay("mallory", s, r.BuyerKey), nil)
			r.OK(r.Relay("stranger", s, next))
		})
		r.Claim(t, "a key ID cannot get other material", func(t *testing.T, r *R1) {
			other := NewKey("other")
			for _, id := range []string{"buyer-1", "buyer-2"} {
				other.ID = id
				r.Fails(&attestation.MsgRotateKey{Signer: r.Actor("buyer").String(), Issuer: r.Issuer, NewKey: other.Record()}, nil)
			}
		})
		r.Claim(t, "a second signature makes no second record", func(t *testing.T, r *R1) {
			res := Must[attestation.MsgSubmitAttestationResponse](r.Chain, r.Relay("mallory", r.attestation(r.Approval).Statement, next))
			require.True(t, res.Existing)
			require.Equal(t, r.Approval, res.Id)
			require.Equal(t, "buyer-1", r.attestation(r.Approval).Statement.KeyId, "the original record stays")
		})
		r.Claim(t, "the approval still pays", func(t *testing.T, r *R1) {
			r.Fund()
			r.RequirePaidOnce()
		})
	})
}

func TestEV2_CompromisedKey(t *testing.T) {
	report := func(r *R1, height int64) *attestation.MsgReportKey {
		return &attestation.MsgReportKey{Signer: r.Actor("issuer-recovery").String(), Issuer: r.Issuer, KeyId: "buyer-1", CompromisedHeight: height}
	}
	t.Run("before funding, what it signed from that height is worthless", func(t *testing.T) {
		eachWay(t, func(t *testing.T, r *R1, restart func()) {
			accepted := r.attestation(r.Approval).AcceptedHeight
			r.SubmitFunding("n1")
			r.Enqueue("pay", "fill")
			stranger := report(r, accepted)
			stranger.Signer = r.Actor("mallory").String()
			r.Fails(stranger, pledgeway.ErrUnauthorized)
			r.OK(report(r, accepted))
			restart()
			r.requireInvalid(r.Approval, r.Height(), "key_compromised")
			r.requireNotPaid(r.Execute("pay"))
		})
	})
	t.Run("what it signed before that height still counts", func(t *testing.T) {
		r := NewR1(New(t))
		r.NextBlock(3)
		r.OK(report(r, r.Height()))
		r.requireValid(r.Approval, r.Height())
		r.Fund()
		r.RequirePaidOnce()
	})
	t.Run("after funding, an exception opens and the money stays", func(t *testing.T) {
		eachWay(t, func(t *testing.T, r *R1, restart func()) {
			r.Fund()
			r.OK(report(r, r.attestation(r.Approval).AcceptedHeight))
			restart()
			r.NextBlock(2) // telling the consumers may take a few blocks
			r.RequirePaidOnce()
			require.Len(t, r.Exceptions(), 1)
			require.Equal(t, r.Approval, r.Exceptions()[0].Reference)
		})
	})
}

// EV3, B06 and the second acceptance bullet.
func TestEV3_TwoRelayersMakeOneReceipt(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		r.Fund()
		s := r.ReceiptStatement("bank-ref-1", Face)
		first := Must[attestation.MsgSubmitAttestationResponse](r.Chain, r.Relay("stranger", s, r.ServicerKey))
		r.RequireEvent("EvidenceAccepted", first.Id)
		require.False(t, first.Existing)
		restart()
		second := Must[attestation.MsgSubmitAttestationResponse](r.Chain, r.Relay("mallory", s, r.ServicerKey))
		require.True(t, second.Existing)
		require.Equal(t, first.Id, second.Id)
		require.Equal(t, StatementID(s), first.Id)

		r.Claim(t, "one record exists and keeps its first submitter", func(t *testing.T, r *R1) {
			require.Len(t, r.about(r.Obligation, SchemaReceipt), 1)
			require.Equal(t, r.Actor("stranger").String(), r.attestation(first.Id).Submitter)
			res, err := r.Attestations().AttestationBySource(r.Ctx, &attestation.QueryAttestationBySourceRequest{
				Issuer: r.Servicer, Family: "pledge.cleared_receipt", SourceRecordId: "bank-ref-1",
			})
			require.NoError(t, err)
			require.Equal(t, first.Id, res.Attestation.Id)
		})
		r.Claim(t, "a changed amount under the same source fails", func(t *testing.T, r *R1) {
			r.Fails(r.Relay("mallory", r.ReceiptStatement("bank-ref-1", Face+1), r.ServicerKey), pledgeway.ErrConflict)
		})
		r.Claim(t, "a new delivery of the same source makes no second record", func(t *testing.T, r *R1) {
			later := s
			later.IssuedUnixTime++
			_, _ = r.Tx(r.Relay("mallory", later, r.ServicerKey))
			later = s
			later.Subject = "trade/R2"
			r.Fails(r.Relay("mallory", later, r.ServicerKey), pledgeway.ErrConflict, "one receipt was attested about two subjects")
			require.Len(t, r.about(r.Obligation, SchemaReceipt), 1)
			require.Empty(t, r.about("trade/R2", SchemaReceipt))
		})
		r.Claim(t, "the receipt is collected once", func(t *testing.T, r *R1) {
			whole := obligations.Allocation{Obligation: r.Obligation, Amount: amount(Face), SettlementAmount: amount(0)}
			r.OK(r.CollectMsg("op-1", first.Id, whole))
			r.OK(r.CollectMsg("op-1", first.Id, whole)) // an exact retry
			r.Fails(r.CollectMsg("op-2", first.Id, whole), nil, "a receipt was collected under a second operation")
			o := r.GetObligation(r.Obligation)
			require.EqualValues(t, Face, o.Cleared.Int64())
			require.Zero(t, o.Remitted.Int64())
		})
	})
}

func TestEV3_CorrectionKeepsBothVersions(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		r.Fund()
		old := r.Collect("bank-ref-1", Face)
		journal := r.Journal()
		posted := r.Height()
		r.NextBlock(1)
		restart()

		correction := r.ReceiptStatement("bank-ref-1", Face-10_000)
		correction.Corrects = old
		r.Claim(t, "only the issuer corrects", func(t *testing.T, r *R1) {
			r.Fails(r.Relay("mallory", correction, NewKey("mallory")), nil)
			r.requireValid(old, r.Height())
		})
		// The spec does not say whether a correction repeats the source ID.
		res, err := Try[attestation.MsgSubmitAttestationResponse](r.Chain, r.Relay("stranger", correction, r.ServicerKey))
		if err != nil {
			t.Logf("a correction under the original source ID is refused: %v", err)
			correction.SourceRecordId = "bank-ref-1-corrected"
			res = Must[attestation.MsgSubmitAttestationResponse](r.Chain, r.Relay("stranger", correction, r.ServicerKey))
		}
		corrected := r.Height()
		restart()

		r.Claim(t, "both versions are kept", func(t *testing.T, r *R1) {
			require.NotEqual(t, old, res.Id)
			require.Equal(t, res.Id, r.attestation(old).CorrectedBy)
			require.Equal(t, old, r.attestation(res.Id).Statement.Corrects)
			require.Equal(t, ReceiptClaim("USD", Face), r.attestation(old).Statement.Claims)
			require.Equal(t, ReceiptClaim("USD", Face-10_000), r.attestation(res.Id).Statement.Claims)
			require.Len(t, r.about(r.Obligation, SchemaReceipt), 2)
			r.requireValid(old, posted)
			r.requireInvalid(old, corrected, "corrected")
			r.requireValid(res.Id, corrected)
		})
		r.Claim(t, "an exception opens and the posting stays", func(t *testing.T, r *R1) {
			r.requireException("receipt_corrected", old)
			require.Equal(t, journal, r.Journal()[:len(journal)])
			require.EqualValues(t, Face, r.GetObligation(r.Obligation).Cleared.Int64())
		})
		r.Claim(t, "a retry or a second correction changes nothing", func(t *testing.T, r *R1) {
			again := Must[attestation.MsgSubmitAttestationResponse](r.Chain, r.Relay("mallory", correction, r.ServicerKey))
			require.True(t, again.Existing)
			require.Equal(t, res.Id, again.Id)
			fork := correction
			fork.Claims = ReceiptClaim("USD", 1)
			r.Fails(r.Relay("mallory", fork, r.ServicerKey), nil, "one record got two corrections")
			r.requireException("receipt_corrected", old)
		})
		r.Claim(t, "the corrected receipt cannot be collected again", func(t *testing.T, r *R1) {
			r.Fails(r.CollectMsg("old-again", old, obligations.Allocation{Obligation: r.Obligation, Amount: amount(1), SettlementAmount: amount(0)}), nil)
		})
	})
}

func TestEV3_RevokedReceiptOpensAnException(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		r.Fund()
		id := r.Collect("bank-ref-1", Face)
		journal := r.Journal()
		restart()
		r.OK(r.revoke("servicer", id))
		restart()
		r.requireException("receipt_revoked", id)
		require.Equal(t, journal, r.Journal()[:len(journal)])
		require.EqualValues(t, Face, r.GetObligation(r.Obligation).Cleared.Int64())
		r.RequirePaidOnce()
	})
}

func TestEV3_AnUnpostedReceiptOpensNothing(t *testing.T) {
	r := NewR1(New(t))
	r.Fund()
	id := r.Attest(r.ReceiptStatement("bank-ref-9", Face), r.ServicerKey)
	r.OK(r.revoke("servicer", id))
	require.Empty(t, r.Exceptions())
	r.Fails(r.CollectMsg("op", id, obligations.Allocation{Obligation: r.Obligation, Amount: amount(Face), SettlementAmount: amount(0)}), nil, "a revoked receipt was collected")
	require.Zero(t, r.GetObligation(r.Obligation).Cleared.Int64())
}
