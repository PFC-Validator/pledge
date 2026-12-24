package keeper_test

import (
	"errors"
	"testing"
	"time"

	codectestutil "github.com/cosmos/cosmos-sdk/codec/testutil"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	channeltypes "github.com/cosmos/ibc-go/v11/modules/core/04-channel/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/routes/cctp"
	"github.com/terra-money/core/v2/x/routes/keeper"
	"github.com/terra-money/core/v2/x/routes/types"
)

const req = "acme/r1"

func (f *fixture) state(request string, want types.RequestState, holder types.Holder) *types.QueryRequestResponse {
	f.Helper()
	res := f.get(request)
	require.Equal(f, want, res.Request.State)
	leg, err := f.query.Leg(f.ctx, &types.QueryLegRequest{Request: request, Index: uint32(len(res.Legs) - 1)})
	require.NoError(f, err)
	require.Equal(f, holder, leg.Leg.Holder)
	return res
}

func TestDelivery(t *testing.T) {
	f := newFixture(t)
	f.ready(req, 100, 90, 2)
	require.EqualValues(t, 98, f.held())
	p := f.dispatch(req)
	require.EqualValues(t, 8, f.held())
	f.state(req, types.RequestState_REQUEST_STATE_IN_FLIGHT, types.Holder_HOLDER_IBC)
	require.Equal(t, p, f.dispatch(req), "a retry returns the packet that was sent")
	require.EqualValues(t, 8, f.held())

	packet := f.packet(p.Sequence)
	f.ok(nil, f.ack(packet, ackOK))
	res := f.state(req, types.RequestState_REQUEST_STATE_DELIVERED, types.Holder_HOLDER_BENEFICIARY)
	require.Equal(t, types.Outcome_OUTCOME_DELIVERED, res.Receipt.Outcome)
	require.True(t, res.Receipt.Simulated, "the receipt says that the CCTP leg was simulated")
	require.True(t, res.Legs[0].Simulated)
	require.False(t, res.Legs[1].Simulated)
	require.Equal(t, n(90), res.Receipt.Amount)

	// A redelivered outcome of any kind changes nothing.
	f.refused(pledgeway.ErrState, func() (any, error) { return nil, f.ack(packet, ackOK) })
	f.refused(pledgeway.ErrState, func() (any, error) { return nil, f.ack(packet, ackError) })
	f.refused(pledgeway.ErrState, func() (any, error) { return nil, f.timeout(packet) })

	// What was not sent goes back, once, without a second receipt.
	before := f.balance(addr(applicant))
	for range 2 {
		out, err := f.recover(req)
		f.ok(out, err)
		require.Equal(t, n(8), out.Recovered)
	}
	require.EqualValues(t, 8, f.balance(addr(applicant))-before)
	require.Equal(t, res.Receipt, f.get(req).Receipt)
	status, err := f.policy.charged.Get(f.ctx, "routes.send/"+req)
	require.NoError(t, err)
	require.Equal(t, "committed", status)
}

func TestFailedPacketIsRefundedOnce(t *testing.T) {
	for name, fail := range map[string]func(*fixture, channeltypes.Packet) error{
		"timeout":   (*fixture).timeout,
		"error ack": func(f *fixture, p channeltypes.Packet) error { return f.ack(p, ackError) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.ready(req, 100, 90, 0)
			packet := f.packet(f.dispatch(req).Sequence)

			// A timeout that a client sees proves nothing.
			f.ctx = f.ctx.WithBlockTime(f.ctx.BlockTime().Add(24 * time.Hour))
			f.refused(pledgeway.ErrState, func() (any, error) { return f.recover(req) })
			require.Contains(t, f.get(req).Blocked, "no proven outcome")

			f.ok(nil, fail(f, packet))
			res := f.state(req, types.RequestState_REQUEST_STATE_REFUNDED, types.Holder_HOLDER_INTERMEDIATE)
			require.Nil(t, res.Receipt)
			require.Equal(t, n(100), res.Recoverable)
			f.refused(pledgeway.ErrState, func() (any, error) { return nil, fail(f, packet) })
			f.refused(pledgeway.ErrState, func() (any, error) { return nil, f.ack(packet, ackOK) })

			// The packet is never sent again.
			require.Equal(t, packet.Sequence, f.dispatch(req).Sequence)
			require.EqualValues(t, 100, f.held())

			before := f.balance(addr(applicant))
			for range 2 {
				f.ok(f.recover(req))
			}
			require.EqualValues(t, 100, f.balance(addr(applicant))-before)
			res = f.state(req, types.RequestState_REQUEST_STATE_RECOVERED, types.Holder_HOLDER_RECOVERY)
			require.Equal(t, types.Outcome_OUTCOME_RECOVERED, res.Receipt.Outcome)
			status, err := f.policy.charged.Get(f.ctx, "routes.send/"+req)
			require.NoError(t, err)
			require.Equal(t, "released", status)
		})
	}
}

func TestMissingRefundReleasesNothing(t *testing.T) {
	f := newFixture(t)
	f.ready(req, 100, 90, 0)
	packet := f.packet(f.dispatch(req).Sequence)
	f.ibc.refund = addr(stranger)
	f.ok(nil, f.timeout(packet))
	f.state(req, types.RequestState_REQUEST_STATE_STRANDED, types.Holder_HOLDER_UNPROVEN)
	require.EqualValues(t, 10, f.held())
	f.refused(pledgeway.ErrState, func() (any, error) { return f.recover(req) })
	require.False(t, f.position().Paused, "the money of others is all there")
}

