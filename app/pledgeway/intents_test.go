package pledgeway_test

import (
	"encoding/hex"
	"fmt"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	obligations "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// IN1 and B04.
func TestIN1_TwoClientsOneIntentOneFill(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		doc := r.FundDoc("n1")
		first := Must[intents.MsgSubmitIntentResponse](r.Chain, SignedIntent(r.Actor("erp"), r.Actor("funder"), doc))
		r.RequireEvent("IntentOpened", first.IntentId)
		restart()
		second := Must[intents.MsgSubmitIntentResponse](r.Chain, SignedIntent(r.Actor("stranger"), r.Actor("funder"), doc))
		r.Intent = first.IntentId

		r.Claim(t, "both clients read one intent", func(t *testing.T, r *R1) {
			require.False(t, first.Existing)
			require.True(t, second.Existing)
			require.Equal(t, first.IntentId, second.IntentId)
			require.Equal(t, IntentID(doc), first.IntentId, "the documented ID")
			in := r.GetIntent()
			require.Equal(t, doc, in.Intent.Doc, "the terms are kept as signed")
			require.Equal(t, intents.IntentState_INTENT_STATE_OPEN, in.Intent.State)
			require.EqualValues(t, Advance, in.Intent.Remaining.Int64())
			res, err := r.Intents().IntentsByPrincipal(r.Ctx, &intents.QueryIntentsByPrincipalRequest{Principal: r.Actor("funder").String()})
			require.NoError(t, err)
			require.Len(t, res.Intents, 1)
			sb, err := r.Intents().SigningBytes(r.Ctx, &intents.QuerySigningBytesRequest{Doc: doc})
			require.NoError(t, err)
			require.Equal(t, IntentBytes(doc), sb.SigningBytes)
			require.Equal(t, first.IntentId, sb.Id)
		})

		r.Claim(t, "nothing but the whole quantity fills it", func(t *testing.T, r *R1) {
			for _, q := range []int64{0, -1, 1, Advance - 1, Advance + 1, 2 * Advance} {
				r.Fails(r.fill("worker", fmt.Sprint("f", q), q), nil, "filled %d", q)
			}
			r.RequireUnpaid()
		})

		fill := Must[intents.MsgFillResponse](r.Chain, r.fill("worker", "fill-1", Advance))
		r.RequireEvent("IntentFilled", r.Intent, "fill-1", "0")
		r.RequireEvent("IntentClosed", r.Intent, "0")
		restart()

		r.Claim(t, "the first fill exhausts it", func(t *testing.T, r *R1) {
			require.False(t, fill.Existing)
			require.NotEmpty(t, fill.Fill.Effects)
			r.RequirePaidOnce()
			res, err := r.Intents().Fill(r.Ctx, &intents.QueryFillRequest{IntentId: r.Intent, FillId: "fill-1"})
			require.NoError(t, err)
			require.Equal(t, fill.Fill, res.Fill)
		})
		r.Claim(t, "a retry returns the first result", func(t *testing.T, r *R1) {
			again := Must[intents.MsgFillResponse](r.Chain, r.fill("worker", "fill-1", Advance))
			require.True(t, again.Existing)
			require.Equal(t, fill.Fill, again.Fill)
			r.RequirePaidOnce()
		})
		r.Claim(t, "another fill fails", func(t *testing.T, r *R1) {
			r.Fails(r.fill("worker", "fill-2", Advance), nil)
			r.Fails(r.fill("worker", "fill-1", Advance-1), nil, "the fill ID was used with another quantity")
			r.RequirePaidOnce()
		})
		r.Claim(t, "submitting it again does not open it again", func(t *testing.T, r *R1) {
			again := Must[intents.MsgSubmitIntentResponse](r.Chain, SignedIntent(r.Actor("mallory"), r.Actor("funder"), doc))
			require.True(t, again.Existing)
			r.Fails(r.fill("worker", "fill-3", Advance), nil)
			r.RequirePaidOnce()
		})
	})
}

