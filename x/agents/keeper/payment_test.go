package keeper_test

import (
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/agents/types"
	collateraltypes "github.com/terra-money/core/v2/x/collateral/types"
	intentstypes "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

func (f *fixture) trySubmit(mandate string, doc intentstypes.IntentDoc) func() error {
	return func() error { _, err := f.submit(mandate, doc); return err }
}

func (f *fixture) toStranger(d intentstypes.IntentDoc) intentstypes.IntentDoc {
	var err error
	d.Payload, err = (&collateraltypes.GuaranteePayload{Reservation: "acme/stranger", Beneficiary: f.stranger.addr}).Marshal()
	require.NoError(f, err)
	return d
}

// AG1: two payments of 2,000 fit in 5,000, a third does not, another
// recipient gets nothing, and retries use nothing.
func TestADelegateSpendsWithinOneMandate(t *testing.T) {
	f := newFixture(t)
	id := f.grant(nil)
	first := f.doc(id, payType, 2_000)
	a := f.open(id, first)
	require.Equal(t, [3]int64{0, 2_000, 3_000}, f.used(id))
	require.NoError(t, f.fill(a, "f", 2_000))
	b := f.open(id, f.doc(id, payType, 2_000))
	require.NoError(t, f.fill(b, "f", 2_000))
	require.Equal(t, [3]int64{4_000, 0, 1_000}, f.used(id))
	require.Equal(t, int64(4_000), f.paid(f.supplier))

	f.refuses(pledgeway.ErrInsufficient, false, f.trySubmit(id, f.doc(id, payType, 2_000)))
	f.refuses(pledgeway.ErrUnauthorized, true, f.trySubmit(id, f.doc(id, payType, 2_001)))

	before := f.state()
	res, err := f.msg.SubmitDelegated(f.ctx, f.signed(f.agent, id, first))
	require.NoError(t, err)
	require.True(t, res.Existing)
	require.Equal(t, a, res.IntentId)
	require.NoError(t, f.fill(a, "f", 2_000))
	require.Equal(t, before, f.state())
	require.Equal(t, 2, f.count(types.EventMandateUsed))

	c := f.open(id, f.toStranger(f.doc(id, payType, 1_000)))
	f.refusesFill(pledgeway.ErrUnauthorized, true, c, 1_000)
	require.Zero(t, f.paid(f.stranger))
	// The delegate takes the bad instruction back and gets the allowance.
	_, err = f.msg.CancelDelegated(f.ctx, &types.MsgCancelDelegated{Delegate: f.agent.addr, IntentId: c})
	require.NoError(t, err)
	require.Equal(t, [3]int64{4_000, 0, 1_000}, f.used(id))
}

// AG3, first half: what was open when the mandate ended pays nothing.
func TestRevocationStopsOpenIntents(t *testing.T) {
	f := newFixture(t)
	id := f.grant(nil)
	open := f.open(id, f.doc(id, payType, 2_000))
	require.NoError(t, f.tryRevoke(f.revoker, id)())
	// The same block, right after the revocation.
	f.refusesFill(pledgeway.ErrUnauthorized, true, open, 2_000)
	f.refuses(pledgeway.ErrUnauthorized, true, f.trySubmit(id, f.doc(id, payType, 1)))
	f.refuses(pledgeway.ErrUnauthorized, true, func() error {
		_, err := f.msg.CancelDelegated(f.ctx, &types.MsgCancelDelegated{Delegate: f.agent.addr, IntentId: open})
		return err
	})
	require.Zero(t, f.paid(f.supplier))
	require.Equal(t, [3]int64{0, 2_000, 0}, f.used(id))
	// The principal can close it, although the mandate has ended.
	_, err := f.intents.Cancel(f.ctx, f.owner.addr, open)
	require.NoError(t, err)
	require.Equal(t, [3]int64{0, 0, 0}, f.used(id))
}

func TestThePeriodIsCheckedAgainAtExecution(t *testing.T) {
	f := newFixture(t)
	id := f.grant(func(t *types.MandateTerms) {
		t.Scope.Expires = pledgeway.Deadline{Height: 50}
		t.Scope.NotBeforeUnixTime = 1_001
	})
	f.refuses(pledgeway.ErrState, false, f.trySubmit(id, f.doc(id, payType, 1)))
	f.ctx = f.ctx.WithBlockTime(time.Unix(1_001, 0))
	open := f.open(id, f.doc(id, payType, 1))
	f.ctx = f.ctx.WithBlockHeight(50)
	f.refusesFill(pledgeway.ErrExpired, true, open, 1)
	f.refuses(pledgeway.ErrExpired, true, f.trySubmit(id, f.doc(id, payType, 1)))
}

// Exported state that starts another chain carries no usable mandate.
// x/intents refuses the fill there as well.
func TestAMandateIsForOneChain(t *testing.T) {
	f := newFixture(t)
	id := f.grant(nil)
	open := f.open(id, f.doc(id, payType, 1))
	f.ctx = f.ctx.WithChainID("fork-1")
	f.refusesFill(pledgeway.ErrNotAllowed, true, open, 1)
	m, err := f.k.GetMandate(f.ctx, id)
	require.NoError(t, err)
	require.ErrorIs(t, m.Standing(f.ctx), pledgeway.ErrUnauthorized)
}

func TestAReductionAppliesToOpenIntents(t *testing.T) {
	for name, c := range map[string]struct {
		change   func(*fixture, *types.Scope)
		want     error
		terminal bool
	}{
		"each":        {func(_ *fixture, s *types.Scope) { s.Limits[0].MaxPerOperation = sdkmath.NewInt(1_999) }, pledgeway.ErrUnauthorized, true},
		"total":       {func(_ *fixture, s *types.Scope) { s.Limits[0] = limit(usd, 2_000, 3_999) }, pledgeway.ErrInsufficient, false},
		"beneficiary": {func(f *fixture, s *types.Scope) { s.Beneficiaries = []string{f.stranger.addr} }, pledgeway.ErrUnauthorized, true},
		"asset":       {func(_ *fixture, s *types.Scope) { s.Limits = s.Limits[1:] }, pledgeway.ErrUnauthorized, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			id := f.grant(func(t *types.MandateTerms) {
				t.Scope.Beneficiaries = append(t.Scope.Beneficiaries, f.stranger.addr)
				t.Scope.Limits = append(t.Scope.Limits, limit("uother", 1, 1))
			})
			require.NoError(t, f.fill(f.open(id, f.doc(id, payType, 2_000)), "f", 2_000))
			open := f.open(id, f.doc(id, payType, 2_000))
			require.NoError(t, f.tryReduce(f.owner, id, func(s *types.Scope) { c.change(f, s) })())
			f.refusesFill(c.want, c.terminal, open, 2_000)
		})
	}
}