func TestPlainRoute(t *testing.T) {
	f := newFixture(t)
	before := f.balance(addr(applicant))
	terms := f.terms(req, plainID, 90, 90, 0)
	first := f.open(terms)
	require.Equal(t, first, f.open(terms), "the same terms again are the same request")
	require.EqualValues(t, 90, before-f.balance(addr(applicant)))

	other := terms
	other.Beneficiary = remote("remote", "stranger")
	f.refused(pledgeway.ErrConflict, func() (any, error) {
		return f.msg.OpenRequest(f.ctx, &types.MsgOpenRequest{Applicant: applicant, Terms: other})
	})
	f.ok(nil, f.ack(f.packet(f.dispatch(req).Sequence), ackOK))
	require.False(t, f.get(req).Receipt.Simulated)
}

func TestUnsentRequestIsRecovered(t *testing.T) {
	f := newFixture(t)
	f.ready(req, 100, 90, 0)
	f.refused(pledgeway.ErrUnauthorized, func() (any, error) {
		return f.msg.Recover(f.ctx, &types.MsgRecover{Signer: operator, Request: req})
	})
	f.ok(f.recover(req))
	f.state(req, types.RequestState_REQUEST_STATE_RECOVERED, types.Holder_HOLDER_RECOVERY)
	_, err := f.msg.Dispatch(f.ctx, &types.MsgDispatch{Signer: operator, Request: req})
	require.True(t, pledgeway.IsTerminal(err))
}

func TestRequestTerms(t *testing.T) {
	f := newFixture(t)
	for name, c := range map[string]struct {
		want error
		do   func(*types.Terms)
	}{
		"another version":     {pledgeway.ErrState, func(t *types.Terms) { t.RouteVersion = 2 }},
		"past deadline":       {pledgeway.ErrExpired, func(t *types.Terms) { t.Deadline.Height = 5 }},
		"over the limit":      {pledgeway.ErrLimit, func(t *types.Terms) { t.AmountIn, t.AmountOut = n(2_000), n(1_001) }},
		"no grant":            {pledgeway.ErrUnauthorized, func(t *types.Terms) { t.Applicant = stranger }},
		"unknown route":       {pledgeway.ErrNotFound, func(t *types.Terms) { t.Route = "acme/none" }},
		"another chain":       {nil, func(t *types.Terms) { t.Beneficiary = remote("noble", "beneficiary") }},
		"upper case":          {nil, func(t *types.Terms) { t.Beneficiary = "REMOTE1" + t.Beneficiary[7:] }},
		"another namespace":   {nil, func(t *types.Terms) { t.Request = "other/r1" }},
		"fee not covered":     {nil, func(t *types.Terms) { t.MaxFee = n(11) }},
		"nothing to send":     {nil, func(t *types.Terms) { t.AmountOut = n(0) }},
		"plain route changes": {nil, func(t *types.Terms) { t.Route = plainID }},
	} {
		t.Run(name, func(t *testing.T) {
			terms := f.terms(req, mainID, 100, 90, 1)
			c.do(&terms)
			before := f.dump()
			_, err := f.msg.OpenRequest(f.ctx, &types.MsgOpenRequest{Applicant: terms.Applicant, Terms: terms})
			require.Error(t, err)
			if c.want != nil {
				require.ErrorIs(t, err, c.want)
			}
			require.Equal(t, before, f.dump())
		})
	}
	f.refused(pledgeway.ErrUnauthorized, func() (any, error) {
		return f.msg.OpenRequest(f.ctx, &types.MsgOpenRequest{Applicant: stranger, Terms: f.terms(req, mainID, 100, 90, 0)})
	})
	for _, f.policy.denied = range []string{types.ActionSend, types.ActionRecover} {
		f.refused(pledgeway.ErrDenied, func() (any, error) {
			return f.msg.OpenRequest(f.ctx, &types.MsgOpenRequest{Applicant: applicant, Terms: f.terms(req, mainID, 100, 90, 0)})
		})
	}
}

