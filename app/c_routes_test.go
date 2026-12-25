package app_test

import (
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"testing"
	"time"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	channeltypes "github.com/cosmos/ibc-go/v11/modules/core/04-channel/types"
	ibctesting "github.com/cosmos/ibc-go/v11/testing"
	"github.com/stretchr/testify/require"

	riskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	risk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
	routes "github.com/terra-money/core/v2/x/routes/types"
)

// These tests drive the corridor of routes_test.go.

// cRequest is one transfer in the model: where its money is now.
type cRequest struct {
	id       string
	in, out  int64
	indirect bool
	state    string // new, ready, sent, delivered, refunded, recovered
	packet   channeltypes.Packet
	ack      []byte
	received bool
	change   bool // what was not sent went back
}

// RT1 and RT2 at random: transfers over both routes whose answers are lost,
// repeated, late or refused, with node restarts. Every unit ends with the
// beneficiary or with the applicant and never with both.
func TestC_RandomTransfers(t *testing.T) {
	for _, seed := range cSeeds(51, 52) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { cRandomTransfers(t, rand.New(rand.NewSource(seed))) })
	}
}

// cSeeds adds as many seeds to a random run as C_SEEDS says.
func cSeeds(seeds ...int64) []int64 {
	more, _ := strconv.Atoi(os.Getenv("C_SEEDS"))
	for i := range more {
		seeds = append(seeds, int64(1_000+i))
	}
	return seeds
}

// cCapacity is the whole budget of each route in the random run.
const cCapacity = 700

// cRoutes makes the two routes of the random run, whose budget never refills.
func cRoutes(c *corridor) {
	owner := c.who(routeOwner)
	for _, id := range []string{"desk/ci", "desk/cd"} {
		config := c.config(hub)
		if id == "desk/cd" {
			config.Cctp = nil
		}
		c.do(routeOwner, &routes.MsgSetRoute{Owner: owner, Id: id, Version: 1, Config: config}, &routes.MsgActivateRoute{Owner: owner, Id: id, Version: 1},
			&policy.MsgSetRules{Signer: owner, Rules: policy.Rules{
				Scope: id, Admin: owner, Recovery: []string{owner}, RecoveryThreshold: 1, RelaxationDelayBlocks: 10,
				Grants:  []policy.Grant{{Principal: c.who(routeApplicant), Denom: routeUnit, MaxAmount: math.NewInt(1_000), Actions: []string{routes.ActionSend, routes.ActionRecover}}},
				Budgets: []policy.Budget{{Denom: routeUnit, Capacity: math.NewInt(cCapacity), RefillPerBlock: math.ZeroInt()}},
			}})
	}
}

// cMint takes a request with a CCTP leg to its confirmed mint.
func cMint(c *corridor, id string, in, out int64) {
	c.open(c.terms(id, "desk/ci", in, out))
	m, a := c.message(id, in)
	stranger := c.who(routeStranger)
	c.do(routeObserver, &routes.MsgReportBurn{Observer: c.who(routeObserver), Request: id, Burn: routes.Burn{SourceTx: "0x" + fmt.Sprint(c.nonce), SourceHeight: 1}})
	c.do(routeStranger, &routes.MsgConfirmAttestation{Signer: stranger, Request: id, Message: m, Attestation: a})
	c.do(routeStranger, &routes.MsgSimulateMint{Signer: stranger, Message: m, Attestation: a})
	c.do(routeStranger, &routes.MsgConfirmMint{Signer: stranger, Request: id, Mint: routes.MintID(6, sdkWord(c.nonce))})
}

