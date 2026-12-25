package pledgeway_test

import (
	"fmt"
	"math/rand"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	agents "github.com/terra-money/core/v2/x/agents/types"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	risk "github.com/terra-money/core/v2/x/operationalrisk/types"
	payments "github.com/terra-money/core/v2/x/payments/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policy "github.com/terra-money/core/v2/x/policy/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// cPay is a chain on which several accounts pay charges from a vault each.
type cPay struct{ *Chain }

func (p cPay) with(c *Chain) cPay { return cPay{c} }

func (p cPay) vault(who string) string { return "pay-" + who + "/v" }

func (p cPay) reservation(from, to string) string { return "pay-" + from + "/to-" + to }

// open gives an account a vault with a reservation for each payee.
func (p cPay) open(who string, each int64, payees ...string) {
	p.t.Helper()
	me := p.Actor(who).String()
	p.OK(&policy.MsgCreateNamespace{Owner: me, Name: "pay-" + who})
	p.OK(&collateral.MsgCreateVault{Owner: me, Id: p.vault(who), Handlers: []string{expected.HandlerSettle, expected.HandlerJobPay}, Denoms: []string{Denom}, Backend: collateral.Backend_BACKEND_ESCROW})
	p.OK(&policy.MsgSetRules{Signer: me, Rules: policy.Rules{
		Scope: p.vault(who), Admin: me, Guardian: p.Actor("guardian").String(),
		Recovery:          []string{p.Actor("recovery1").String(), p.Actor("recovery2").String(), p.Actor("recovery3").String()},
		RecoveryThreshold: 2, RelaxationDelayBlocks: 10, Reason: "fixture",
		Grants: []policy.Grant{{Principal: me, MaxAmount: cInt(0), Actions: []string{"collateral.consume", "collateral.withdraw", "collateral.reserve"}}},
	}})
	p.OK(bDepositMsg(p.Chain, who, "in", p.vault(who), each*int64(len(payees))))
	for _, to := range payees {
		p.OK(&collateral.MsgReserve{Signer: me, Id: p.reservation(who, to), Vault: p.vault(who), Amount: sdk.NewInt64Coin(Denom, each), Beneficiary: p.Actor(to).String(),
			Purpose: "charges", Handler: expected.HandlerSettle, Expires: p.In(100_000), AllowPartial: true})
	}
}

func cNewPay(t *testing.T) cPay {
	p := cPay{New(t)}
	p.NextBlock(1)
	p.OK(&policy.MsgCreateNamespace{Owner: p.Actor("operator").String(), Name: "x402"})
	p.OK(&intents.MsgRegisterType{Publisher: p.Actor("operator").String(), Name: "x402/exact", Version: 1, Schema: payments.IntentSchema,
		Handler: expected.HandlerSettle, FillRule: intents.FillRule_FILL_RULE_EXACT})
	p.open("funder", 1_000, "supplier", "supplier2", "guarantor")
	p.open("guarantor", 1_000, "supplier", "supplier2", "funder")
	return p
}

func (p cPay) charge(id, payee string, amount int64) payments.Charge {
	return payments.Charge{ChainId: ChainID, Scheme: payments.SchemeExact, Id: id, Payee: p.Actor(payee).String(), Denom: Denom, Amount: cInt(amount),
		ResourceHash: sum([]byte("GET /" + id)), Expires: pledgeway.Deadline{UnixTime: 1_900_000_000}}
}

func (p cPay) doc(payer, payee, nonce string, charge payments.Charge) intents.IntentDoc {
	p.t.Helper()
	b, err := (&payments.SettlePayload{Vault: p.vault(payer), Reservation: p.reservation(payer, payee), Charge: charge}).Marshal()
	require.NoError(p.t, err)
	return intents.IntentDoc{ChainId: ChainID, Type: "x402/exact", TypeVersion: 1, SchemaHash: sum([]byte(payments.IntentSchema)),
		Principal: p.Actor(payer).String(), Nonce: nonce, Deadline: pledgeway.Deadline{UnixTime: 1_900_000_000}, Denom: charge.Denom, Quantity: charge.Amount, Payload: b}
}

func (p cPay) settle(relay, payer string, doc intents.IntentDoc) *payments.MsgSettlePayment {
	in := SignedIntent(p.Actor(relay), p.Actor(payer), doc)
	return &payments.MsgSettlePayment{Submitter: in.Submitter, Doc: doc, PublicKey: in.PublicKey, Signature: in.Signature}
}

var cPayModules = cModules

func (p cPay) refused(msg sdk.Msg, want error, why ...any) {
	p.t.Helper()
	money, state := bSnap(p.Chain), p.State(cPayModules...)
	p.Fails(msg, want, why...)
	bUnmoved(p.Chain, money)
	require.Equal(p.t, state, p.State(cPayModules...), why...)
}

func (p cPay) restart() {
	p.t.Helper()
	cRestart(p.Chain)
}

// PA1 and PA2 through every entry: the settle message, a plain intent filled
// directly and a queued command. One charge moves its amount once.
func TestC_ChargeIsPaidOnceByEveryRoute(t *testing.T) {
	p := cNewPay(t)
	c := p.charge("c1", "supplier", 10)
	open := func(nonce string) string {
		doc := p.doc("funder", "supplier", nonce, c)
		return Must[intents.MsgSubmitIntentResponse](p.Chain, SignedIntent(p.Actor("erp"), p.Actor("funder"), doc)).IntentId
	}
	first, second := open("n1"), open("n2")
	p.OK(&topics.MsgCreateTopic{Owner: p.Actor("operator").String(), Topic: topics.Topic{Id: "x402/q", Visibility: topics.Visibility_VISIBILITY_PUBLIC,
		Publishers: []string{p.Actor("erp").String()}, Executors: []string{p.Actor("worker").String()}, Handlers: []string{"intents.fill"}}})
	p.OK(&topics.MsgEnqueue{Publisher: p.Actor("erp").String(), Topic: "x402/q", CommandId: "q", Handler: "intents.fill", HandlerVersion: 1, Body: FillBody(second, "z", 10), Deadline: p.In(500)})
	before := bSnap(p.Chain)
	p.refused(bFill(p.Chain, "worker", first, "a", 9), nil, "part of a charge")
	p.OK(bFill(p.Chain, "worker", first, "a", 10))
	check := func(t *testing.T, p cPay) {
		for _, m := range []sdk.Msg{bFill(p.Chain, "worker", second, "a", 10), bFill(p.Chain, "worker", second, payments.FillID, 10), bFill(p.Chain, "worker", first, "b", 10)} {
			p.refused(m, nil)
		}
		p.OK(&topics.MsgExecute{Executor: p.Actor("worker").String(), Topic: "x402/q", CommandId: "q"})
		for i, relay := range []string{"erp", "worker", "mallory"} {
			res := Must[payments.MsgSettlePaymentResponse](p.Chain, p.settle(relay, "funder", p.doc("funder", "supplier", fmt.Sprint("again", i), c)))
			require.True(t, res.Existing)
		}
		bMoved(p.Chain, before, map[string]int64{"supplier": 10, bEscrow: -10})

		// Other terms or another payer under the same ID get no receipt.
		dear := c
		dear.Amount = cInt(11)
		p.refused(p.settle("erp", "funder", p.doc("funder", "supplier", "n3", dear)), pledgeway.ErrConflict)
		p.refused(p.settle("erp", "guarantor", p.doc("guarantor", "supplier", "n3", c)), pledgeway.ErrConflict)
		// The first nonce is spent, also for another charge.
		p.refused(p.settle("erp", "funder", p.doc("funder", "supplier", "n1", p.charge("c2", "supplier", 10))), nil)
	}
	p.Fork(t, "running", func(t *testing.T, c *Chain) { check(t, p.with(c)) })
	p.Fork(t, "restarted", func(t *testing.T, c *Chain) { q := p.with(c); q.restart(); check(t, q) })
}

// PA1: nothing in a signed payment can be changed, and it is good on one chain.
func TestC_PaymentCannotBeAltered(t *testing.T) {
	p := cNewPay(t)
	doc := p.doc("funder", "supplier", "n1", p.charge("c1", "supplier", 10))
	good := p.settle("erp", "funder", doc)
	for name, edit := range map[string]func(*payments.Charge){
		"payee":    func(c *payments.Charge) { c.Payee = p.Actor("supplier2").String() },
		"amount":   func(c *payments.Charge) { c.Amount = cInt(11) },
		"id":       func(c *payments.Charge) { c.Id = "c2" },
		"resource": func(c *payments.Charge) { c.ResourceHash = sum([]byte("else")) },
		"chain":    func(c *payments.Charge) { c.ChainId = "Pledgeway-2" },
		"expired":  func(c *payments.Charge) { c.Expires = pledgeway.Deadline{UnixTime: 1} },
		"refund":   func(c *payments.Charge) { c.RefundOf = "c0" },
		"scheme":   func(c *payments.Charge) { c.Scheme = "upto" },
	} {
		c := p.charge("c1", "supplier", 10)
		edit(&c)
		m := *good
		m.Doc = p.doc("funder", "supplier", "n1", c)
		p.refused(&m, nil, name)
		if name == "chain" || name == "expired" || name == "refund" || name == "payee" || name == "scheme" {
			p.refused(p.settle("erp", "funder", m.Doc), nil, name+", signed again")
		}
	}
	m := *good
	m.Doc.Quantity = cInt(1)
	p.refused(&m, nil, "the document's quantity")
	p.refused(p.settle("erp", "funder", m.Doc), nil, "a quantity that is not the charge")
	m = *good
	m.Signature = highS(good.Signature)
	p.refused(&m, nil, "the other form of the signature")
	// Someone else's vault and reservation.
	b, err := (&payments.SettlePayload{Vault: p.vault("funder"), Reservation: p.reservation("funder", "supplier"), Charge: p.charge("c9", "supplier", 10)}).Marshal()
	require.NoError(t, err)
	theirs := p.doc("guarantor", "supplier", "n1", p.charge("c9", "supplier", 10))
	theirs.Payload = b
	p.refused(p.settle("erp", "guarantor", theirs), nil, "another's vault")

	other := p.Clone("Pledgeway-2")
	other.Fails(good, nil, "on another chain")
	p.OK(good)
}

// A payment that cannot arrive leaves the charge unpaid, and one that can
// later pays once.
func TestC_FailedPaymentLeavesNoReceipt(t *testing.T) {
	p := cNewPay(t)
	m := p.settle("erp", "funder", p.doc("funder", "supplier", "n1", p.charge("c1", "supplier", 10)))
	restore := p.FailTransfers(p.Actor("supplier"))
	p.refused(m, nil)
	restore()
	p.FreezeSends(Denom, true)
	p.refused(m, nil)
	p.FreezeSends(Denom, false)
	p.OK(bPause(p.Chain, "guardian", p.vault("funder"), "collateral.consume"))
	p.refused(m, pledgeway.ErrHeld)
	p.restart()
	p.refused(m, pledgeway.ErrHeld)
	bRelax(p.Chain, p.vault("funder"), policy.Relaxation{LiftPauses: []string{"collateral.consume"}})
	before := bSnap(p.Chain)
	p.OK(m)
	p.OK(m)
	bMoved(p.Chain, before, map[string]int64{"supplier": 10, bEscrow: -10})
}

// A refund goes from payee to payer, and all of them together return no more
// than was paid.
func TestC_RefundsNeverExceedTheCharge(t *testing.T) {
	p := cNewPay(t)
	pay := func(p cPay, payer, payee, id, refundOf string, amount int64) *payments.MsgSettlePayment {
		c := p.charge(id, payee, amount)
		c.RefundOf = refundOf
		return p.settle("erp", payer, p.doc(payer, payee, "n-"+id, c))
	}
	before := bSnap(p.Chain)
	p.OK(pay(p, "funder", "guarantor", "c1", "", 100))
	p.refused(pay(p, "guarantor", "funder", "r0", "c0", 1), nil, "of an unknown charge")
	p.refused(pay(p, "guarantor", "supplier", "r0", "c1", 1), nil, "to somebody else")
	p.refused(pay(p, "funder", "guarantor", "r0", "c1", 1), nil, "by the payer")
	p.OK(pay(p, "guarantor", "funder", "r1", "c1", 60))
	require.True(t, Must[payments.MsgSettlePaymentResponse](p.Chain, pay(p, "guarantor", "funder", "r1", "c1", 60)).Existing)
	p.restart()
	p.refused(pay(p, "guarantor", "funder", "r2", "c1", 41), nil, "too much together")

	// Two refunds of the rest are both open. Only one can pay.
	open := func(id string) string {
		c := p.charge(id, "funder", 40)
		c.RefundOf = "c1"
		return Must[intents.MsgSubmitIntentResponse](p.Chain, SignedIntent(p.Actor("erp"), p.Actor("guarantor"), p.doc("guarantor", "funder", "n-"+id, c))).IntentId
	}
	one, two := open("r3"), open("r4")
	p.OK(bFill(p.Chain, "worker", one, "f", 40))
	p.refused(bFill(p.Chain, "worker", two, "f", 40), nil)
	p.refused(pay(p, "guarantor", "funder", "r5", "c1", 1), nil)
	p.refused(pay(p, "funder", "guarantor", "rr", "r1", 1), nil, "a refund of a refund")
	// Both paid 100 out of their vaults and have it on their accounts.
	bMoved(p.Chain, before, map[string]int64{"funder": 100, "guarantor": 100, bEscrow: -200})
}

// A delegate pays charges inside its mandate, and a trip or a revocation
// stops it.
func TestC_DelegatedChargesStayInTheMandate(t *testing.T) {
	p := cNewPay(t)
	terms := cTerms(p.Chain, "shop", 20, 50, "supplier")
	terms.Scope.Vaults, terms.Scope.Handlers = []string{p.vault("funder")}, []string{expected.HandlerSettle}
	mandate := cGrant(p.Chain, terms)
	open := func(p cPay, payee, id string, amount int64) *agents.MsgSubmitDelegated {
		return cSubmit(p.Chain, "second", mandate, p.doc("funder", payee, agents.NoncePrefix(mandate)+id, p.charge(id, payee, amount)))
	}
	fill := func(p cPay, id string, amount int64) *intents.MsgFill {
		res := Must[agents.MsgSubmitDelegatedResponse](p.Chain, open(p, "supplier", id, amount))
		return bFill(p.Chain, "worker", res.IntentId, "f", amount)
	}
	p.refused(open(p, "supplier", "big", 21), nil)
	p.OK(fill(p, "d1", 20))
	p.OK(fill(p, "d2", 20))
	p.refused(open(p, "supplier", "d3", 20), pledgeway.ErrInsufficient)

	// The charge is paid by someone else first. The delegate's allowance comes
	// back only through a cancellation, and is not spent.
	late := fill(p, "d4", 10)
	p.OK(p.settle("erp", "funder", p.doc("funder", "supplier", "own", p.charge("d4", "supplier", 10))))
	p.refused(late, nil)
	spent, reserved := cUse(p.Chain, mandate)
	require.Equal(t, [2]int64{40, 10}, [2]int64{spent, reserved})
	p.OK(&agents.MsgCancelDelegated{Delegate: p.Actor("second").String(), IntentId: late.IntentId})

	last := fill(p, "d5", 10)
	p.Fork(t, "revoked", func(t *testing.T, c *Chain) {
		p := p.with(c)
		p.OK(&agents.MsgRevokeMandate{Signer: p.Actor("guardian").String(), MandateId: mandate, Reason: "x"})
		p.refused(last, pledgeway.ErrUnauthorized)
	})
	p.Fork(t, "tripped", func(t *testing.T, c *Chain) {
		p := p.with(c)
		v := cScope(c, 1_000)
		v.Scope = "vault/" + p.vault("funder")
		cRegister(c, v)
		trip := cTrip(c, risk.State_STATE_HALTED)
		trip.Scope = v.Scope
		p.OK(trip)
		p.restart()
		p.refused(last, pledgeway.ErrHeld)
		p.refused(p.settle("erp", "funder", p.doc("funder", "supplier", "h", p.charge("h", "supplier", 1))), pledgeway.ErrHeld)
	})
	p.OK(last)
	require.EqualValues(t, 60, p.Balance(p.Actor("supplier"), Denom))
}

// Random charges, retries, refunds and restarts against a table of what each
// charge has paid.
func TestC_RandomCharges(t *testing.T) {
	type key struct{ payee, id string }
	type entry struct {
		payer    string
		amount   int64
		refundOf string
		refunded int64
	}
	for _, seed := range cSeeds(21, 22) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			p := cNewPay(t)
			paid := map[key]*entry{}
			var keys []key
			nonces := map[string]string{}
			balance := map[string]int64{}
			start := map[string]int64{}
			people := []string{"funder", "guarantor", "supplier", "supplier2"}
			for _, w := range people {
				start[w] = p.Balance(p.Actor(w), Denom)
			}
			counts := map[string]int{}
			for step := range 700 {
				payer := people[rng.Intn(2)]
				payee := people[rng.Intn(4)]
				if payee == payer {
					continue
				}
				id, refundOf := fmt.Sprint("c", rng.Intn(60)), ""
				amount := 1 + rng.Int63n(3)
				if rng.Intn(3) == 0 && len(keys) > 0 {
					k := keys[rng.Intn(len(keys))]
					if k.payee == payer {
						refundOf, payee, id = k.id, paid[k].payer, fmt.Sprint("r", rng.Intn(60))
						if payee == payer {
							continue
						}
					}
				}
				charge := p.charge(id, payee, amount)
				charge.RefundOf = refundOf
				nonce := fmt.Sprint("n", rng.Intn(400))
				if rng.Intn(3) > 0 {
					nonce = fmt.Sprint("s", step)
				}
				doc := p.doc(payer, payee, nonce, charge)
				res, err := Try[payments.MsgSettlePaymentResponse](p.Chain, p.settle(people[rng.Intn(4)], payer, doc))
				k := key{payee, id}
				old := paid[k]
				intent := IntentID(doc)
				used := nonces[payer+nonce]
				switch {
				case old != nil:
					same := old.payer == payer && old.amount == amount && old.refundOf == refundOf
					require.Equal(t, same, err == nil, "step %d: %v", step, err)
					if same {
						require.True(t, res.Existing)
						counts["receipt"]++
					}
				case used != "" && used != intent:
					require.Error(t, err, "step %d: nonce used twice", step)
				default:
					ok := true
					if refundOf != "" {
						o := paid[key{payer, refundOf}]
						ok = o != nil && o.refundOf == "" && o.payer == payee && o.refunded+amount <= o.amount
						if ok {
							o.refunded += amount
							counts["refund"]++
						}
					}
					require.Equal(t, ok, err == nil, "step %d: %v", step, err)
					if ok {
						require.False(t, res.Existing)
						paid[k] = &entry{payer: payer, amount: amount, refundOf: refundOf}
						keys = append(keys, k)
						nonces[payer+nonce] = intent
						balance[payee] += amount
						counts["paid"]++
					}
				}
				if rng.Intn(150) == 0 {
					p.restart()
					counts["restarts"]++
				}
				for _, w := range people {
					require.Equal(t, start[w]+balance[w], p.Balance(p.Actor(w), Denom), "step %d: %s", step, w)
				}
			}
			t.Log(counts)
			require.NotZero(t, counts["refund"])
		})
	}
}