func TestOnlyAConfirmedMintOpensTheIBCLeg(t *testing.T) {
	f := newFixture(t)
	commitment := f.open(f.terms(req, mainID, 100, 90, 2))
	send := func() (any, error) { return f.msg.Dispatch(f.ctx, &types.MsgDispatch{Signer: operator, Request: req}) }
	confirm := func(m cctp.Message) (any, error) {
		b, a := f.attest(m)
		return f.msg.ConfirmAttestation(f.ctx, &types.MsgConfirmAttestation{Signer: stranger, Request: req, Message: b, Attestation: a})
	}
	f.refused(pledgeway.ErrState, send)
	good := f.message(commitment, 100, 2)
	f.refused(pledgeway.ErrState, func() (any, error) { return confirm(good) })
	f.refused(pledgeway.ErrUnauthorized, func() (any, error) {
		return f.msg.ReportBurn(f.ctx, &types.MsgReportBurn{Observer: stranger, Request: req, Burn: burn("a")})
	})
	for range 2 {
		f.ok(f.msg.ReportBurn(f.ctx, &types.MsgReportBurn{Observer: observer, Request: req, Burn: burn("a")}))
	}
	f.refused(pledgeway.ErrConflict, func() (any, error) {
		return f.msg.ReportBurn(f.ctx, &types.MsgReportBurn{Observer: observer, Request: req, Burn: burn("b")})
	})
	f.state(req, types.RequestState_REQUEST_STATE_AWAITING_MINT, types.Holder_HOLDER_CCTP)
	f.refused(pledgeway.ErrState, send)

	for name, change := range map[string]func(*cctp.Message){
		"source domain":      func(m *cctp.Message) { m.SourceDomain = 7 },
		"destination domain": func(m *cctp.Message) { m.DestinationDomain = 5 },
		"burn token":         func(m *cctp.Message) { m.BurnToken[0]++ },
		"mint recipient":     func(m *cctp.Message) { m.MintRecipient = cctp.Word(addr(stranger)) },
		"amount":             func(m *cctp.Message) { m.Amount = n(101) },
		"fee":                func(m *cctp.Message) { m.Fee = n(3) },
		"finality":           func(m *cctp.Message) { m.Finality = 1000 },
		"terms":              func(m *cctp.Message) { m.Hook = pledgeway.Hash([]byte("other")) },
	} {
		t.Run(name, func(t *testing.T) {
			m := good
			change(&m)
			f.refused(pledgeway.ErrEvidence, func() (any, error) { return confirm(m) })
		})
	}
	b, a := f.attest(good)
	bad := append([]byte{}, a...)
	bad[5] ^= 1
	f.refused(pledgeway.ErrEvidence, func() (any, error) {
		return f.msg.ConfirmAttestation(f.ctx, &types.MsgConfirmAttestation{Signer: stranger, Request: req, Message: b, Attestation: bad})
	})
	for range 2 {
		f.ok(confirm(good))
	}
	f.refused(pledgeway.ErrState, send)

	mint, err := f.msg.SimulateMint(f.ctx, &types.MsgSimulateMint{Signer: stranger, Message: b, Attestation: a})
	f.ok(mint, err)
	f.refused(pledgeway.ErrConflict, func() (any, error) {
		return f.msg.SimulateMint(f.ctx, &types.MsgSimulateMint{Signer: stranger, Message: b, Attestation: a})
	})
	f.refused(pledgeway.ErrState, send)
	take := func() (any, error) {
		return f.msg.ConfirmMint(f.ctx, &types.MsgConfirmMint{Signer: stranger, Request: req, Mint: mint.Mint})
	}
	f.refused(pledgeway.ErrState, take) // not final in its own block
	f.next()
	for range 2 {
		f.ok(take())
	}
	require.Equal(t, n(98), f.get(req).Request.Held)
	require.Equal(t, n(98), f.position().Ledger.Credited, "the mint is credited once")

	// Another request cannot use the same evidence.
	f.open(f.terms("acme/r2", mainID, 100, 90, 2))
	f.refused(pledgeway.ErrConflict, func() (any, error) {
		return f.msg.ReportBurn(f.ctx, &types.MsgReportBurn{Observer: observer, Request: "acme/r2", Burn: burn("a")})
	})
	f.ok(f.msg.ReportBurn(f.ctx, &types.MsgReportBurn{Observer: observer, Request: "acme/r2", Burn: burn("c")}))
	f.refused(pledgeway.ErrEvidence, func() (any, error) {
		return f.msg.ConfirmAttestation(f.ctx, &types.MsgConfirmAttestation{Signer: stranger, Request: "acme/r2", Message: b, Attestation: a})
	})
	f.refused(pledgeway.ErrState, func() (any, error) {
		return f.msg.ConfirmMint(f.ctx, &types.MsgConfirmMint{Signer: stranger, Request: "acme/r2", Mint: mint.Mint})
	})
}

func TestSimulatedMint(t *testing.T) {
	f := newFixture(t)
	mint := func(m cctp.Message) (any, error) {
		b, a := f.attest(m)
		return f.msg.SimulateMint(f.ctx, &types.MsgSimulateMint{Signer: stranger, Message: b, Attestation: a})
	}
	m := f.message(nil, 100, 0)
	for name, c := range map[string]struct {
		want   error
		change func(*cctp.Message)
	}{
		"domain":  {pledgeway.ErrEvidence, func(m *cctp.Message) { m.DestinationDomain = 5 }},
		"token":   {pledgeway.ErrEvidence, func(m *cctp.Message) { m.BurnToken[1]++ }},
		"caller":  {pledgeway.ErrUnauthorized, func(m *cctp.Message) { m.DestinationCaller = cctp.Word(addr(operator)) }},
		"expired": {pledgeway.ErrExpired, func(m *cctp.Message) { m.ExpirationBlock = n(10) }},
		"fee":     {pledgeway.ErrEvidence, func(m *cctp.Message) { m.Fee = n(1) }},
	} {
		t.Run(name, func(t *testing.T) {
			m := m
			c.change(&m)
			f.refused(c.want, func() (any, error) { return mint(m) })
		})
	}
	m.MintRecipient = cctp.Word(addr(stranger))
	f.ok(mint(m))
	require.EqualValues(t, 100, f.balance(addr(stranger)))
	res, err := f.query.Adapter(f.ctx, &types.QueryAdapterRequest{})
	require.NoError(t, err)
	require.True(t, res.Simulated)
	require.Contains(t, res.Description, "SIMULATED")
}

