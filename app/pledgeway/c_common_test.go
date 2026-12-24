package pledgeway_test

import (
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	agents "github.com/terra-money/core/v2/x/agents/types"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	riskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	risk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

const cRisk = "vault/fund/main"

// cModules hold every record that these tests can change.
var cModules = pledgewayModules

func cInt(n int64) sdkmath.Int { return sdkmath.NewInt(n) }

// cRefused is bRefused for all the modules of cModules.
func cRefused(c *Chain, msg sdk.Msg, want error, why ...any) {
	c.t.Helper()
	money, state := bSnap(c), c.State(cModules...)
	c.Fails(msg, want, why...)
	bUnmoved(c, money)
	require.Equal(c.t, state, c.State(cModules...), why...)
}

// cRestart ends the block, exports the chain and imports it into a fresh
// application. The import runs the next block, in which windows move on and
// what was due is carried out. So the new chain is compared with the old one
// after the same block without a restart, in every module and balance.
func cRestart(c *Chain) {
	c.t.Helper()
	_, err := c.App.EndBlocker(c.Ctx)
	require.NoError(c.t, err)
	stayed := c.On(c.t)
	ctx, _ := c.Ctx.CacheContext()
	ctx = ctx.WithBlockHeight(c.Height() + 1).WithBlockTime(c.Ctx.BlockTime().Add(5 * time.Second)).WithEventManager(sdk.NewEventManager())
	_, err = stayed.App.BeginBlocker(ctx)
	require.NoError(c.t, err)
	_, err = stayed.App.EndBlocker(ctx)
	require.NoError(c.t, err)
	stayed.setCtx(ctx)
	want, money := stayed.State(cModules...), bSnap(stayed)

	c.importInto(c.Export())
	require.Equal(c.t, stayed.Height(), c.Height())
	require.Equal(c.t, stayed.Ctx.BlockTime(), c.Ctx.BlockTime())
	got := c.State(cModules...)
	for _, m := range cModules {
		require.JSONEq(c.t, want[m], got[m], "a restart changes %s", m)
	}
	bUnmoved(c, money)
}

// cVault gives the funder's vault extra money next to the fixture's advance.
func cVault(r *R1, extra int64) *R1 {
	r.t.Helper()
	r.Deposit("c-extra", extra)
	return r
}

// cReserved is an approved obligation with a reservation, ready to be paid.
func cReserved(r *R1, name, supplier string, amount int64) *R1 {
	r.t.Helper()
	n := bInvoice(r, name, supplier, amount+amount/10+1, amount, nil)
	n.OK(bReserveMsg(n, n.Reservation, amount))
	return n
}

// cTerms lend the funder's vault to the agent, the actor "second".
func cTerms(c *Chain, nonce string, perOp, total int64, suppliers ...string) agents.MandateTerms {
	t := agents.MandateTerms{
		ChainId: ChainID, Principal: c.Actor("funder").String(), Delegate: c.Actor("second").String(),
		Revoker: c.Actor("guardian").String(), FeeSponsor: c.Actor("buyer").String(), Nonce: nonce,
		Scope: agents.Scope{
			Vaults: []string{"fund/main"}, Actions: []string{"collateral.consume"}, Handlers: []string{"obligations.fund"},
			Limits:  []agents.Limit{{Denom: Denom, MaxPerOperation: cInt(perOp), MaxTotal: cInt(total)}},
			Expires: pledgeway.Deadline{UnixTime: c.Unix() + 1_000_000},
		},
	}
	for _, s := range suppliers {
		t.Scope.Beneficiaries = append(t.Scope.Beneficiaries, c.Actor(s).String())
	}
	return t
}

func cGrant(c *Chain, t agents.MandateTerms) string {
	c.t.Helper()
	return Must[agents.MsgGrantMandateResponse](c, &agents.MsgGrantMandate{Granter: c.Actor("funder").String(), Terms: t}).MandateId
}

func cDelegatedDoc(n *R1, mandate, nonce string) intents.IntentDoc {
	return bFundDoc(n, agents.NoncePrefix(mandate)+nonce, nil)
}

// cSubmit is the agent's signed instruction, relayed by the ERP.
func cSubmit(c *Chain, signer, mandate string, doc intents.IntentDoc) *agents.MsgSubmitDelegated {
	c.t.Helper()
	b, err := agents.DelegatedIntent{MandateId: mandate, Doc: doc}.SigningBytes()
	require.NoError(c.t, err)
	key := c.Actor(signer).Priv
	return &agents.MsgSubmitDelegated{Submitter: c.Actor("erp").String(), MandateId: mandate, Doc: doc, PublicKey: key.PubKey().Bytes(), Signature: mustSign(key, b)}
}

func cOpen(n *R1, mandate, nonce string) *R1 {
	n.t.Helper()
	n.Intent = Must[agents.MsgSubmitDelegatedResponse](n.Chain, cSubmit(n.Chain, "second", mandate, cDelegatedDoc(n, mandate, nonce))).IntentId
	return n
}

func cFillMsg(n *R1, fill string) *intents.MsgFill {
	return bFill(n.Chain, "stranger", n.Intent, fill, n.Terms.Advance.Int64())
}

func cUse(c *Chain, mandate string) (spent, reserved int64) {
	c.t.Helper()
	res, err := agents.NewQueryClient(c.QueryHelper).Remaining(c.Ctx, &agents.QueryRemainingRequest{Id: mandate})
	require.NoError(c.t, err)
	require.Len(c.t, res.Allowances, 1)
	return res.Allowances[0].Spent.Int64(), res.Allowances[0].Reserved.Int64()
}

// cScope puts every outflow of the vault under one rolling budget.
func cScope(c *Chain, capacity int64) risk.ScopeVersion {
	all := []risk.State{risk.State_STATE_NORMAL, risk.State_STATE_RESTRICTED, risk.State_STATE_EXIT_ONLY, risk.State_STATE_HALTED}
	pay := func(name string) risk.Action {
		return risk.Action{Name: name, Permitted: all[:1], Budgets: []string{"outflow"}}
	}
	return risk.ScopeVersion{
		Scope: cRisk, Handler: riskkeeper.NativeHandler("collateral", 1), EventVersion: risk.EventVersion,
		Actions: []risk.Action{pay("collateral.consume"), pay("collateral.withdraw"),
			{Name: risk.ActionReceive, Permitted: all}, {Name: risk.ActionRecord, Permitted: all}},
		Budgets: []risk.Budget{{Id: "outflow", Measure: Denom, Capacity: cInt(capacity), MaxPerOperation: cInt(0), MaxBoundaryBurst: cInt(capacity),
			Algorithm: risk.WindowAlgorithm_WINDOW_ALGORITHM_ROLLING, Unit: risk.WindowUnit_WINDOW_UNIT_BLOCKS, Window: 20, BucketWidth: 5,
			Refill: risk.RefillRule_REFILL_RULE_EXPIRY}},
		Recovery: risk.RecoveryRule{Guardian: c.Actor("guardian").String(), Requester: c.Actor("servicer").String(), Reconciler: c.Actor("buyer").String(),
			Authority: []string{c.Actor("recovery1").String(), c.Actor("recovery2").String(), c.Actor("recovery3").String()}, Threshold: 2, DelayBlocks: 5, ExpiryBlocks: 60},
	}
}

func cRegister(c *Chain, v risk.ScopeVersion) {
	c.t.Helper()
	funder := c.Actor("funder").String()
	_, err := cTwice(c, &risk.MsgRegisterScope{Owner: funder, NamespaceOwner: funder, Appointment: risk.Appointment_APPOINTMENT_NAMESPACE, Version: v})
	require.NoError(c.t, err)
}

// cTwice sends a message that names the funder as signer twice. Chain.Tx
// takes only messages with one signer.
func cTwice(c *Chain, msg sdk.Msg) ([]byte, error) {
	c.t.Helper()
	signers, _, err := c.EncodingConfig.Marshaler.GetMsgV1Signers(msg)
	require.NoError(c.t, err)
	for _, s := range signers {
		require.Equal(c.t, c.Actor("funder").Acc(), sdk.AccAddress(s))
	}
	ctx, write := c.Ctx.CacheContext()
	res, err := c.App.MsgServiceRouter().Handler(msg)(ctx, msg)
	if err != nil {
		return nil, err
	}
	write()
	return res.MsgResponses[0].Value, nil
}

func cUpdate(c *Chain, v risk.ScopeVersion) (res risk.MsgUpdateScopeVersionResponse, err error) {
	c.t.Helper()
	funder := c.Actor("funder").String()
	b, err := cTwice(c, &risk.MsgUpdateScopeVersion{Owner: funder, NamespaceOwner: funder, Version: v})
	if err == nil {
		require.NoError(c.t, res.Unmarshal(b))
	}
	return res, err
}

func cUpdated(c *Chain, v risk.ScopeVersion) risk.MsgUpdateScopeVersionResponse {
	c.t.Helper()
	res, err := cUpdate(c, v)
	require.NoError(c.t, err)
	return res
}

func cVersion(c *Chain) risk.ScopeVersion {
	c.t.Helper()
	res, err := risk.NewQueryClient(c.QueryHelper).Scope(c.Ctx, &risk.QueryScopeRequest{Scope: cRisk})
	require.NoError(c.t, err)
	v := res.Version
	v.Version++
	v.EffectiveHeight = 0
	return v
}

func cState(c *Chain) risk.State {
	c.t.Helper()
	res, err := risk.NewQueryClient(c.QueryHelper).EffectiveState(c.Ctx, &risk.QueryEffectiveStateRequest{Scope: cRisk})
	require.NoError(c.t, err)
	return res.State
}

func cTrip(c *Chain, target risk.State) *risk.MsgTrip {
	return &risk.MsgTrip{Signer: c.Actor("guardian").String(), Scope: cRisk, TargetState: target, Reason: "incident"}
}

// cRecovery reconciles, asks for a return to normal and has two members agree.
func cRecovery(c *Chain, note string) *risk.MsgFinalizeRecovery {
	c.t.Helper()
	books := pledgeway.Hash([]byte(note))
	c.OK(&risk.MsgReconcile{Reconciler: c.Actor("buyer").String(), Scope: cRisk, Commitment: books, SnapshotHeight: c.Height()})
	id := Must[risk.MsgRequestRecoveryResponse](c, &risk.MsgRequestRecovery{
		Requester: c.Actor("servicer").String(), Scope: cRisk, TargetState: risk.State_STATE_NORMAL, Snapshot: books, Reason: note,
	}).RecoveryId
	version := cVersion(c).Version - 1
	for _, who := range []string{"recovery1", "recovery2"} {
		c.OK(&risk.MsgApproveRecovery{Signer: c.Actor(who).String(), RecoveryId: id, TargetState: risk.State_STATE_NORMAL, ScopeVersion: version})
	}
	return &risk.MsgFinalizeRecovery{Signer: c.Actor("stranger").String(), RecoveryId: id}
}

func cWithdraw(c *Chain, op string, amount int64) *collateral.MsgWithdraw {
	return bWithdrawMsg(c, "funder", op, "fund/main", amount, "funder")
}

// cEach checks the same thing on a running chain and after an export.
func cEach(t *testing.T, setup func(t *testing.T) *R1, check func(t *testing.T, r *R1)) {
	for _, restart := range []bool{false, true} {
		name := "running"
		if restart {
			name = "restarted"
		}
		t.Run(name, func(t *testing.T) {
			r := setup(t)
			if restart {
				cRestart(r.Chain)
			}
			check(t, r)
		})
	}
}

func cIsHeld(err error) bool { return errors.Is(err, pledgeway.ErrHeld) }

// cSeeds adds as many seeds to a random run as C_SEEDS says.
func cSeeds(seeds ...int64) []int64 {
	more, _ := strconv.Atoi(os.Getenv("C_SEEDS"))
	for i := range more {
		seeds = append(seeds, int64(1_000+i))
	}
	return seeds
}
