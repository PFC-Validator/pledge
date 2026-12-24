package pledgeway_test

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	agents "github.com/terra-money/core/v2/x/agents/types"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// AG1 and AG4: two payments of 2,000 fit in 5,000 and a third does not,
// whoever relays it and however often it is sent.
func TestC_MandateBudgetIsNeverExceeded(t *testing.T) {
	var mandate string
	var paid, third, other *R1
	var first *agents.MsgSubmitDelegated
	cEach(t, func(t *testing.T) *R1 {
		r := cVault(NewR1(New(t)), 20_000)
		mandate = cGrant(r.Chain, cTerms(r.Chain, "one", 2_000, 5_000, "supplier"))
		for i := range 2 {
			paid = cReserved(r, fmt.Sprint("A", i), "supplier", 2_000)
			first = cSubmit(r.Chain, "second", mandate, cDelegatedDoc(paid, mandate, fmt.Sprint(i)))
			paid = cOpen(paid, mandate, fmt.Sprint(i))
			r.OK(cFillMsg(paid, "f"))
		}
		third, other = cReserved(r, "A2", "supplier", 2_000), cReserved(r, "A3", "supplier2", 500)
		r.NextBlock(1)
		return r
	}, func(t *testing.T, r *R1) {
		paid, third, other = paid.With(r.Chain), third.With(r.Chain), other.With(r.Chain)
		spent, reserved := cUse(r.Chain, mandate)
		require.Equal(t, [2]int64{4_000, 0}, [2]int64{spent, reserved})
		cRefused(r.Chain, cSubmit(r.Chain, "second", mandate, cDelegatedDoc(third, mandate, "2")), pledgeway.ErrInsufficient)

		// The first terms again, and the first fill again, use nothing.
		again := Must[agents.MsgSubmitDelegatedResponse](r.Chain, first)
		require.True(t, again.Existing)
		before := bSnap(r.Chain)
		_, _ = r.Tx(cFillMsg(paid, "f"))
		r.Fails(cFillMsg(paid, "g"), nil)
		bUnmoved(r.Chain, before)
		spent, reserved = cUse(r.Chain, mandate)
		require.Equal(t, [2]int64{4_000, 0}, [2]int64{spent, reserved})

		// 500 would fit, but not for this supplier. The open intent that
		// cannot pay holds its amount until the agent takes it back.
		if _, err := r.Tx(cSubmit(r.Chain, "second", mandate, cDelegatedDoc(other, mandate, "3"))); err == nil {
			other = cOpen(other, mandate, "3")
			cRefused(r.Chain, cFillMsg(other, "f"), nil)
			r.OK(&agents.MsgCancelDelegated{Delegate: r.Actor("second").String(), IntentId: other.Intent})
		}
		spent, reserved = cUse(r.Chain, mandate)
		require.Equal(t, [2]int64{4_000, 0}, [2]int64{spent, reserved})
		require.Zero(t, r.Balance(r.Actor("supplier2"), Denom))
	})
}