func cRandomTransfers(t *testing.T, rng *rand.Rand) {
	c := newCorridor(t)
	cRoutes(c)
	var all []*cRequest
	start := c.source(c.address(routeApplicant))
	budget := map[bool]int64{} // by route: sent and not refunded, or recovered
	counts := map[string]int{}
	pick := func(ok func(*cRequest) bool) *cRequest {
		var of []*cRequest
		for _, r := range all {
			if ok(r) {
				of = append(of, r)
			}
		}
		if len(of) == 0 {
			return nil
		}
		return of[rng.Intn(len(of))]
	}
	expired := func(r *cRequest) bool {
		return uint64(c.b.GetContext().BlockTime().UnixNano()) >= r.packet.TimeoutTimestamp
	}
	timeout := func(r *cRequest) {
		require.NoError(t, c.path.EndpointA.UpdateClient())
		err := c.path.EndpointA.TimeoutPacket(r.packet)
		switch {
		case r.state != "sent":
			return // x/ibc answers a repeat either way
		case r.received || !expired(r):
			require.Error(t, err, "%s was refunded without proof", r.id)
		default:
			require.NoError(t, err)
			r.state = "refunded"
			budget[r.indirect] -= r.out
			counts["timeouts"]++
		}
	}
	refund := func(r *cRequest) {
		amount := int64(0)
		switch {
		case r.state == "ready" || r.state == "refunded":
			amount = r.in
		case r.state == "delivered" && !r.change:
			amount = r.in - r.out
		}
		_, err := c.try(routeApplicant, c.recoverMsg(r.id))
		again := r.state == "recovered" || r.change // answered, and pays nothing
		require.Equal(t, again || amount > 0 && budget[r.indirect]+amount <= cCapacity, err == nil, "%s, which is %s: %v", r.id, r.state, err)
		if err != nil && amount > 0 {
			counts["refund over budget"]++
		}
		if err != nil || again {
			return
		}
		budget[r.indirect] += amount
		if r.state == "delivered" {
			r.change = true
		} else {
			r.state = "recovered"
			counts["recovered"]++
		}
	}
	for step := range 130 {
		switch op := rng.Intn(14); {
		case op < 3 && len(all) < 24:
			r := &cRequest{id: fmt.Sprint("desk/q", step), out: 10 + rng.Int63n(90), indirect: rng.Intn(2) == 0, state: "ready"}
			r.in = r.out
			if r.indirect {
				r.in += rng.Int63n(5)
				cMint(c, r.id, r.in, r.out)
			} else {
				c.open(c.terms(r.id, "desk/cd", r.in, r.out))
			}
			all = append(all, r)
		case op < 6:
			r := pick(func(r *cRequest) bool { return r.state == "ready" })
			if r == nil {
				break
			}
			res, err := c.try(routeOperator, c.dispatchMsg(r.id))
			require.Equal(t, budget[r.indirect]+r.out <= cCapacity, err == nil, "step %d: %v", step, err)
			if err == nil {
				r.packet, err = ibctesting.ParseV1PacketFromEvents(res.Events)
				require.NoError(t, err)
				budget[r.indirect] += r.out
				r.state = "sent"
				counts["sent"]++
			}
		case op < 8:
			r := pick(func(r *cRequest) bool { return r.state == "sent" && !r.received })
			if r == nil || expired(r) {
				break
			}
			r.ack, r.received = c.receive(r.packet), true
		case op < 10:
			if r := pick(func(r *cRequest) bool { return r.received }); r != nil {
				c.acknowledge(r.packet, r.ack)
				if r.state == "sent" {
					r.state = "delivered"
					counts["delivered"]++
				}
			}
		case op == 10:
			if r := pick(func(r *cRequest) bool { return r.packet.Sequence != 0 }); r != nil {
				timeout(r)
			}
		case op == 11:
			if r := pick(func(*cRequest) bool { return true }); r != nil {
				refund(r)
			}
		case op == 12:
			// Repeats: a second dispatch sends nothing.
			if r := pick(func(r *cRequest) bool { return r.state != "ready" }); r != nil {
				if res, err := c.try(routeOperator, c.dispatchMsg(r.id)); err == nil {
					_, err := ibctesting.ParseV1PacketFromEvents(res.Events)
					require.Error(t, err, "%s was sent again", r.id)
				}
			}
		case op == 13 && rng.Intn(4) == 0:
			c.coord.IncrementTimeBy(2 * time.Hour)
			c.coord.CommitBlock(c.a, c.b)
		case op == 13 && rng.Intn(2) == 0:
			c.restart()
			counts["restarts"]++
		}
		cBalances(t, c, all, start, step)
	}
	// Every open transfer comes to an end.
	c.coord.IncrementTimeBy(2 * time.Hour)
	c.coord.CommitBlock(c.a, c.b)
	for _, r := range all {
		if r.state == "sent" && r.received {
			c.acknowledge(r.packet, r.ack)
			r.state = "delivered"
		} else if r.state == "sent" {
			timeout(r)
		}
		refund(r)
		refund(r)
		require.NotEqual(t, "sent", r.state, r.id)
	}
	cBalances(t, c, all, start, -1)
	t.Log(counts)
	require.NotZero(t, counts["sent"])
}