// Whatever a handler does inside a fill, the payment is judged as the vault
// sees it.
func TestNestedSubstitutionFailsBeforeTheDebit(t *testing.T) {
	for name, c := range map[string]struct {
		swap     func(*fixture, *expected.ConsumeRequest)
		want     error
		terminal bool
	}{
		"recipient": {func(f *fixture, r *expected.ConsumeRequest) {
			r.Reservation, r.Beneficiary = "acme/stranger", f.stranger.addr
		}, pledgeway.ErrUnauthorized, true},
		"principal": {func(f *fixture, r *expected.ConsumeRequest) { r.Principal = f.stranger.addr }, pledgeway.ErrUnauthorized, true},
		"more":      {func(_ *fixture, r *expected.ConsumeRequest) { r.Amount = sdkmath.NewInt(1_001) }, pledgeway.ErrUnauthorized, true},
		"less":      {func(_ *fixture, r *expected.ConsumeRequest) { r.Amount = sdkmath.NewInt(999) }, pledgeway.ErrNotAllowed, false},
		"asset":     {func(_ *fixture, r *expected.ConsumeRequest) { r.Reservation, r.Denom = "acme/other", "uother" }, pledgeway.ErrUnauthorized, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			// The mandate allows the other asset, but the intent does not.
			id := f.grant(func(t *types.MandateTerms) { t.Scope.Limits = append(t.Scope.Limits, limit("uother", 2_000, 5_000)) })
			open := f.open(id, f.doc(id, payType, 1_000))
			f.handler.swap = func(r *expected.ConsumeRequest) { c.swap(f, r) }
			f.refusesFill(c.want, c.terminal, open, 1_000)
			f.handler.swap = nil
			require.NoError(t, f.fill(open, "f", 1_000))
		})
	}
}