func TestShortfall(t *testing.T) {
	f := newFixture(t)
	f.risk.covered = map[string]bool{"route/" + mainID: true, "intermediate_account/" + pool: true}
	f.ready(req, 100, 90, 0)
	packet := f.packet(f.dispatch(req).Sequence)
	require.EqualValues(t, 10, f.held())
	f.ready("acme/r2", 50, 50, 0)
	f.open(f.terms("acme/r3", plainID, 40, 40, 0))
	require.EqualValues(t, 100, f.held())
	good, err := f.msg.ObserveBalance(f.ctx, &types.MsgObserveBalance{Signer: stranger, Account: pool, Denom: usd})
	f.ok(good, err)

	f.lose(1)
	held := func(request string) {
		f.refused(pledgeway.ErrHeld, func() (any, error) {
			return f.msg.Dispatch(f.ctx, &types.MsgDispatch{Signer: operator, Request: request})
		})
	}
	held("acme/r2") // even before the block's check has seen it
	require.True(t, f.position().Paused)
	require.Equal(t, n(1), f.position().Missing)
	f.next()
	require.EqualValues(t, 1, f.position().Ledger.Incident)
	held("acme/r2")
	held("acme/r3") // through another route
	f.refused(pledgeway.ErrHeld, func() (any, error) { return f.recover("acme/r2") })
	f.refused(pledgeway.ErrHeld, func() (any, error) {
		return f.msg.OpenRequest(f.ctx, &types.MsgOpenRequest{Applicant: applicant, Terms: f.terms("acme/r4", plainID, 40, 40, 0)})
	})
	seen := f.risk.observed["route/"+plainID]
	require.Len(t, seen, 2, "the good sample and the bad one")
	require.Equal(t, n(1), seen[1].Value)
	require.Greater(t, seen[1].Revision, seen[0].Revision)
	require.Equal(t, "shortfall-0", f.risk.observed["intermediate_account/"+pool][1].Signal)

	// The packet that was sent still ends.
	f.ok(nil, f.ack(packet, ackOK))
	f.state(req, types.RequestState_REQUEST_STATE_DELIVERED, types.Holder_HOLDER_BENEFICIARY)
	require.Contains(t, f.risk.settled, "commit route/"+mainID)

	// An independent account is not affected.
	f.ok(f.msg.CreateAccount(f.ctx, &types.MsgCreateAccount{Owner: owner, Id: "acme/other", Denoms: []string{usd}}))
	c := f.config()
	c.Account, c.Cctp = "acme/other", nil
	f.route("acme/third", c)
	f.open(f.terms("acme/r5", "acme/third", 30, 30, 0))
	f.dispatch("acme/r5")

	resume := func(height int64) (any, error) {
		return f.msg.Resume(f.ctx, &types.MsgResume{Owner: owner, Incident: 1, SampleHeight: height, Reason: "returned by the operator"})
	}
	correct := func(kind types.MovementKind, op string, amount int64) (any, error) {
		return f.msg.Correct(f.ctx, &types.MsgCorrect{
			Owner: owner, OperationId: op, Account: pool, Denom: usd, Kind: kind, Amount: n(amount), Reference: "tx 77",
		})
	}
	debit, credit := types.MovementKind_MOVEMENT_KIND_CORRECTION_DEBIT, types.MovementKind_MOVEMENT_KIND_CORRECTION_CREDIT
	observe := func() int64 {
		res, err := f.msg.ObserveBalance(f.ctx, &types.MsgObserveBalance{Signer: stranger, Account: pool, Denom: usd})
		f.ok(res, err)
		return res.Sample.Height
	}
	f.refused(pledgeway.ErrState, func() (any, error) { return resume(good.Sample.Height) })
	f.lose(-1) // the unit comes back
	f.next()
	f.refused(pledgeway.ErrState, func() (any, error) { return resume(good.Sample.Height) })
	unexplained := observe()
	f.refused(pledgeway.ErrState, func() (any, error) { return resume(unexplained) })
	held("acme/r2")

	f.refused(pledgeway.ErrInsufficient, func() (any, error) { return correct(debit, "a", 2) })
	f.refused(pledgeway.ErrInsufficient, func() (any, error) { return correct(credit, "a", 1) })
	for range 2 {
		f.ok(correct(debit, "a", 1))
	}
	f.refused(pledgeway.ErrConflict, func() (any, error) { return correct(credit, "a", 1) })
	// Writing off the loss is not enough while requests are owed the money.
	f.next()
	short := observe()
	f.refused(pledgeway.ErrInsufficient, func() (any, error) { return resume(short) })
	f.ok(correct(credit, "b", 1))
	f.refused(pledgeway.ErrState, func() (any, error) { return resume(unexplained) })
	f.next()
	fresh := observe()
	f.refused(pledgeway.ErrUnauthorized, func() (any, error) {
		return f.msg.Resume(f.ctx, &types.MsgResume{Owner: applicant, Incident: 1, SampleHeight: fresh, Reason: "x"})
	})
	for range 2 {
		f.ok(resume(fresh))
	}
	require.EqualValues(t, 0, f.risk.reconciled["route/"+mainID])
	f.dispatch("acme/r2")
	f.dispatch("acme/r3")
	require.EqualValues(t, 10, f.held())
}