func cBalances(t *testing.T, c *corridor, all []*cRequest, start int64, step int) {
	t.Helper()
	applicant, inside := start, int64(0)
	for _, r := range all {
		arrived := int64(0)
		if r.received {
			arrived = r.out
		}
		require.Equal(t, arrived, c.arrived(r.id), "step %d: %s", step, r.id)
		if !r.indirect {
			applicant -= r.in
		}
		switch {
		case r.state == "recovered":
			applicant += r.in
		case r.state == "ready" || r.state == "refunded":
			inside += r.in
		case r.change:
			applicant += r.in - r.out
		default:
			inside += r.in - r.out
		}
	}
	require.Equal(t, applicant, c.source(c.address(routeApplicant)), "step %d: the applicant", step)
	require.Equal(t, inside, c.source(routes.AccountAddress(hub)), "step %d: the account", step)
}

// RT2: one mint opens one leg, and nothing but the confirmed mint does.
func TestC_MintIsUsedOnce(t *testing.T) {
	c := newCorridor(t)
	c.open(c.terms("desk/r1", indirect, 100, 90))
	c.open(c.terms("desk/r2", indirect, 100, 90))
	m, a := c.message("desk/r1", 100)
	stranger := c.who(routeStranger)
	attest := func(request string) *routes.MsgConfirmAttestation {
		return &routes.MsgConfirmAttestation{Signer: stranger, Request: request, Message: m, Attestation: a}
	}
	mint := func(request string) *routes.MsgConfirmMint {
		return &routes.MsgConfirmMint{Signer: stranger, Request: request, Mint: routes.MintID(6, sdkWord(c.nonce))}
	}
	fails := func(i int, msg sdk.Msg, why string) {
		t.Helper()
		_, err := c.try(i, msg)
		require.Error(t, err, why)
	}
	c.do(routeObserver, &routes.MsgReportBurn{Observer: c.who(routeObserver), Request: "desk/r1", Burn: routes.Burn{SourceTx: "0x1", SourceHeight: 1}})
	fails(routeStranger, &routes.MsgReportBurn{Observer: stranger, Request: "desk/r2", Burn: routes.Burn{SourceTx: "0x2", SourceHeight: 1}}, "a burn from a stranger")
	fails(routeStranger, attest("desk/r2"), "another request's message")
	bad := attest("desk/r1")
	bad.Attestation = append([]byte{}, a...)
	bad.Attestation[3] ^= 1
	fails(routeStranger, bad, "a bad attestation")
	c.do(routeStranger, attest("desk/r1"))
	fails(routeStranger, mint("desk/r1"), "no mint yet")
	fails(routeOperator, c.dispatchMsg("desk/r1"), "an attestation alone")
	c.do(routeStranger, &routes.MsgSimulateMint{Signer: stranger, Message: m, Attestation: a})
	fails(routeOperator, c.dispatchMsg("desk/r1"), "a mint that nobody confirmed")
	_, _ = c.try(routeStranger, &routes.MsgSimulateMint{Signer: stranger, Message: m, Attestation: a})
	require.EqualValues(t, 100, c.source(routes.AccountAddress(hub)), "one message minted twice")
	fails(routeStranger, mint("desk/r2"), "another request's mint")
	c.do(routeStranger, mint("desk/r1"))
	c.do(routeStranger, mint("desk/r1"))
	require.EqualValues(t, 100, c.get("desk/r1").Request.Held.Int64())
	fails(routeStranger, mint("desk/r2"), "a used mint")
	c.restart()
	fails(routeStranger, mint("desk/r2"), "a used mint after a restart")
	fails(routeOperator, c.dispatchMsg("desk/r2"), "without a mint")
	fails(routeApplicant, c.recoverMsg("desk/r2"), "without a mint")
	p := c.dispatch("desk/r1")
	c.acknowledge(p, c.receive(p))
	c.do(routeApplicant, c.recoverMsg("desk/r1"))
	require.EqualValues(t, 90, c.arrived("desk/r1"))
	require.Zero(t, c.source(routes.AccountAddress(hub)))
}

// cAttested takes a request to the point where its mint can arrive.
func cAttested(c *corridor, id string) (mint *routes.MsgSimulateMint, confirm *routes.MsgConfirmMint) {
	c.open(c.terms(id, indirect, 100, 90))
	m, a := c.message(id, 100)
	stranger := c.who(routeStranger)
	c.do(routeObserver, &routes.MsgReportBurn{Observer: c.who(routeObserver), Request: id, Burn: routes.Burn{SourceTx: "0x" + fmt.Sprint(c.nonce), SourceHeight: 1}})
	c.do(routeStranger, &routes.MsgConfirmAttestation{Signer: stranger, Request: id, Message: m, Attestation: a})
	return &routes.MsgSimulateMint{Signer: stranger, Message: m, Attestation: a}, &routes.MsgConfirmMint{Signer: stranger, Request: id, Mint: routes.MintID(6, sdkWord(c.nonce))}
}