// AG3: a revoked mandate pays nothing, also for what was queued before, and
// the same terms cannot bring it back.
func TestC_RevokedMandatePaysNothing(t *testing.T) {
	terms := func(c *Chain) agents.MandateTerms { return cTerms(c, "one", 2_000, 5_000, "supplier") }
	var mandate string
	var queued, ready *R1
	cEach(t, func(t *testing.T) *R1 {
		r := cVault(NewR1(New(t)), 20_000)
		mandate = cGrant(r.Chain, terms(r.Chain))
		queued = cOpen(cReserved(r, "Q", "supplier", 2_000), mandate, "q")
		ready = cReserved(r, "Q2", "supplier", 100)
		bEnqueue(queued, "pay-Q", "f")
		r.NextBlock(1)
		r.Fails(&agents.MsgRevokeMandate{Signer: r.Actor("second").String(), MandateId: mandate, Reason: "x"}, pledgeway.ErrUnauthorized)
		r.OK(&agents.MsgRevokeMandate{Signer: r.Actor("guardian").String(), MandateId: mandate, Reason: "lost key"})
		return r
	}, func(t *testing.T, r *R1) {
		queued, ready = queued.With(r.Chain), ready.With(r.Chain)
		before := bSnap(r.Chain)
		cmd := r.Execute("pay-Q")
		require.NotEqual(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, cmd.State)
		cRefused(r.Chain, cFillMsg(queued, "f"), pledgeway.ErrUnauthorized)
		cRefused(r.Chain, cSubmit(r.Chain, "second", mandate, cDelegatedDoc(ready, mandate, "r")), pledgeway.ErrUnauthorized)
		cRefused(r.Chain, &agents.MsgReduceMandate{Signer: r.Actor("funder").String(), MandateId: mandate, Scope: cTerms(r.Chain, "one", 1, 1, "supplier").Scope}, nil)

		// Granting the identical terms returns the revoked mandate.
		id := cGrant(r.Chain, cTerms(r.Chain, "two", 2_000, 5_000, "supplier"))
		require.NotEqual(t, mandate, id)
		got, err := agents.NewQueryClient(r.QueryHelper).Mandate(r.Ctx, &agents.QueryMandateRequest{Id: mandate})
		require.NoError(t, err)
		require.Equal(t, mandate, cGrant(r.Chain, got.Mandate.Terms))
		cRefused(r.Chain, cSubmit(r.Chain, "second", mandate, cDelegatedDoc(ready, mandate, "r")), pledgeway.ErrUnauthorized)

		// The old intent does not move to the new mandate either.
		cRefused(r.Chain, cSubmit(r.Chain, "second", id, cDelegatedDoc(queued, mandate, "q")), nil)
		cRefused(r.Chain, cFillMsg(queued, "f"), pledgeway.ErrUnauthorized)
		bUnmoved(r.Chain, before)

		// The principal takes the money back.
		r.OK(bCancelIntent(queued))
		r.OK(bReleaseMsg(queued))
		r.OK(cWithdraw(r.Chain, "back", 2_000))
		require.Zero(t, r.Balance(r.Actor("supplier"), Denom))
	})
}

// AG2: signatures and terms bind the chain, the mandate, the delegate and the
// principal. None of them can be swapped.
func TestC_DelegatedInstructionsCannotBeReplayed(t *testing.T) {
	c := New(t)
	r := cVault(NewR1(c), 20_000)
	mandate := cGrant(c, cTerms(c, "one", 2_000, 5_000, "supplier"))
	twin := cGrant(c, cTerms(c, "two", 2_000, 5_000, "supplier"))
	n := cReserved(r, "S", "supplier", 1_000)
	good := cSubmit(c, "second", mandate, cDelegatedDoc(n, mandate, "s"))

	other := *good
	other.MandateId = twin
	cRefused(c, &other, nil, "another mandate")
	high := *good
	high.Signature = highS(good.Signature)
	cRefused(c, &high, pledgeway.ErrUnauthorized, "the other form of the signature")
	bare := *good
	bare.PublicKey, bare.Signature = nil, nil
	cRefused(c, &bare, pledgeway.ErrUnauthorized, "no signature from a stranger")
	half := *good
	half.Signature = nil
	half.Submitter = c.Actor("second").String()
	cRefused(c, &half, pledgeway.ErrUnauthorized, "a key without its signature")
	stolen := cSubmit(c, "mallory", mandate, cDelegatedDoc(n, mandate, "s"))
	cRefused(c, stolen, pledgeway.ErrUnauthorized, "another signer")
	cRefused(c, cSubmit(c, "second", mandate, bFundDoc(n, "s", nil)), pledgeway.ErrUnauthorized, "the principal's own nonce")
	cRefused(c, cSubmit(c, "second", mandate, cDelegatedDoc(n, twin, "s")), pledgeway.ErrUnauthorized, "the nonce of the twin")
	for name, edit := range map[string]func(*intents.IntentDoc){
		"quantity":  func(d *intents.IntentDoc) { d.Quantity = cInt(999) },
		"principal": func(d *intents.IntentDoc) { d.Principal = c.Actor("guarantor").String() },
		"deadline":  func(d *intents.IntentDoc) { d.Deadline.Height++ },
		"chain":     func(d *intents.IntentDoc) { d.ChainId = "Pledgeway-2" },
	} {
		m := *good
		edit(&m.Doc)
		cRefused(c, &m, nil, name)
		if name == "principal" || name == "chain" {
			cRefused(c, cSubmit(c, "second", mandate, m.Doc), nil, name+", signed again")
		}
	}
	// A plain intent signed by the agent is not one of the principal's.
	plain := SignedIntent(c.Actor("erp"), c.Actor("second"), cDelegatedDoc(n, mandate, "s"))
	cRefused(c, plain, nil, "through x/intents")

	// A second chain with the same accounts, vault and rules accepts neither
	// the instruction nor the mandate, and its own mandate has another ID.
	const there = "Pledgeway-2"
	fork := NewWithID(t, there)
	names := Names(fork)
	names.NextBlock(1)
	names.SetupNamespaces()
	names.SetupVault()
	names.SetupType()
	terms := cTerms(fork, "one", 2_000, 5_000, "supplier")
	fork.Fails(&agents.MsgGrantMandate{Granter: c.Actor("funder").String(), Terms: terms}, nil, "a mandate for the first chain")
	terms.ChainId = there
	theirs := cGrant(fork, terms)
	require.NotEqual(t, mandate, theirs)
	fork.Fails(good, nil, "another chain")
	moved := *good
	moved.MandateId = theirs
	fork.Fails(&moved, nil, "another chain, with its mandate")
	moved.Doc.ChainId = there
	fork.Fails(&moved, pledgeway.ErrUnauthorized, "the document moved to the other chain")
	require.Zero(t, fork.Balance(c.Actor("supplier"), Denom))
}