func TestLossGrowsDuringAnIncident(t *testing.T) {
	f := newFixture(t)
	f.ready(req, 100, 90, 0)
	f.lose(1)
	f.next()
	f.lose(4)
	f.next()
	i, err := f.query.Incident(f.ctx, &types.QueryIncidentRequest{Id: 1})
	require.NoError(t, err)
	require.Equal(t, n(5), i.Incident.Shortfall)
	f.next()
	all, err := f.query.Incidents(f.ctx, &types.QueryIncidentsRequest{})
	require.NoError(t, err)
	require.Len(t, all.Incidents, 1)
}

func TestSurplusDoesNotPause(t *testing.T) {
	f := newFixture(t)
	f.ready(req, 100, 90, 0)
	f.lose(-7)
	f.next()
	require.Equal(t, n(7), f.position().Unexplained)
	f.dispatch(req)
	f.next()
	require.EqualValues(t, 0, f.position().Ledger.Incident)
}

func TestDispatchIsRefusedWhole(t *testing.T) {
	f := newFixture(t)
	f.ready(req, 100, 90, 0)
	boom := errors.New("boom")
	send := func() (any, error) { return f.msg.Dispatch(f.ctx, &types.MsgDispatch{Signer: operator, Request: req}) }
	f.refused(pledgeway.ErrUnauthorized, func() (any, error) { return f.msg.Dispatch(f.ctx, &types.MsgDispatch{Signer: stranger, Request: req}) })

	f.policy.refuse = pledgeway.ErrHeld
	f.refused(pledgeway.ErrHeld, send)
	f.policy.refuse = nil
	f.policy.granted[applicant] = false
	f.refused(pledgeway.ErrUnauthorized, send)
	f.policy.granted[applicant] = true
	f.risk.covered["route/"+mainID], f.risk.refuse = true, pledgeway.ErrHeld
	f.refused(pledgeway.ErrHeld, send)
	f.risk.refuse = nil
	f.bank.fail = boom
	f.refused(boom, send)
	f.bank.fail = nil
	f.ibc.extra = 1
	f.refused(pledgeway.ErrInsufficient, send)
	f.ibc.extra = 0
	f.k.SetPrincipalCheck(func(sdk.Context, sdk.AccAddress) error { return boom })
	f.refused(boom, send)
	f.k.SetPrincipalCheck(func(sdk.Context, sdk.AccAddress) error { return nil })
	f.ibc.hook = func(ctx sdk.Context) error { _, err := f.k.Dispatch(ctx, req, operator, operator); return err }
	f.refused(pledgeway.ErrState, send)
	f.ibc.hook = func(ctx sdk.Context) error {
		_, err := f.k.Recover(ctx, &types.MsgRecover{Signer: applicant, Request: req})
		return err
	}
	f.refused(pledgeway.ErrState, send)
	f.ibc.hook = nil

	// A route that was switched to another channel or asset does not send.
	saved := *f.ibc
	for name, change := range map[string]func(){
		"closed":       func() { f.ibc.channel.State = channeltypes.CLOSED },
		"counterparty": func() { f.ibc.channel.Counterparty.ChannelId = "channel-8" },
		"chain":        func() { f.ibc.chain = "remote-2" },
		"trace":        func() { f.ibc.trace = "transfer/channel-3/" + usd },
	} {
		t.Run(name, func(t *testing.T) {
			change()
			f.refused(pledgeway.ErrNotAllowed, send)
			*f.ibc = saved
		})
	}
	f.ok(f.msg.ActivateRoute(f.ctx, &types.MsgActivateRoute{Owner: owner, Id: mainID}))
	f.refused(pledgeway.ErrHeld, send)
	f.ok(f.msg.ActivateRoute(f.ctx, &types.MsgActivateRoute{Owner: owner, Id: mainID, Version: 1}))
	late := f.ctx
	f.ctx = f.ctx.WithBlockHeight(500)
	f.refused(pledgeway.ErrExpired, send)
	f.ctx = late
	f.ok(send())
	require.Equal(t, addr(account("beneficiary")).String(), f.policy.last.Recipient)
}

func TestAlteredPacketIsNotSettled(t *testing.T) {
	f := newFixture(t)
	f.ready(req, 100, 90, 0)
	packet := f.packet(f.dispatch(req).Sequence)
	packet.Data = append(packet.Data, ' ')
	f.refused(pledgeway.ErrEvidence, func() (any, error) { return nil, f.ack(packet, ackOK) })
	packet.Data = packet.Data[:len(packet.Data)-1]
	f.refused(pledgeway.ErrEvidence, func() (any, error) { return nil, f.ack(packet, []byte("junk")) })
	// A packet that belongs to nobody here passes through.
	packet.Sequence = 99
	ran := false
	require.NoError(t, f.k.OnTimeout(f.ctx, packet, func(sdk.Context) error { ran = true; return nil }))
	require.True(t, ran)
}