func cCredit(c *corridor, op string, amount int64) *routes.MsgCorrect {
	return &routes.MsgCorrect{Owner: c.who(routeOwner), OperationId: op, Account: hub, Denom: routeUnit,
		Kind: routes.MovementKind_MOVEMENT_KIND_CORRECTION_CREDIT, Amount: math.NewInt(amount), Reference: "unknown credit"}
}

// A mint counts once, whatever the owner writes into the ledger by hand
// before it, around it or after it, next to gifts and other mints.
func TestC_CorrectionAndMintCountOnce(t *testing.T) {
	c := newCorridor(t)
	first, confirmFirst := cAttested(c, "desk/r1")
	second, confirmSecond := cAttested(c, "desk/r2")
	refused := func(msg sdk.Msg, why string) {
		t.Helper()
		_, err := c.try(routeOwner, msg)
		require.Error(t, err, why)
	}
	exact := func(expected int64) {
		t.Helper()
		p := c.position(hub)
		require.True(t, p.Missing.IsZero(), "the account is short of %s", p.Missing)
		require.False(t, p.Paused)
		require.EqualValues(t, expected, p.Ledger.Expected().Int64())
		c.sound()
	}
	refused(cCredit(c, "early", 1), "before any money")
	c.do(routeStranger, first)
	refused(cCredit(c, "mint", 100), "the mint by hand")
	refused(cCredit(c, "part", 1), "a part of it")
	c.lose(hub, -30) // a gift
	refused(cCredit(c, "more", 31), "the gift and a part of the mint")
	c.do(routeOwner, cCredit(c, "gift", 30))
	exact(30)
	c.restart()
	refused(cCredit(c, "again", 1), "after a restart")
	c.do(routeStranger, second)
	refused(cCredit(c, "second", 1), "the second mint")
	c.do(routeStranger, confirmSecond)
	exact(130)
	refused(cCredit(c, "first", 1), "the first mint while the second is confirmed")
	c.do(routeStranger, confirmFirst)
	c.do(routeStranger, confirmFirst)
	exact(230)
	refused(cCredit(c, "late", 1), "nothing is unexplained")
	for _, id := range []string{"desk/r1", "desk/r2"} {
		p := c.dispatch(id)
		c.acknowledge(p, c.receive(p))
		c.do(routeApplicant, c.recoverMsg(id))
	}
	exact(30)
	require.EqualValues(t, 30, c.source(routes.AccountAddress(hub)))
}

// Anyone can have a mint paid to the account that no request will confirm.
// Money that is then lost has to show, whether the owner may credit the mint
// by hand or not.
func TestC_AnUnclaimedMintHidesNoLoss(t *testing.T) {
	c := newCorridor(t)
	c.open(c.terms("desk/r1", indirect, 100, 90))
	c.open(c.terms("desk/r2", direct, 50, 50))
	m, a := c.message("desk/r1", 100) // its burn is never reported
	c.do(routeStranger, &routes.MsgSimulateMint{Signer: c.who(routeStranger), Message: m, Attestation: a})
	_, err := c.try(routeOwner, cCredit(c, "mint", 100))
	t.Log("the owner credits it:", err)
	c.lose(hub, 60)
	c.do(routeStranger, &routes.MsgObserveBalance{Signer: c.who(routeStranger), Account: hub, Denom: routeUnit})
	p := c.position(hub)
	require.EqualValues(t, 60, p.Missing.Int64(), "60 left the account without a movement")
	_, err = c.try(routeApplicant, c.recoverMsg("desk/r2"))
	require.Error(t, err, "a short account pays")
}

// The same signed request on a chain with another ID or for other terms is
// another request, and an account's key alone cannot open one for somebody.
func TestC_RequestTermsAreBound(t *testing.T) {
	c := newCorridor(t)
	terms := c.terms("desk/r1", direct, 90, 90)
	c.open(terms)
	for name, edit := range map[string]func(*routes.Terms){
		"amount":      func(t *routes.Terms) { t.AmountIn, t.AmountOut = t.AmountIn.AddRaw(1), t.AmountOut.AddRaw(1) },
		"beneficiary": func(t *routes.Terms) { t.Beneficiary = beneficiary("thief").String() },
		"route":       func(t *routes.Terms) { t.Route = indirect },
		"deadline":    func(t *routes.Terms) { t.Deadline = pledgeway.Deadline{Height: 80_000} },
	} {
		other := terms
		edit(&other)
		_, err := c.try(routeApplicant, &routes.MsgOpenRequest{Applicant: other.Applicant, Terms: other})
		require.Error(t, err, name)
	}
	here, err := terms.Commitment(c.a.ChainID)
	require.NoError(t, err)
	there, err := terms.Commitment(c.b.ChainID)
	require.NoError(t, err)
	require.NotEqual(t, here, there)
	theirs := terms
	theirs.Request = "desk/r2"
	_, err = c.try(routeStranger, &routes.MsgOpenRequest{Applicant: c.who(routeStranger), Terms: theirs})
	require.Error(t, err)
	_, err = c.try(routeStranger, &routes.MsgRecover{Signer: c.who(routeStranger), Request: "desk/r1"})
	require.Error(t, err)
	_, err = c.try(routeStranger, &routes.MsgDispatch{Signer: c.who(routeStranger), Request: "desk/r1"})
	require.Error(t, err)
	require.EqualValues(t, 90, c.source(routes.AccountAddress(hub)))
}