// A handler that moves money past the policy is opaque, so a delegate cannot
// use it. A payment while the intent opens or in another module's name is
// refused too.
func TestOpaqueHandlers(t *testing.T) {
	f := newFixture(t)
	id := f.grant(nil)
	f.handler.instead = func(ctx sdk.Context, _ intentstypes.Intent, _ expected.FillRequest) error {
		return f.bank.SendCoinsFromModuleToAccount(ctx, collateraltypes.ModuleName, sdk.MustAccAddressFromBech32(f.stranger.addr), sdk.NewCoins(sdk.NewInt64Coin(usd, 1_000)))
	}
	open := f.open(id, f.doc(id, payType, 1_000))
	f.refusesFill(pledgeway.ErrNotAllowed, false, open, 1_000)

	f.handler.instead = nil
	f.handler.opening = func(ctx sdk.Context, i intentstypes.Intent) error {
		_, err := f.handler.Fill(ctx, i, expected.FillRequest{FillID: "early", Executor: f.executor.addr, Quantity: i.Doc.Quantity})
		return err
	}
	f.refuses(pledgeway.ErrUnauthorized, true, f.trySubmit(id, f.doc(id, payType, 1_000)))
	f.handler.opening = nil

	// This type's handler was registered without a guard.
	f.refuses(pledgeway.ErrNotAllowed, false, f.trySubmit(id, f.doc(id, looseType, 1_000)))
}

func TestVaultAndActionScope(t *testing.T) {
	for name, change := range map[string]func(*types.Scope){
		"other vault":  func(s *types.Scope) { s.Vaults = []string{"acme/second", "other"} },
		"other action": func(s *types.Scope) { s.Actions = []string{expected.ActionWithdraw} },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			id := f.grant(func(t *types.MandateTerms) { change(&t.Scope) })
			f.refusesFill(pledgeway.ErrUnauthorized, true, f.open(id, f.doc(id, payType, 1)), 1)
		})
	}
	f := newFixture(t)
	id := f.grant(func(t *types.MandateTerms) { t.Scope.Vaults = []string{"acme"} })
	require.NoError(t, f.fill(f.open(id, f.doc(id, payType, 1)), "f", 1))
}

func TestWhoMaySubmit(t *testing.T) {
	f := newFixture(t)
	id, other := f.grant(nil), f.grant(nil)
	doc := f.doc(id, payType, 1)

	for _, who := range []account{f.stranger, f.owner, f.executor} {
		f.refuses(pledgeway.ErrUnauthorized, false, func() error { _, err := f.msg.SubmitDelegated(f.ctx, f.signed(who, id, doc)); return err })
	}
	relayed := f.signed(f.agent, id, doc)
	for name, change := range map[string]func(*types.MsgSubmitDelegated){
		"unsigned":      func(m *types.MsgSubmitDelegated) { m.PublicKey, m.Signature = nil, nil },
		"no key":        func(m *types.MsgSubmitDelegated) { m.PublicKey = nil },
		"no signature":  func(m *types.MsgSubmitDelegated) { m.Signature = nil },
		"changed terms": func(m *types.MsgSubmitDelegated) { m.Doc.Quantity = sdkmath.NewInt(2) },
	} {
		t.Run(name, func(*testing.T) {
			m := *relayed
			change(&m)
			f.refuses(pledgeway.ErrUnauthorized, false, func() error { _, err := f.msg.SubmitDelegated(f.ctx, &m); return err })
		})
	}
	// A signature for one mandate cannot charge another, even with a nonce
	// that would fit it.
	fits := doc
	fits.Nonce = types.NoncePrefix(other) + "x"
	swapped := f.signed(f.agent, id, fits)
	swapped.MandateId = other
	f.refuses(pledgeway.ErrUnauthorized, false, func() error { _, err := f.msg.SubmitDelegated(f.ctx, swapped); return err })
	// The principal's own nonces stay the principal's.
	own := doc
	own.Nonce = "invoice-7"
	f.refuses(pledgeway.ErrUnauthorized, false, f.trySubmit(id, own))

	require.NoError(t, f.trySubmit(id, doc)())
	f.refuses(pledgeway.ErrConflict, false, f.trySubmit(other, doc))
	// The delegate may also send the transaction itself.
	res, err := f.msg.SubmitDelegated(f.ctx, &types.MsgSubmitDelegated{Submitter: f.agent.addr, MandateId: id, Doc: f.doc(id, payType, 1)})
	require.NoError(t, err)
	require.False(t, res.Existing)
	f.refuses(pledgeway.ErrUnauthorized, false, func() error {
		_, err := f.msg.CancelDelegated(f.ctx, &types.MsgCancelDelegated{Delegate: f.stranger.addr, IntentId: res.IntentId})
		return err
	})
}