// A delegate cannot reach the vault any other way.
func TestC_DelegateHasNoOtherAuthority(t *testing.T) {
	c := New(t)
	r := cVault(NewR1(c), 20_000)
	mandate := cGrant(c, cTerms(c, "one", 2_000, 5_000, "supplier"))
	n := cReserved(r, "D", "supplier", 1_000)
	agent := c.Actor("second").String()
	for _, m := range []*collateral.MsgWithdraw{bWithdrawMsg(c, "second", "w", r.Vault, 1, "second"), bWithdrawMsg(c, "second", "w", r.Vault, 1, "supplier")} {
		cRefused(c, m, nil)
	}
	wider := cTerms(c, "one", 2_000, 5_000, "supplier").Scope
	wider.Limits[0].MaxTotal = cInt(5_001)
	cRefused(c, &agents.MsgReduceMandate{Signer: c.Actor("funder").String(), MandateId: mandate, Scope: wider}, nil, "a reduction that widens")
	cRefused(c, &agents.MsgReduceMandate{Signer: agent, MandateId: mandate, Scope: cTerms(c, "one", 1, 1, "supplier").Scope}, pledgeway.ErrUnauthorized)
	cRefused(c, &agents.MsgGrantMandate{Granter: agent, Terms: cTerms(c, "mine", 9, 9, "supplier")}, pledgeway.ErrUnauthorized)

	// An administrator grants for the principal, but never to itself, and no
	// longer once it is removed.
	c.OK(&agents.MsgSetAdministrator{Principal: c.Actor("funder").String(), Administrator: agent})
	cRefused(c, &agents.MsgGrantMandate{Granter: agent, Terms: cTerms(c, "mine", 9, 9, "supplier")}, pledgeway.ErrUnauthorized)
	c.OK(&agents.MsgSetAdministrator{Principal: c.Actor("funder").String()})
	forWorker := cTerms(c, "other", 9, 9, "supplier")
	forWorker.Delegate = c.Actor("worker").String()
	cRefused(c, &agents.MsgGrantMandate{Granter: agent, Terms: forWorker}, pledgeway.ErrUnauthorized)

	// A pause, a block and a reduction all reach an intent that is open.
	cOpen(n, mandate, "d")
	n.ForkR1(t, "reduced below the open amount", func(t *testing.T, n *R1) {
		s := cTerms(n.Chain, "one", 999, 5_000, "supplier").Scope
		got, err := agents.NewQueryClient(n.QueryHelper).Mandate(n.Ctx, &agents.QueryMandateRequest{Id: mandate})
		require.NoError(t, err)
		s.Expires = got.Mandate.Scope.Expires
		n.OK(&agents.MsgReduceMandate{Signer: n.Actor("guardian").String(), MandateId: mandate, Scope: s})
		cRefused(n.Chain, cFillMsg(n, "f"), nil)
	})
	n.ForkR1(t, "paused", func(t *testing.T, n *R1) {
		n.OK(bPause(n.Chain, "guardian", n.Vault, "collateral.consume"))
		cRefused(n.Chain, cFillMsg(n, "f"), pledgeway.ErrHeld)
	})
	n.ForkR1(t, "expired", func(t *testing.T, n *R1) {
		n.SkipTime(1_000_001 * time.Second)
		cRefused(n.Chain, cFillMsg(n, "f"), nil)
	})
	n.ForkR1(t, "paid once by two fillers", func(t *testing.T, n *R1) {
		n.OK(cFillMsg(n, "f"))
		before := bSnap(n.Chain)
		_, _ = n.Tx(bFill(n.Chain, "worker", n.Intent, "f", 1_000))
		_, _ = n.Tx(bFill(n.Chain, "worker", n.Intent, "h", 1_000))
		bUnmoved(n.Chain, before)
	})
}