// A halted route and a short account pay nobody: not the beneficiary, not
// the applicant, by nobody's hand and after a restart. A packet that is
// already out still ends, and its refund stays in the account.
func TestC_StoppedRoutePaysNobody(t *testing.T) {
	c := newCorridor(t)
	c.route("desk/other", func() routes.RouteConfig { v := c.config(hub); v.Cctp = nil; return v }())
	owner := c.who(routeOwner)
	all := []risk.State{risk.State_STATE_NORMAL, risk.State_STATE_RESTRICTED, risk.State_STATE_EXIT_ONLY, risk.State_STATE_HALTED}
	c.do(routeOwner, &risk.MsgRegisterScope{Owner: owner, NamespaceOwner: owner, Appointment: risk.Appointment_APPOINTMENT_NAMESPACE, Version: risk.ScopeVersion{
		Scope: "route/" + direct, Handler: riskkeeper.NativeHandler(routes.ModuleName, 1), EventVersion: risk.EventVersion,
		Actions: []risk.Action{{Name: routes.ActionSend, Permitted: all[:1]}, {Name: routes.ActionRecover, Permitted: all[:1]},
			{Name: risk.ActionReceive, Permitted: all}, {Name: risk.ActionRecord, Permitted: all}},
		Recovery: risk.RecoveryRule{Guardian: c.who(routeObserver), Requester: c.who(routeOperator), Reconciler: c.who(routeApplicant),
			Authority: []string{c.who(routeStranger)}, Threshold: 1, DelayBlocks: 5, ExpiryBlocks: 50},
	}})
	for _, id := range []string{"desk/r1", "desk/r2"} {
		c.open(c.terms(id, direct, 50, 50))
	}
	c.open(c.terms("desk/r3", "desk/other", 50, 50))
	p := c.dispatch("desk/r1")
	c.do(routeObserver, &risk.MsgTrip{Signer: c.who(routeObserver), Scope: "route/" + direct, TargetState: risk.State_STATE_HALTED, Reason: "incident"})
	start := c.source(c.address(routeApplicant))
	stopped := func(ids ...string) {
		t.Helper()
		for _, id := range ids {
			for _, who := range []int{routeOwner, routeApplicant, routeOperator} {
				_, err := c.try(who, &routes.MsgDispatch{Signer: c.who(who), Request: id})
				require.Error(t, err, "%s was sent", id)
				_, err = c.try(who, &routes.MsgRecover{Signer: c.who(who), Request: id})
				require.Error(t, err, "%s was refunded", id)
			}
			require.Zero(t, c.arrived(id))
		}
		require.Equal(t, start, c.source(c.address(routeApplicant)))
		c.sound()
	}
	stopped("desk/r2")
	c.coord.IncrementTimeBy(2 * time.Hour)
	c.coord.CommitBlock(c.a, c.b)
	c.restart()
	require.NoError(t, c.path.EndpointA.UpdateClient())
	require.NoError(t, c.path.EndpointA.TimeoutPacket(p))
	c.state("desk/r1", routes.RequestState_REQUEST_STATE_REFUNDED, routes.Holder_HOLDER_INTERMEDIATE)
	_, err := c.try(routeApplicant, c.recoverMsg("desk/r1"))
	require.Error(t, err)
	stopped("desk/r2")
	require.EqualValues(t, 150, c.source(routes.AccountAddress(hub)))

	c.lose(hub, 1) // now the other route of the account stops as well
	stopped("desk/r2", "desk/r3")
	c.restart()
	stopped("desk/r2", "desk/r3")
	c.lose(hub, -1) // the money is back, but nobody has explained it
	stopped("desk/r2", "desk/r3")
}