func TestRecoverIsRefusedWhole(t *testing.T) {
	f := newFixture(t)
	f.ready(req, 100, 90, 0)
	boom := errors.New("boom")
	do := func() (any, error) { return f.recover(req) }
	f.policy.refuse = pledgeway.ErrHeld
	f.refused(pledgeway.ErrHeld, do)
	f.policy.refuse = nil
	f.bank.fail = boom
	f.refused(boom, do)
	f.bank.fail = nil
	f.bank.redirect = addr(stranger)
	f.refused(pledgeway.ErrInsufficient, do)
	f.bank.redirect = nil
	f.bank.short = 1
	f.refused(pledgeway.ErrInsufficient, do)
	f.bank.short = 0
	f.ok(do())
}

func TestRoutes(t *testing.T) {
	f := newFixture(t)
	set := func(who, id string, version uint64, c types.RouteConfig) func() (any, error) {
		return func() (any, error) {
			return f.msg.SetRoute(f.ctx, &types.MsgSetRoute{Owner: who, Id: id, Version: version, Config: c})
		}
	}
	before := f.dump()
	f.ok(set(owner, mainID, 1, f.config())())
	require.Equal(t, before, f.dump())
	c := f.config()
	c.MaxAmount = n(5)
	f.refused(pledgeway.ErrConflict, set(owner, mainID, 1, c))
	f.refused(pledgeway.ErrConflict, set(owner, mainID, 3, c))
	f.refused(pledgeway.ErrUnauthorized, set(stranger, mainID, 2, c))
	f.refused(pledgeway.ErrUnauthorized, set(stranger, "acme/new", 1, c))
	f.refused(pledgeway.ErrUnauthorized, set(stranger, "other/new", 1, c)) // not their account
	c.Denom, c.Trace, c.DestinationTrace = "umore", "umore", "transfer/channel-7/umore"
	f.refused(pledgeway.ErrNotAllowed, set(owner, mainID, 2, c))
	c = f.config()
	c.DestinationTrace = "transfer/channel-9/" + usd
	_, err := set(owner, mainID, 2, c)()
	require.ErrorContains(t, err, "arrives as")

	// A request keeps the version it was opened for.
	f.ready(req, 100, 90, 0)
	c = f.config()
	c.MaxAmount = n(5)
	f.ok(set(owner, mainID, 2, c)())
	f.ok(f.msg.ActivateRoute(f.ctx, &types.MsgActivateRoute{Owner: owner, Id: mainID, Version: 2}))
	f.dispatch(req)
	f.refused(pledgeway.ErrNotFound, func() (any, error) {
		return f.msg.ActivateRoute(f.ctx, &types.MsgActivateRoute{Owner: owner, Id: mainID, Version: 3})
	})
}

func TestAccountTerms(t *testing.T) {
	f := newFixture(t)
	create := func(m types.MsgCreateAccount) func() (any, error) {
		return func() (any, error) { return f.msg.CreateAccount(f.ctx, &m) }
	}
	f.refused(pledgeway.ErrConflict, create(types.MsgCreateAccount{Owner: owner, Id: pool, Denoms: []string{usd}}))
	f.refused(pledgeway.ErrUnauthorized, create(types.MsgCreateAccount{Owner: stranger, Id: "acme/new", Denoms: []string{usd}}))
	f.ok(create(types.MsgCreateAccount{Owner: owner, Id: pool, Denoms: []string{usd, "uother"}})())

	// Money that was sent to the address early belongs to the opening balance.
	f.bank.add(f.ctx, types.AccountAddress("acme/new"), coin(3))
	f.ok(create(types.MsgCreateAccount{Owner: owner, Id: "acme/new", Denoms: []string{usd}, Recovery: executor})())
	res, err := f.query.Account(f.ctx, &types.QueryAccountRequest{Id: "acme/new"})
	require.NoError(t, err)
	require.True(t, res.Positions[0].Unexplained.IsZero())
}

func TestCommandHandler(t *testing.T) {
	f := newFixture(t)
	f.ready(req, 100, 90, 0)
	h := f.k.CommandHandler()
	body, err := (&types.DispatchCommand{Request: req}).Marshal()
	require.NoError(t, err)
	require.NoError(t, h.Validate(f.ctx, 1, body))
	require.True(t, pledgeway.IsTerminal(h.Validate(f.ctx, 2, body)))
	require.True(t, pledgeway.IsTerminal(h.Validate(f.ctx, 1, append(body, 0x7a, 0))))

	r := expected.CommandRequest{Version: 1, Body: body, Publisher: operator, Executor: executor}
	f.lose(1)
	_, err = h.Handle(f.ctx, r)
	require.ErrorIs(t, err, pledgeway.ErrHeld)
	require.False(t, pledgeway.IsTerminal(err), "the queue tries again")
	f.lose(-1)
	first, err := h.Handle(f.ctx, r)
	require.NoError(t, err)
	require.Equal(t, executor, f.policy.last.Signer)
	again, err := h.Handle(f.ctx, r)
	require.NoError(t, err)
	require.Equal(t, first, again)
	r.Publisher = stranger
	_, err = h.Handle(f.ctx, r)
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)
}