func TestIN1_TheSignatureCoversEveryTerm(t *testing.T) {
	r := NewR1(New(t))
	doc := r.FundDoc("n1")
	good := SignedIntent(r.Actor("mallory"), r.Actor("funder"), doc)
	payload := obligations.FundPayload{
		Obligation: r.Obligation, Vault: r.Vault, Reservation: r.Reservation, Supplier: r.Actor("mallory").String(),
		Denom: Denom, Amount: amount(Advance), Approval: r.Approval,
	}
	for name, alter := range map[string]func(d *intents.IntentDoc){
		"beneficiary": func(d *intents.IntentDoc) { d.Payload = FundPayload(payload) },
		"quantity":    func(d *intents.IntentDoc) { d.Quantity = amount(Advance + 1) },
		"denom":       func(d *intents.IntentDoc) { d.Denom = Denom2 },
		"nonce":       func(d *intents.IntentDoc) { d.Nonce = "n2" },
		"deadline":    func(d *intents.IntentDoc) { d.Deadline.Height++ },
		"principal":   func(d *intents.IntentDoc) { d.Principal = r.Actor("mallory").String() },
		"executors":   func(d *intents.IntentDoc) { d.Executors = []string{r.Actor("mallory").String()} },
		"not before":  func(d *intents.IntentDoc) { d.NotBeforeUnixTime = 1 },
		"type":        func(d *intents.IntentDoc) { d.Type = "trade/other" },
		"schema hash": func(d *intents.IntentDoc) { d.SchemaHash = sum([]byte("other")) },
		"chain":       func(d *intents.IntentDoc) { d.ChainId = "Pledgeway-2" },
	} {
		r.Claim(t, "altered "+name, func(t *testing.T, r *R1) {
			forged := *good
			alter(&forged.Doc)
			r.Fails(&forged, nil)
		})
	}
	r.Claim(t, "a high-s signature", func(t *testing.T, r *R1) {
		forged := *good
		forged.Signature = highS(good.Signature)
		r.Fails(&forged, nil)
	})
	r.Claim(t, "another account cannot leave the signature out", func(t *testing.T, r *R1) {
		r.Fails(&intents.MsgSubmitIntent{Submitter: r.Actor("mallory").String(), Doc: doc}, nil)
	})
	r.Claim(t, "another key cannot sign for the principal", func(t *testing.T, r *R1) {
		r.Fails(SignedIntent(r.Actor("mallory"), r.Actor("mallory"), doc), nil)
	})
	r.Claim(t, "terms the principal did sign still have to be right", func(t *testing.T, r *R1) {
		for name, alter := range map[string]func(d *intents.IntentDoc){
			"another chain":       func(d *intents.IntentDoc) { d.ChainId = "Pledgeway-2" },
			"another schema":      func(d *intents.IntentDoc) { d.SchemaHash = sum([]byte("other")) },
			"no schema":           func(d *intents.IntentDoc) { d.SchemaHash = nil },
			"an unknown version":  func(d *intents.IntentDoc) { d.TypeVersion = 2 },
			"a zero quantity":     func(d *intents.IntentDoc) { d.Quantity = amount(0) },
			"a negative quantity": func(d *intents.IntentDoc) { d.Quantity = amount(-Advance) },
			"a passed deadline":   func(d *intents.IntentDoc) { d.Deadline.Height = r.Height() },
			"a passed time":       func(d *intents.IntentDoc) { d.Deadline.UnixTime = r.Unix() },
		} {
			d := r.FundDoc("signed")
			alter(&d)
			r.Fails(SignedIntent(r.Actor("erp"), r.Actor("funder"), d), nil, name)
		}
	})
	r.Claim(t, "a nonce is used once", func(t *testing.T, r *R1) {
		r.OK(good)
		d := doc
		d.Deadline.Height++
		r.Fails(SignedIntent(r.Actor("erp"), r.Actor("funder"), d), pledgeway.ErrConflict)
	})
	r.Claim(t, "the principal's own transaction needs no second signature", func(t *testing.T, r *R1) {
		d := r.FundDoc("own")
		res := Must[intents.MsgSubmitIntentResponse](r.Chain, &intents.MsgSubmitIntent{Submitter: r.Actor("funder").String(), Doc: d})
		require.Equal(t, IntentID(d), res.IntentId)
	})
}