// A delegate that lends authority on lends only its own.
func TestASubDelegateGetsNothingOfTheFirstPrincipal(t *testing.T) {
	f := newFixture(t)
	id := f.grant(nil)
	f.refuses(pledgeway.ErrUnauthorized, false, f.tryGrant(f.agent, func(t *types.MandateTerms) { t.Delegate = f.stranger.addr }))

	sub := f.grant(func(t *types.MandateTerms) { t.Principal, t.Delegate = f.agent.addr, f.stranger.addr })
	doc := f.doc(sub, payType, 1)
	f.refuses(pledgeway.ErrUnauthorized, false, func() error { _, err := f.msg.SubmitDelegated(f.ctx, f.signed(f.stranger, sub, doc)); return err })
	// In the agent's own name it is accepted and cannot pay from the vault.
	doc.Principal = f.agent.addr
	res, err := f.msg.SubmitDelegated(f.ctx, f.signed(f.stranger, sub, doc))
	require.NoError(t, err)
	f.refusesFill(pledgeway.ErrUnauthorized, false, res.IntentId, 1)
	require.Equal(t, [3]int64{0, 0, 5_000}, f.used(id))
}

func (f *fixture) vaultRules(change func(*policytypes.Rules)) {
	f.Helper()
	r := policytypes.Rules{
		Scope: treasury, Admin: f.owner.addr, Guardian: f.admin.addr, Recovery: []string{f.gov.addr}, RecoveryThreshold: 1,
		RelaxationDelayBlocks: 1,
		Budgets:               []policytypes.Budget{{Denom: usd, Capacity: sdkmath.NewInt(3_000), RefillPerBlock: sdkmath.ZeroInt()}},
	}
	if change != nil {
		change(&r)
	}
	_, err := f.rules.SetRules(f.ctx, &policytypes.MsgSetRules{Signer: f.owner.addr, Rules: r})
	require.NoError(f, err)
}

// Two delegates and the principal draw on one vault budget.
func TestMandatesShareTheVaultsBudget(t *testing.T) {
	f := newFixture(t)
	f.vaultRules(nil)
	one, two := f.grant(nil), f.grant(func(t *types.MandateTerms) { t.Delegate = f.stranger.addr })
	a := f.open(one, f.doc(one, payType, 2_000))
	res, err := f.msg.SubmitDelegated(f.ctx, f.signed(f.stranger, two, f.doc(two, payType, 1_500)))
	require.NoError(t, err)
	require.NoError(t, f.fill(a, "f", 2_000))
	f.refusesFill(pledgeway.ErrHeld, false, res.IntentId, 1_500)

	own := f.doc(one, payType, 1_000)
	own.Nonce = "own"
	b, id, err := own.SigningBytes()
	require.NoError(t, err)
	sig, err := f.owner.key.Sign(b)
	require.NoError(t, err)
	_, _, err = f.intents.Submit(f.ctx, &intentstypes.MsgSubmitIntent{Submitter: f.owner.addr, Doc: own, PublicKey: f.owner.key.PubKey().Bytes(), Signature: sig})
	require.NoError(t, err)
	// The principal's own payment is not charged to a mandate.
	require.NoError(t, f.fill(id, "f", 1_000))
	require.Equal(t, [3]int64{2_000, 0, 3_000}, f.used(one))
	budget, err := f.budgets.Budget(f.ctx, &policytypes.QueryBudgetRequest{Scope: treasury, Denom: usd})
	require.NoError(t, err)
	require.True(t, budget.Budget.Available.IsZero())
}