func TestWithoutAdapter(t *testing.T) {
	f := newFixture(t)
	k := keeper.NewKeeper(codectestutil.CodecOptions{}.NewCodec(), runtime.NewKVStoreService(f.keys[types.StoreKey]), f.bank, f.policy, f.risk, f.ibc, f.ibc, gov)
	res, err := keeper.NewQueryServerImpl(k).Adapter(f.ctx, nil)
	require.NoError(t, err)
	require.Empty(t, res.Name)
	_, err = keeper.NewMsgServerImpl(k).UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: testParams()})
	require.ErrorIs(t, err, pledgeway.ErrNotAllowed)
	g := types.DefaultGenesis()
	g.Params = testParams()
	require.ErrorIs(t, k.InitGenesis(f.ctx, *g), pledgeway.ErrNotAllowed)
}

func TestQueriesArePaged(t *testing.T) {
	f := newFixture(t)
	for _, r := range []string{"acme/a", "acme/b", "acme/c"} {
		f.open(f.terms(r, plainID, 10, 10, 0))
	}
	page := &query.PageRequest{Limit: 2}
	res, err := f.query.Requests(f.ctx, &types.QueryRequestsRequest{Route: plainID, Pagination: page})
	require.NoError(t, err)
	require.Len(t, res.Requests, 2)
	res, err = f.query.Requests(f.ctx, &types.QueryRequestsRequest{Route: plainID, Pagination: &query.PageRequest{Key: res.Pagination.NextKey}})
	require.NoError(t, err)
	require.Len(t, res.Requests, 1)
	_, err = f.query.Requests(f.ctx, &types.QueryRequestsRequest{Route: plainID, Pagination: &query.PageRequest{Offset: 1}})
	require.Error(t, err)
	moves, err := f.query.Movements(f.ctx, &types.QueryMovementsRequest{Account: pool, Denom: usd, Pagination: page})
	require.NoError(t, err)
	require.Len(t, moves.Movements, 2)
	moves, err = f.query.Movements(f.ctx, &types.QueryMovementsRequest{Account: pool, Denom: usd, Pagination: &query.PageRequest{Key: moves.Pagination.NextKey}})
	require.NoError(t, err)
	require.Len(t, moves.Movements, 1)
	require.EqualValues(t, 3, moves.Movements[0].Sequence)
}

// A mint is credited by ConfirmMint and by nothing else, whatever comes first.
func TestMintIsCreditedOnce(t *testing.T) {
	f := newFixture(t)
	credit := func(op string, amount int64) (any, error) {
		return f.msg.Correct(f.ctx, &types.MsgCorrect{
			Owner: owner, OperationId: op, Account: pool, Denom: usd, Kind: types.MovementKind_MOVEMENT_KIND_CORRECTION_CREDIT, Amount: n(amount), Reference: "unknown credit",
		})
	}
	confirm := func(request, mint string) (any, error) {
		return f.msg.ConfirmMint(f.ctx, &types.MsgConfirmMint{Signer: stranger, Request: request, Mint: mint})
	}
	first, second := f.minted(req, 100, 90, 2), f.minted("acme/r2", 50, 40, 0)
	f.lose(-7) // a gift
	f.next()
	f.refused(pledgeway.ErrInsufficient, func() (any, error) { return credit("a", 98) })
	f.refused(pledgeway.ErrInsufficient, func() (any, error) { return credit("a", 8) })
	f.ok(credit("a", 7))
	f.ok(confirm(req, first))
	f.refused(pledgeway.ErrInsufficient, func() (any, error) { return credit("b", 1) })
	f.ok(confirm("acme/r2", second))
	f.refused(pledgeway.ErrInsufficient, func() (any, error) { return credit("b", 1) })
	f.next()
	require.Equal(t, n(155), f.position().Ledger.Credited)
	require.False(t, f.position().Paused)
	f.dispatch(req)
	f.dispatch("acme/r2")
}

// A mint can reach the address before the account is there.
func TestEarlyMintIsNotOpeningBalance(t *testing.T) {
	f := newFixture(t)
	const early = "acme/early"
	c := f.config()
	c.Account = early
	terms := f.terms(req, "acme/later", 100, 90, 0)
	commitment, err := terms.Commitment(f.ctx.ChainID())
	require.NoError(t, err)
	m := f.message(commitment, 100, 0)
	m.MintRecipient = cctp.Word(types.AccountAddress(early))
	b, a := f.attest(m)
	mint, err := f.msg.SimulateMint(f.ctx, &types.MsgSimulateMint{Signer: stranger, Message: b, Attestation: a})
	f.ok(mint, err)
	f.bank.add(f.ctx, types.AccountAddress(early), coin(3))

	f.ok(f.msg.CreateAccount(f.ctx, &types.MsgCreateAccount{Owner: owner, Id: early, Denoms: []string{usd}}))
	f.route("acme/later", c)
	f.open(terms)
	f.ok(f.msg.ReportBurn(f.ctx, &types.MsgReportBurn{Observer: observer, Request: req, Burn: burn("a")}))
	f.ok(f.msg.ConfirmAttestation(f.ctx, &types.MsgConfirmAttestation{Signer: stranger, Request: req, Message: b, Attestation: a}))
	f.next()
	f.ok(f.msg.ConfirmMint(f.ctx, &types.MsgConfirmMint{Signer: stranger, Request: req, Mint: mint.Mint}))
	f.next()
	res, err := f.query.Account(f.ctx, &types.QueryAccountRequest{Id: early})
	require.NoError(t, err)
	require.Equal(t, n(3), res.Positions[0].Ledger.Opening)
	require.True(t, res.Positions[0].Missing.IsZero())
	f.dispatch(req)
}