func TestIN1_ExecutorAndTime(t *testing.T) {
	r := NewR1(New(t))
	open := func(r *R1, alter func(d *intents.IntentDoc)) {
		d := r.FundDoc("n1")
		alter(&d)
		r.Intent = Must[intents.MsgSubmitIntentResponse](r.Chain, SignedIntent(r.Actor("erp"), r.Actor("funder"), d)).IntentId
	}
	r.ForkR1(t, "only a listed executor fills", func(t *testing.T, r *R1) {
		open(r, func(d *intents.IntentDoc) { d.Executors = []string{r.Actor("worker2").String()} })
		r.Fails(r.fill("worker", "f", Advance), pledgeway.ErrUnauthorized)
		r.Enqueue("pay", "f")
		r.requireNotPaid(r.Execute("pay"))
		r.OK(r.fill("worker2", "f", Advance))
		r.RequirePaidOnce()
	})
	r.ForkR1(t, "not before its time", func(t *testing.T, r *R1) {
		open(r, func(d *intents.IntentDoc) { d.NotBeforeUnixTime = r.Unix() + 10 })
		r.NextBlock(1)
		r.Fails(r.fill("worker", "f", Advance), nil)
		r.NextBlock(1)
		r.OK(r.fill("worker", "f", Advance))
		r.RequirePaidOnce()
	})
	for name, deadline := range map[string]func(r *R1) pledgeway.Deadline{
		"height": func(r *R1) pledgeway.Deadline { return r.In(2) },
		"time":   func(r *R1) pledgeway.Deadline { return pledgeway.Deadline{UnixTime: r.Unix() + 10} },
	} {
		r.ForkR1(t, "the last block before a deadline by "+name, func(t *testing.T, r *R1) {
			open(r, func(d *intents.IntentDoc) { d.Deadline = deadline(r) })
			r.NextBlock(1)
			r.Fails(&intents.MsgExpireIntent{Signer: r.Actor("mallory").String(), IntentId: r.Intent}, nil, "expired early")
			r.OK(r.fill("worker", "f", Advance))
			r.RequirePaidOnce()
		})
		r.ForkR1(t, "at a deadline by "+name, func(t *testing.T, r *R1) {
			open(r, func(d *intents.IntentDoc) { d.Deadline = deadline(r) })
			r.Enqueue("pay", "q")
			r.NextBlock(2)
			r.Fails(r.fill("worker", "f", Advance), pledgeway.ErrExpired)
			r.requireNotPaid(r.Execute("pay"))
			r.OK(&intents.MsgExpireIntent{Signer: r.Actor("stranger").String(), IntentId: r.Intent})
			r.RequireEvent("IntentClosed", r.Intent)
			require.Equal(t, intents.IntentState_INTENT_STATE_EXPIRED, r.GetIntent().Intent.State)
			r.Fails(r.fill("worker", "f", Advance), nil)
			r.RequireUnpaid()
			// The money is free again.
			r.OK(&collateral.MsgRelease{Owner: r.Actor("funder").String(), Reservation: r.Reservation})
			require.Equal(t, [3]int64{Advance, Advance, 0}, r.GetAvailable())
		})
	}
}

func TestIN1_TypesAreImmutable(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		restart()
		register := func(publisher, name string, version uint32, schema string) *intents.MsgRegisterType {
			return &intents.MsgRegisterType{
				Publisher: r.Actor(publisher).String(), Name: name, Version: version, Schema: schema,
				Handler: "obligations.fund", FillRule: intents.FillRule_FILL_RULE_EXACT,
			}
		}
		r.Claim(t, "a version cannot be replaced", func(t *testing.T, r *R1) {
			r.Fails(register("operator", r.Type, 1, "another schema"), nil)
			m := register("operator", r.Type, 1, FundSchema)
			m.Handler = "collateral.guarantee"
			r.Fails(m, nil)
			res, err := r.Intents().Type(r.Ctx, &intents.QueryTypeRequest{Name: r.Type, Version: 1})
			require.NoError(t, err)
			require.Equal(t, FundSchema, res.Type.Schema)
			require.Equal(t, sum([]byte(res.Type.Schema)), res.Type.SchemaHash)
			require.Equal(t, "obligations.fund", res.Type.Handler)
		})
		r.Claim(t, "only the namespace owner publishes", func(t *testing.T, r *R1) {
			r.Fails(register("mallory", "trade/evil", 1, "schema"), pledgeway.ErrUnauthorized)
			r.Fails(&intents.MsgDeprecateType{Publisher: r.Actor("mallory").String(), Name: r.Type, Version: 1}, pledgeway.ErrUnauthorized)
		})
		r.Claim(t, "an unknown handler is refused", func(t *testing.T, r *R1) {
			m := register("operator", "trade/odd", 1, "schema")
			m.Handler = "no.such"
			r.Fails(m, nil)
		})
		r.SubmitFunding("before")
		r.OK(&intents.MsgDeprecateType{Publisher: r.Actor("operator").String(), Name: r.Type, Version: 1})
		r.Claim(t, "deprecation stops new intents and keeps old ones", func(t *testing.T, r *R1) {
			r.Fails(SignedIntent(r.Actor("erp"), r.Actor("funder"), r.FundDoc("after")), nil)
			r.OK(r.fill("worker", "f", Advance))
			r.RequirePaidOnce()
		})
	})
}