// cAgentInvoice is a payment in the model of TestC_RandomMandates.
type cAgentInvoice struct {
	r        *R1
	mandate  int
	supplier string
	amount   int64
	state    string // "new", "open", "paid", "back"
}

type cAgentMandate struct {
	id                             string
	scope                          agents.Scope
	perOp, total, spent, set, ends int64
	suppliers                      map[string]bool
	revoked                        bool
}

// Random grants, reductions, revocations, instructions, payments, repeats and
// restarts against a model with one number per mandate and supplier.
func TestC_RandomMandates(t *testing.T) {
	for _, seed := range cSeeds(1, 2, 3) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { cRandomMandates(t, seed) })
	}
}

func cRandomMandates(t *testing.T, seed int64) {
	rng := rand.New(rand.NewSource(seed))
	c := New(t)
	r := cVault(NewR1(c), 1_000_000)
	vault := int64(Advance + 1_000_000)
	paid := map[string]int64{"supplier": 0, "supplier2": 0}
	var mandates []*cAgentMandate
	var invoices []*cAgentInvoice
	names := []string{"supplier", "supplier2"}
	counts := map[string]int{}
	pick := func(state string) *cAgentInvoice {
		var of []*cAgentInvoice
		for _, v := range invoices {
			if v.state == state {
				of = append(of, v)
			}
		}
		if len(of) == 0 {
			return nil
		}
		return of[rng.Intn(len(of))]
	}
	alive := func(m *cAgentMandate) bool { return !m.revoked && c.Unix() < m.ends }
	covers := func(m *cAgentMandate, v *cAgentInvoice) bool {
		return alive(m) && m.suppliers[v.supplier] && v.amount <= m.perOp
	}
	for step := range 260 {
		switch op := rng.Intn(20); {
		case op < 2 || len(mandates) == 0:
			m := &cAgentMandate{perOp: 500 + rng.Int63n(3_000), suppliers: map[string]bool{}}
			m.total = m.perOp + rng.Int63n(8_000)
			who := names[:1+rng.Intn(2)]
			for _, s := range who {
				m.suppliers[s] = true
			}
			terms := cTerms(c, fmt.Sprint("g", step), m.perOp, m.total, who...)
			m.ends = c.Unix() + 200 + rng.Int63n(2_000)
			terms.Scope.Expires = pledgeway.Deadline{UnixTime: m.ends}
			m.id, m.scope = cGrant(c, terms), terms.Scope
			mandates = append(mandates, m)
		case op < 6:
			v := &cAgentInvoice{supplier: names[rng.Intn(2)], amount: 1 + rng.Int63n(3_000), state: "new"}
			v.r = cReserved(r, fmt.Sprint("V", step), v.supplier, v.amount)
			invoices = append(invoices, v)
		case op < 11:
			v := pick("new")
			if v == nil {
				continue
			}
			i := max(len(mandates)-1-rng.Intn(4), 0)
			m := mandates[i]
			before := m.spent + m.set
			res, err := Try[agents.MsgSubmitDelegatedResponse](c, cSubmit(c, "second", m.id, cDelegatedDoc(v.r, m.id, fmt.Sprint(step))))
			fits := alive(m) && v.amount <= m.perOp && before+v.amount <= m.total
			if err != nil {
				counts["refused"]++
				require.False(t, fits && covers(m, v), "step %d: %v", step, err)
				continue
			}
			require.True(t, fits, "step %d: accepted beyond the mandate", step)
			counts["open"]++
			v.r.Intent, v.mandate, v.state = res.IntentId, i, "open"
			m.set += v.amount
		case op < 15:
			v := pick("open")
			if v == nil {
				continue
			}
			m := mandates[v.mandate]
			_, err := c.Tx(cFillMsg(v.r, "f"))
			ok := covers(m, v) && m.spent+v.amount <= m.total
			require.Equal(t, ok, err == nil, "step %d: %v", step, err)
			if ok {
				counts["paid"]++
				m.set, m.spent, vault, v.state = m.set-v.amount, m.spent+v.amount, vault-v.amount, "paid"
				paid[v.supplier] += v.amount
			}
		case op == 15:
			v := pick("open")
			if v == nil {
				continue
			}
			m := mandates[v.mandate]
			if rng.Intn(2) == 0 {
				c.OK(bCancelIntent(v.r))
			} else if _, err := c.Tx(&agents.MsgCancelDelegated{Delegate: c.Actor("second").String(), IntentId: v.r.Intent}); err != nil {
				require.False(t, alive(m), err)
				continue
			}
			counts["back"]++
			m.set, v.state = m.set-v.amount, "back"
		case op == 16:
			m := mandates[rng.Intn(len(mandates))]
			if m.revoked {
				continue
			}
			if rng.Intn(3) == 0 {
				c.OK(&agents.MsgRevokeMandate{Signer: c.Actor("guardian").String(), MandateId: m.id, Reason: "random"})
				m.revoked = true
				counts["revoked"]++
				continue
			}
			perOp, total := 1+rng.Int63n(m.perOp), m.total-rng.Int63n(m.total/3+1)
			s := m.scope
			s.Limits = []agents.Limit{{Denom: Denom, MaxPerOperation: cInt(min(perOp, total)), MaxTotal: cInt(total)}}
			c.OK(&agents.MsgReduceMandate{Signer: c.Actor("funder").String(), MandateId: m.id, Scope: s})
			m.scope, m.perOp, m.total = s, min(perOp, total), total
			counts["reduced"]++
		case op == 17:
			if v := pick("paid"); v != nil {
				_, _ = c.Tx(cFillMsg(v.r, "f"))
				_, _ = c.Tx(cFillMsg(v.r, "again"))
				_, _ = c.Tx(bFill(c, "worker", v.r.Intent, "f", v.amount))
			}
		case op == 18:
			c.NextBlock(1 + rng.Int63n(20))
		case op == 19 && rng.Intn(4) == 0:
			cRestart(c)
			counts["restarts"]++
		}
		for _, s := range names {
			require.Equal(t, paid[s], c.Balance(c.Actor(s), Denom), "step %d: %s", step, s)
		}
		require.Equal(t, vault, c.Balance(c.Escrow(), Denom), "step %d: vault", step)
		for i, m := range mandates {
			spent, set := cUse(c, m.id)
			require.Equal(t, [2]int64{m.spent, m.set}, [2]int64{spent, set}, "step %d: mandate %d", step, i)
		}
	}
	bSolvent(c, r.Vault)
	t.Log(counts)
	require.NotZero(t, counts["paid"])
	require.NotZero(t, counts["refused"])
}