// Money that nobody claims hides no loss, and the owner can book it once.
func TestUnclaimedMint(t *testing.T) {
	f := newFixture(t)
	mint, message := f.gift(100)
	require.Equal(t, n(100), f.position().Now.Unconfirmed)
	require.Equal(t, n(100), f.position().Now.Expected)
	require.True(t, f.position().Unexplained.IsZero())

	f.lose(60)
	require.Equal(t, n(60), f.position().Missing)
	require.True(t, f.position().Paused)
	f.lose(-60)

	// A reference that looks like the mint's evidence is only text.
	f.lose(-1)
	f.ok(f.msg.Correct(f.ctx, &types.MsgCorrect{
		Owner: owner, OperationId: "text", Account: pool, Denom: usd, Kind: types.MovementKind_MOVEMENT_KIND_CORRECTION_CREDIT, Amount: n(1), Reference: types.MintEvidence(mint),
	}))
	bad := func(want error, change func(*types.MsgBookMint)) {
		t.Helper()
		m := types.MsgBookMint{Owner: owner, OperationId: "bad", Account: pool, Adapter: "simulated", Mint: mint, Message: message}
		change(&m)
		f.refused(want, func() (any, error) { return f.msg.BookMint(f.ctx, &m) })
	}
	bad(pledgeway.ErrUnauthorized, func(m *types.MsgBookMint) { m.Owner = stranger })
	bad(pledgeway.ErrNotAllowed, func(m *types.MsgBookMint) { m.Adapter = "real" })
	bad(pledgeway.ErrNotFound, func(m *types.MsgBookMint) { m.Mint = "6-00" })
	bad(pledgeway.ErrEvidence, func(m *types.MsgBookMint) { m.Message = append([]byte{1}, message...) })
	bad(pledgeway.ErrLimit, func(m *types.MsgBookMint) { m.Message = make([]byte, cctp.MaxLength+1) })
	f.ok(f.msg.CreateAccount(f.ctx, &types.MsgCreateAccount{Owner: owner, Id: "acme/other", Denoms: []string{usd}}))
	bad(pledgeway.ErrEvidence, func(m *types.MsgBookMint) { m.Account = "acme/other" })

	for range 2 {
		res, err := f.book("a", mint, message)
		f.ok(res, err)
		require.EqualValues(t, 2, res.Movement)
	}
	bad(pledgeway.ErrConflict, func(*types.MsgBookMint) {})
	require.Equal(t, n(101), f.position().Ledger.Credited)
	require.True(t, f.position().Now.Unconfirmed.IsZero())
	require.Equal(t, n(101), f.position().Now.Expected)
}

// The owner cannot book what a request can still confirm, and what the owner
// has booked no request can confirm.
func TestBookedMintIsNotConfirmed(t *testing.T) {
	f := newFixture(t)
	mint := func(m []byte, a []byte) string {
		res, err := f.msg.SimulateMint(f.ctx, &types.MsgSimulateMint{Signer: stranger, Message: m, Attestation: a})
		f.ok(res, err)
		f.next()
		return res.Mint
	}
	attest := func(m, a []byte) (any, error) {
		return f.msg.ConfirmAttestation(f.ctx, &types.MsgConfirmAttestation{Signer: stranger, Request: req, Message: m, Attestation: a})
	}
	terms := f.terms(req, mainID, 100, 90, 0)
	commitment, err := terms.Commitment(f.ctx.ChainID())
	require.NoError(t, err)

	// Paid before the request exists.
	early, earlySig := f.attest(f.message(commitment, 100, 0))
	first := mint(early, earlySig)
	f.ok(f.book("early", first, early))
	f.open(terms)
	f.ok(f.msg.ReportBurn(f.ctx, &types.MsgReportBurn{Observer: observer, Request: req, Burn: burn("a")}))
	f.refused(pledgeway.ErrConflict, func() (any, error) { return attest(early, earlySig) })

	// Two payments for one request: it takes one, and the other is left over.
	second, secondSig := f.attest(f.message(commitment, 100, 0))
	third, thirdSig := f.attest(f.message(commitment, 100, 0))
	two, three := mint(second, secondSig), mint(third, thirdSig)
	f.refused(pledgeway.ErrState, func() (any, error) { return f.book("b", two, second) })
	f.refused(pledgeway.ErrState, func() (any, error) { return f.book("b", three, third) })
	f.ok(attest(second, secondSig))
	f.refused(pledgeway.ErrState, func() (any, error) { return f.book("b", two, second) })
	f.ok(f.book("b", three, third))
	f.ok(f.msg.ConfirmMint(f.ctx, &types.MsgConfirmMint{Signer: stranger, Request: req, Mint: two}))
	f.refused(pledgeway.ErrState, func() (any, error) { return f.book("c", two, second) })
	require.Equal(t, n(300), f.position().Ledger.Credited)
	require.True(t, f.position().Now.Unconfirmed.IsZero())
	f.dispatch(req)
}