// IN2, B05 and the acceptance bullets on delivery and a forced bank failure.
func TestIN2_FailedTransferThenOneCredit(t *testing.T) {
	breaks := map[string]func(r *R1) (restore func()){
		"the bank refuses the denom": func(r *R1) func() {
			r.FreezeSends(Denom, true)
			return func() { r.FreezeSends(Denom, false) }
		},
		"the escrow is empty":     func(r *R1) func() { return r.BreakEscrow(Denom) },
		"the bank transfer fails": func(r *R1) func() { return r.FailTransfers(r.Actor("supplier")) },
	}
	for name, fail := range breaks {
		for way, restarts := range map[string]bool{"straight": false, "reimported": true} {
			if restarts && name != "the bank refuses the denom" {
				continue // the others do not outlive the application
			}
			t.Run(name+"/"+way, func(t *testing.T) {
				r := NewR1(New(t))
				restart := func() {
					if restarts {
						r.Restart()
					}
				}
				r.SubmitFunding("n1")
				r.Enqueue("pay", "fill")
				restore := fail(r)
				restart()

				before := r.State(moneyAndRecords...)
				cmd := r.Execute("pay")
				require.Equal(t, topics.CommandState_COMMAND_STATE_PENDING, cmd.State, "%s", cmd.Reason)
				require.EqualValues(t, 1, cmd.Attempts)
				require.NotNil(t, cmd.LastAttempt)
				require.NotEmpty(t, cmd.LastAttempt.Reason)
				require.Equal(t, r.Actor("worker").String(), cmd.LastAttempt.Executor)
				require.Equal(t, before, r.State(moneyAndRecords...), "a failed execution left something behind")
				r.Fails(r.fill("worker", "direct", Advance), nil)
				require.Equal(t, before, r.State(moneyAndRecords...))
				restart()

				restore()
				r.RequireUnpaid()
				cmd = r.Execute("pay")
				require.Equal(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, cmd.State, "%v", cmd.LastAttempt)
				r.RequirePaidOnce()
				restart()

				r.RequirePaidOnce()
				again := r.Execute("pay")
				require.Equal(t, cmd, again)
				r.Enqueue("pay-2", "fill-2")
				require.Equal(t, topics.CommandState_COMMAND_STATE_REJECTED, r.Execute("pay-2").State, "an exhausted intent can never be filled")
				r.RequirePaidOnce()
			})
		}
	}
}

func TestIN2_DeliverTwiceAndASecondFill(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		first := r.Fund()
		restart()
		require.Equal(t, first, r.Execute("pay-R1"), "the second delivery gets the first result")
		second := *r.ExecuteMsg("worker2", "pay-R1")
		require.Equal(t, first, Must[topics.MsgExecuteResponse](r.Chain, &second).Command)
		r.Fails(r.fill("worker", "another", Advance), nil)
		r.Enqueue("pay-other", "another")
		require.Equal(t, topics.CommandState_COMMAND_STATE_REJECTED, r.Execute("pay-other").State)
		r.RequirePaidOnce()
	})
}