func TestThePolicyStillDecides(t *testing.T) {
	f := newFixture(t)
	f.vaultRules(nil)
	id := f.grant(nil)
	open := f.open(id, f.doc(id, payType, 1_000))
	// The executor fills, and yet the frozen delegate stops the payment.
	_, err := f.rules.BlockWallet(f.ctx, &policytypes.MsgBlockWallet{
		Signer: f.admin.addr, Scope: treasury, Address: f.agent.addr, Direction: policytypes.Direction_DIRECTION_SOURCE,
	})
	require.NoError(t, err)
	f.refusesFill(pledgeway.ErrDenied, false, open, 1_000)

	g := newFixture(t)
	g.vaultRules(nil)
	id = g.grant(nil)
	open = g.open(id, g.doc(id, payType, 1_000))
	_, err = g.rules.Pause(g.ctx, &policytypes.MsgPause{Signer: g.admin.addr, Scope: treasury, Action: expected.ActionConsume})
	require.NoError(t, err)
	g.refusesFill(pledgeway.ErrHeld, false, open, 1_000)
}

func TestAFailedTransferKeepsTheAllowance(t *testing.T) {
	f := newFixture(t)
	id := f.grant(nil)
	open := f.open(id, f.doc(id, payType, 2_000))
	f.bank.fail = errBank
	f.refusesFill(errBank, false, open, 2_000)
	f.bank.fail = nil
	require.NoError(t, f.fill(open, "f", 2_000))
	require.Equal(t, [3]int64{2_000, 0, 3_000}, f.used(id))
}

func TestPartialFillsAndTheRest(t *testing.T) {
	f := newFixture(t)
	id := f.grant(nil)
	open := f.open(id, f.doc(id, partType, 2_000))
	require.NoError(t, f.fill(open, "a", 500))
	require.NoError(t, f.fill(open, "b", 700))
	require.Equal(t, [3]int64{1_200, 800, 3_000}, f.used(id))
	f.ctx = f.ctx.WithBlockHeight(900)
	require.NoError(t, f.intents.Expire(f.ctx, open))
	require.Equal(t, [3]int64{1_200, 0, 3_800}, f.used(id))
}

// A payment that a remote system confirms later stays charged until its
// module says what happened, also after the mandate ended.
func TestRemotePayments(t *testing.T) {
	f := newFixture(t)
	id := f.grant(nil)
	f.handler.instead = func(ctx sdk.Context, i intentstypes.Intent, req expected.FillRequest) error {
		r := f.handler.request(i, req)
		_, err := f.policy.ReserveBudget(ctx, policytypes.Action{
			Scope: r.Vault, Action: expected.ActionConsume, Principal: r.Principal, Signer: r.Signer,
			Denom: r.Denom, Amount: r.Amount, Recipient: r.Beneficiary, Operation: "route/" + i.Id,
		})
		return err
	}
	sent, lost := f.open(id, f.doc(id, payType, 1_000)), f.open(id, f.doc(id, payType, 2_000))
	require.NoError(t, f.fill(sent, "f", 1_000))
	require.NoError(t, f.fill(lost, "f", 2_000))
	require.Equal(t, [3]int64{3_000, 0, 2_000}, f.used(id))
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Len(t, g.RemotePayments, 2)
	require.NoError(t, g.Validate())

	require.NoError(t, f.policy.CommitBudget(f.ctx, "route/"+sent))
	require.NoError(t, f.tryRevoke(f.owner, id)())
	require.NoError(t, f.policy.ReleaseBudget(f.ctx, "route/"+lost))
	require.Equal(t, [3]int64{1_000, 0, 0}, f.used(id))
	for _, op := range []string{sent, lost} {
		f.refuses(pledgeway.ErrState, false, func() error { return f.policy.ReleaseBudget(f.ctx, "route/"+op) })
	}
}