// The third acceptance bullet: block order decides.
func TestIN2_CancelAndFillFollowBlockOrder(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		cancel := func(signer string) *intents.MsgCancelIntent {
			return &intents.MsgCancelIntent{Principal: r.Actor(signer).String(), IntentId: r.Intent}
		}
		r.SubmitFunding("n1")
		r.Enqueue("pay", "fill")
		restart()
		r.Fails(cancel("mallory"), pledgeway.ErrUnauthorized)
		res := Must[intents.MsgCancelIntentResponse](r.Chain, cancel("funder"))
		require.EqualValues(t, Advance, res.Released.Int64())
		r.RequireEvent("IntentClosed", r.Intent)
		restart()
		r.Claim(t, "cancelled first: nothing is paid", func(t *testing.T, r *R1) {
			require.Equal(t, topics.CommandState_COMMAND_STATE_REJECTED, r.Execute("pay").State)
			r.Fails(r.fill("worker", "direct", Advance), nil)
			require.Equal(t, intents.IntentState_INTENT_STATE_CANCELLED, r.GetIntent().Intent.State)
			require.Zero(t, r.Balance(r.Actor("supplier"), Denom))
			require.Empty(t, r.GetIntent().Fills)
		})
		r.Claim(t, "a cancelled intent cannot be submitted again", func(t *testing.T, r *R1) {
			d := r.GetIntent().Intent.Doc
			_, _ = r.Tx(SignedIntent(r.Actor("mallory"), r.Actor("funder"), d))
			require.Equal(t, intents.IntentState_INTENT_STATE_CANCELLED, r.GetIntent().Intent.State)
			r.Fails(r.fill("worker", "direct", Advance), nil)
		})
		r.Claim(t, "filled first: the cancellation takes nothing back", func(t *testing.T, r *R1) {
			r.SubmitFunding("n2")
			r.Enqueue("pay-2", "fill")
			require.Equal(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, r.Execute("pay-2").State)
			if res, err := Try[intents.MsgCancelIntentResponse](r.Chain, cancel("funder")); err == nil {
				require.Zero(t, res.Released.Int64())
			}
			r.RequirePaidOnce()
		})
	})
}

const guaranteeSchema = `syntax = "proto3"; message GuaranteePayload { string reservation = 1; string claim_id = 2; string beneficiary = 3; }`

// guarantee sets up a second namespace, "cover", that belongs to the
// guarantor: a vault with 25,000, 20,000 of it reserved, and an open claim.
// Nothing in it needs the operator or governance.
func guarantee(r *R1) (doc intents.IntentDoc) {
	r.t.Helper()
	g := r.Actor("guarantor").String()
	r.OK(&policy.MsgCreateNamespace{Owner: g, Name: "cover"})
	r.OK(&collateral.MsgCreateVault{Owner: g, Id: "cover/main", Handlers: []string{"collateral.guarantee"}, Denoms: []string{Denom}, Backend: collateral.Backend_BACKEND_ESCROW})
	rules := r.VaultRules()
	rules.Scope, rules.Admin, rules.Grants[0].Principal = "cover/main", g, g
	r.OK(&policy.MsgSetRules{Signer: g, Rules: rules})
	r.OK(&collateral.MsgDeposit{Depositor: g, OperationId: "d1", Vault: "cover/main", Amount: sdk.NewInt64Coin(Denom, 25_000)})
	r.OK(&collateral.MsgReserve{
		Signer: g, Id: "cover/G1", Vault: "cover/main", Amount: sdk.NewInt64Coin(Denom, 20_000),
		Beneficiary: r.Actor("claimant").String(), Purpose: "cover/G1", Handler: "collateral.guarantee", Expires: r.In(10_000),
	})
	r.OK(&collateral.MsgOpenClaim{Beneficiary: r.Actor("claimant").String(), Reservation: "cover/G1", ClaimId: "claim-1", Amount: amount(20_000)})
	r.OK(&intents.MsgRegisterType{
		Publisher: g, Name: "cover/guarantee", Version: 1, Schema: guaranteeSchema,
		Handler: "collateral.guarantee", FillRule: intents.FillRule_FILL_RULE_EXACT,
	})
	return intents.IntentDoc{
		ChainId: ChainID, Type: "cover/guarantee", TypeVersion: 1, SchemaHash: sum([]byte(guaranteeSchema)),
		Principal: g, Nonce: "g1", Deadline: r.In(1_000), Denom: Denom, Quantity: amount(20_000),
		Payload: GuaranteePayload(collateral.GuaranteePayload{Reservation: "cover/G1", ClaimId: "claim-1", Beneficiary: r.Actor("claimant").String()}),
	}
}

// IN3 and the first acceptance bullet.
func TestIN3_SecondNamespaceReusesTheModules(t *testing.T) {
	eachWay(t, func(t *testing.T, r *R1, restart func()) {
		doc := guarantee(r)
		restart()
		guarantor, claimant := r.Actor("guarantor"), r.Actor("claimant")

		r.Claim(t, "signing bytes follow from each published schema", func(t *testing.T, r *R1) {
			for name, want := range map[string]string{r.Type: FundSchema, "cover/guarantee": guaranteeSchema} {
				res, err := r.Intents().Type(r.Ctx, &intents.QueryTypeRequest{Name: name, Version: 1})
				require.NoError(t, err)
				require.Equal(t, want, res.Type.Schema)
				require.Equal(t, sum([]byte(want)), res.Type.SchemaHash)
			}
			for _, d := range []intents.IntentDoc{doc, r.FundDoc("any")} {
				res, err := r.Intents().SigningBytes(r.Ctx, &intents.QuerySigningBytesRequest{Doc: d})
				require.NoError(t, err)
				require.Equal(t, hex.EncodeToString(IntentBytes(d)), hex.EncodeToString(res.SigningBytes))
			}
		})
		r.Claim(t, "a signature for one type cannot fill the other", func(t *testing.T, r *R1) {
			fund := r.FundDoc("cross")
			signed := SignedIntent(r.Actor("mallory"), r.Actor("funder"), fund)
			signed.Doc.Type, signed.Doc.SchemaHash = doc.Type, doc.SchemaHash
			r.Fails(signed, nil, "a funding signature opened a guarantee intent")

			signed = SignedIntent(r.Actor("mallory"), guarantor, doc)
			signed.Doc.Type, signed.Doc.SchemaHash = fund.Type, fund.SchemaHash
			r.Fails(signed, nil, "a guarantee signature opened a funding intent")

			// Even the right signature over the wrong payload is no use.
			d := fund
			d.Payload = doc.Payload
			r.Fails(SignedIntent(r.Actor("erp"), r.Actor("funder"), d), nil)
			d = doc
			d.Payload = fund.Payload
			r.Fails(SignedIntent(r.Actor("erp"), guarantor, d), nil)
		})
		r.Claim(t, "cancelled before a fill, it never executes", func(t *testing.T, r *R1) {
			d := doc
			d.Nonce = "cancelled"
			r.Intent = Must[intents.MsgSubmitIntentResponse](r.Chain, SignedIntent(r.Actor("erp"), guarantor, d)).IntentId
			m := r.FillCommand("pay-cancelled", "f")
			m.Body = FillBody(r.Intent, "f", 20_000)
			r.OK(m)
			res := Must[intents.MsgCancelIntentResponse](r.Chain, &intents.MsgCancelIntent{Principal: guarantor.String(), IntentId: r.Intent})
			require.EqualValues(t, 20_000, res.Released.Int64())
			require.Equal(t, topics.CommandState_COMMAND_STATE_REJECTED, r.Execute("pay-cancelled").State)
			r.Fails(r.fill("worker", "f2", 20_000), nil)
			require.Zero(t, r.Balance(claimant, Denom))
		})
		restart()
		r.Claim(t, "the second application pays its claim once", func(t *testing.T, r *R1) {
			r.Intent = Must[intents.MsgSubmitIntentResponse](r.Chain, SignedIntent(r.Actor("erp"), guarantor, doc)).IntentId
			r.OK(r.fill("worker", "f", 20_000))
			require.EqualValues(t, 20_000, r.Balance(claimant, Denom))
			r.OK(r.fill("worker", "f", 20_000))
			r.Fails(r.fill("worker", "g", 20_000), nil)
			require.EqualValues(t, 20_000, r.Balance(claimant, Denom))
			require.EqualValues(t, 5_000+Advance, r.Balance(r.Escrow(), Denom), "R1's money was not touched")
		})
	})
}

// The same with signed transactions: the failed attempt is committed.
func TestIN2_FailedTransferOnALiveChain(t *testing.T) {
	r := NewR1(NewLive(t))
	r.SubmitFunding("n1")
	r.Enqueue("pay", "fill")
	restore := r.FailTransfers(r.Actor("supplier"))
	before := r.State(moneyAndRecords[2:]...)
	cmd := r.Execute("pay")
	require.Equal(t, pending, cmd.State)
	t.Logf("reason: %s", cmd.LastAttempt.Reason)
	require.NotEmpty(t, cmd.LastAttempt.Reason)
	require.Equal(t, before, r.State(moneyAndRecords[2:]...))
	r.RequireUnpaid()
	restore()
	r.Restart()
	r.RequireUnpaid()
	require.Equal(t, cmd, r.Command("pay"))
	require.Equal(t, succeeded, r.Execute("pay").State)
	r.Restart()
	r.Execute("pay")
	r.RequirePaidOnce()
}
