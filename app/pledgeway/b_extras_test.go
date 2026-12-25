package pledgeway_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	obligations "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

const (
	bConsume  = "collateral.consume"
	bWithdraw = "collateral.withdraw"
	bReserve  = "collateral.reserve"
	bEscrow   = "escrow"
	bPool     = "community pool"
)

var bMoneyModules = []string{"policy", "intents", "collateral", "obligations"}

// bMoney is every holder's balance of both fixture assets, the supply, and what
// the community pool's ledger holds of Denom.
type bMoney struct {
	pooled  int64
	holders map[string]int64 // "address denom"
	supply  map[string]int64
}

func bAddress(c *Chain, who string) string {
	switch who {
	case bEscrow:
		return c.Escrow().String()
	case bPool:
		return obligations.CommunityPoolAddress().String()
	}
	return c.Actor(who).String()
}

func bHolderKey(c *Chain, who, denom string) string { return bAddress(c, who) + " " + denom }

// bPooled is what the community pool's ledger holds of Denom.
func bPooled(c *Chain) int64 {
	c.t.Helper()
	p, err := c.App.Keepers.DistrKeeper.FeePool.Get(c.Ctx)
	require.NoError(c.t, err)
	return p.CommunityPool.AmountOf(Denom).TruncateInt64()
}

// bSnap reads the balance of every account that holds a fixture asset, so
// that money sent somewhere unexpected is seen too.
func bSnap(c *Chain) bMoney {
	c.t.Helper()
	bank := banktypes.NewQueryClient(c.QueryHelper)
	m := bMoney{bPooled(c), map[string]int64{}, map[string]int64{}}
	for _, denom := range []string{Denom, Denom2} {
		owners, err := bank.DenomOwners(c.Ctx, &banktypes.QueryDenomOwnersRequest{Denom: denom, Pagination: &query.PageRequest{Limit: 10_000}})
		require.NoError(c.t, err)
		var total int64
		for _, o := range owners.DenomOwners {
			m.holders[o.Address+" "+denom] = o.Balance.Amount.Int64()
			total += o.Balance.Amount.Int64()
		}
		supply, err := bank.SupplyOf(c.Ctx, &banktypes.QuerySupplyOfRequest{Denom: denom})
		require.NoError(c.t, err)
		m.supply[denom] = supply.Amount.Amount.Int64()
		require.Equal(c.t, m.supply[denom], total, "balances of %s do not add up to its supply", denom)
	}
	return m
}

// bMoved checks that exactly these amounts of Denom moved since before, and
// that no other account's balance and no supply changed.
func bMoved(c *Chain, before bMoney, deltas map[string]int64) {
	c.t.Helper()
	want := map[string]int64{}
	for k, v := range before.holders {
		want[k] = v
	}
	for who, d := range deltas {
		k := bHolderKey(c, who, Denom)
		if want[k] += d; want[k] == 0 {
			delete(want, k)
		}
	}
	now := bSnap(c)
	require.Equal(c.t, want, now.holders, "balances")
	require.Equal(c.t, before.supply, now.supply, "total supply")
	require.Equal(c.t, before.pooled+deltas[bPool], now.pooled, "the community pool's ledger")
}

func bUnmoved(c *Chain, before bMoney) { c.t.Helper(); bMoved(c, before, nil) }

// bRefused sends a message that must be refused and must leave every module
// and every balance as it was.
func bRefused(c *Chain, msg sdk.Msg, want error, why ...any) {
	c.t.Helper()
	money, state := bSnap(c), c.State(pledgewayModules...)
	c.Fails(msg, want, why...)
	bUnmoved(c, money)
	require.Equal(c.t, state, c.State(pledgewayModules...), why...)
}

// bSolvent checks that the escrow holds what the ledgers say, and that what
// is reserved is what the active reservations still need.
func bSolvent(c *Chain, vaults ...string) {
	c.t.Helper()
	var credited int64
	for _, v := range vaults {
		res, err := c.Collateral().Vault(c.Ctx, &collateral.QueryVaultRequest{Id: v})
		require.NoError(c.t, err)
		var reserved int64
		for _, r := range bReservations(c, v) {
			require.False(c.t, r.Remaining.IsNegative())
			if r.State == collateral.ReservationState_RESERVATION_STATE_ACTIVE && r.Denom == Denom {
				reserved += r.Remaining.Int64()
			}
		}
		var ledgerReserved int64
		for _, l := range res.Ledgers {
			if l.Denom != Denom {
				continue
			}
			credited += l.Credited.Int64()
			ledgerReserved = l.Reserved.Int64()
			require.False(c.t, l.Credited.LT(l.Reserved), "%s reserves more than it has", v)
			require.False(c.t, l.Reserved.IsNegative())
		}
		require.Equal(c.t, ledgerReserved, reserved, "%s: reserved against active reservations", v)
	}
	un, err := c.Collateral().Unmatched(c.Ctx, &collateral.QueryUnmatchedRequest{Denom: Denom})
	require.NoError(c.t, err)
	require.Equal(c.t, c.Balance(c.Escrow(), Denom), credited+un.Unmatched.Int64(), "escrow against the ledgers")
}

func bReservations(c *Chain, vault string) []collateral.Reservation {
	c.t.Helper()
	var out []collateral.Reservation
	var key []byte
	for {
		res, err := c.Collateral().Reservations(c.Ctx, &collateral.QueryReservationsRequest{Vault: vault, Pagination: &query.PageRequest{Key: key}})
		require.NoError(c.t, err)
		out = append(out, res.Reservations...)
		if res.Pagination == nil || len(res.Pagination.NextKey) == 0 {
			return out
		}
		key = res.Pagination.NextKey
	}
}

func bLedger(c *Chain, vault string) [3]int64 {
	c.t.Helper()
	res, err := c.Collateral().Available(c.Ctx, &collateral.QueryAvailableRequest{Vault: vault, Denom: Denom})
	require.NoError(c.t, err)
	return [3]int64{res.Available.Int64(), res.Credited.Int64(), res.Reserved.Int64()}
}

func bBudget(c *Chain, scope string) int64 {
	c.t.Helper()
	res, err := c.Policies().Budget(c.Ctx, &policy.QueryBudgetRequest{Scope: scope, Denom: Denom})
	require.NoError(c.t, err)
	return res.Budget.Available.Int64()
}

func bCap(capacity, refill int64) []policy.Budget {
	return []policy.Budget{{Denom: Denom, Capacity: sdkmath.NewInt(capacity), RefillPerBlock: sdkmath.NewInt(refill)}}
}

func bGrant(c *Chain, who string, max int64, actions ...string) policy.Grant {
	return policy.Grant{Principal: c.Actor(who).String(), Actions: actions, Denom: Denom, MaxAmount: sdkmath.NewInt(max)}
}

// bVault opens another vault of the funder with its own rules and money.
func bVault(r *R1, name string, deposit int64, edit func(*policy.Rules)) string {
	r.t.Helper()
	id, funder := r.VaultNS+"/"+name, r.Actor("funder").String()
	r.OK(&collateral.MsgCreateVault{
		Owner: funder, Id: id, Handlers: []string{"obligations.fund", "collateral.guarantee"},
		Denoms: []string{Denom}, Backend: collateral.Backend_BACKEND_ESCROW,
	})
	rules := r.VaultRules()
	rules.Scope = id
	if edit != nil {
		edit(&rules)
	}
	r.OK(&policy.MsgSetRules{Signer: funder, Rules: rules})
	if deposit > 0 {
		r.OK(bDepositMsg(r.Chain, "funder", "dep-"+name, id, deposit))
	}
	return id
}

func bDepositMsg(c *Chain, who, op, vault string, amount int64) *collateral.MsgDeposit {
	return &collateral.MsgDeposit{Depositor: c.Actor(who).String(), OperationId: op, Vault: vault, Amount: sdk.NewInt64Coin(Denom, amount)}
}

func bWithdrawMsg(c *Chain, who, op, vault string, amount int64, to string) *collateral.MsgWithdraw {
	return &collateral.MsgWithdraw{Signer: c.Actor(who).String(), OperationId: op, Vault: vault, Amount: sdk.NewInt64Coin(Denom, amount), Recipient: c.Actor(to).String()}
}

func bReserveMsg(r *R1, id string, amount int64) *collateral.MsgReserve {
	return &collateral.MsgReserve{
		Signer: r.Actor("funder").String(), Id: id, Vault: r.Vault, Amount: sdk.NewInt64Coin(Denom, amount),
		Beneficiary: r.Terms.Supplier, Purpose: r.Obligation, Handler: "obligations.fund", Expires: r.In(10_000),
	}
}

// bRules reads a scope's current rules, to be edited and set again.
func bRules(c *Chain, scope string) policy.Rules {
	c.t.Helper()
	res, err := c.Policies().Rules(c.Ctx, &policy.QueryRulesRequest{Scope: scope})
	require.NoError(c.t, err)
	return res.Rules
}

func bTighten(c *Chain, scope string, edit func(*policy.Rules)) *policy.MsgSetRules {
	c.t.Helper()
	rules := bRules(c, scope)
	edit(&rules)
	return &policy.MsgSetRules{Signer: rules.Admin, Rules: rules}
}

// bRelax takes a relaxation all the way: request, two of three recovery
// members, the delay, and the approval that applies it.
func bRelax(c *Chain, scope string, relax policy.Relaxation) {
	c.t.Helper()
	res := Must[policy.MsgRequestRelaxationResponse](c, &policy.MsgRequestRelaxation{Signer: c.Actor("funder").String(), Scope: scope, Relaxation: relax})
	for _, who := range []string{"recovery1", "recovery2"} {
		ok := Must[policy.MsgApproveRelaxationResponse](c, &policy.MsgApproveRelaxation{Signer: c.Actor(who).String(), ChangeId: res.ChangeId})
		require.False(c.t, ok.Applied, "applied before the delay")
	}
	c.ToHeight(res.EligibleHeight)
	ok := Must[policy.MsgApproveRelaxationResponse](c, &policy.MsgApproveRelaxation{Signer: c.Actor("recovery1").String(), ChangeId: res.ChangeId})
	require.True(c.t, ok.Applied)
}

func bPause(c *Chain, who, scope, action string) *policy.MsgPause {
	return &policy.MsgPause{Signer: c.Actor(who).String(), Scope: scope, Action: action, Reason: "suspected theft"}
}

func bBlock(c *Chain, who, scope, wallet string, d policy.Direction) *policy.MsgBlockWallet {
	return &policy.MsgBlockWallet{Signer: c.Actor(who).String(), Scope: scope, Address: c.Actor(wallet).String(), Direction: d, Reason: "listed"}
}

func bAddBeneficiary(c *Chain, scope, who string) int64 {
	c.t.Helper()
	return Must[policy.MsgAddBeneficiaryResponse](c, &policy.MsgAddBeneficiary{Signer: c.Actor("funder").String(), Scope: scope, Address: c.Actor(who).String()}).EligibleHeight
}

// bInvoice opens another obligation, approved by the buyer. The result works
// with every b function; nothing is reserved yet.
func bInvoice(r *R1, name, supplier string, face, advance int64, edit func(*obligations.Terms)) *R1 {
	r.t.Helper()
	n := *r
	n.Obligation, n.Reservation, n.Intent = r.NS+"/"+name, r.VaultNS+"/"+name, ""
	n.Terms.Supplier, n.Terms.Face, n.Terms.Advance = r.Actor(supplier).String(), sdkmath.NewInt(face), sdkmath.NewInt(advance)
	n.Terms.TermsHash = sum([]byte("agreement " + name))
	if edit != nil {
		edit(&n.Terms)
	}
	n.Commitment = n.Open(n.Obligation, n.Terms)
	n.Approval = n.Approve(n.Obligation, n.Terms, n.Commitment, "approval-"+name)
	return &n
}

// bFunded is bInvoice with the advance deposited, reserved and paid.
func bFunded(r *R1, name, supplier string, face, advance int64, edit func(*obligations.Terms)) *R1 {
	r.t.Helper()
	n := bInvoice(r, name, supplier, face, advance, edit)
	n.OK(bDepositMsg(n.Chain, "funder", "dep-"+name, n.Vault, advance))
	n.OK(bReserveMsg(n, n.Reservation, advance))
	bSubmit(n, "fund-"+name)
	bEnqueue(n, "pay-"+name, "fill-"+name)
	cmd := n.Execute("pay-" + name)
	require.Equal(n.t, topics.CommandState_COMMAND_STATE_SUCCEEDED, cmd.State, "%v", cmd)
	return n
}

func bPayload(r *R1) obligations.FundPayload {
	return obligations.FundPayload{
		Obligation: r.Obligation, Vault: r.Vault, Reservation: r.Reservation, Supplier: r.Terms.Supplier,
		Denom: r.Terms.SettlementDenom, Amount: r.Terms.Advance, Approval: r.Approval,
	}
}

func bFundDoc(r *R1, nonce string, edit func(*intents.IntentDoc, *obligations.FundPayload)) intents.IntentDoc {
	doc, p := r.FundDoc(nonce), bPayload(r)
	doc.Quantity = r.Terms.Advance
	if edit != nil {
		edit(&doc, &p)
	}
	doc.Payload = FundPayload(p)
	return doc
}

func bSubmit(r *R1, nonce string) string {
	r.t.Helper()
	r.Intent = Must[intents.MsgSubmitIntentResponse](r.Chain, SignedIntent(r.Actor("erp"), r.Actor("funder"), bFundDoc(r, nonce, nil))).IntentId
	return r.Intent
}

func bEnqueueMsg(r *R1, command, fill, intent string) *topics.MsgEnqueue {
	m := r.FillCommand(command, fill)
	m.Body = FillBody(intent, fill, r.Terms.Advance.Int64())
	return m
}

func bEnqueue(r *R1, command, fill string) {
	r.t.Helper()
	r.OK(bEnqueueMsg(r, command, fill, r.Intent))
}

func bCancelIntent(r *R1) *intents.MsgCancelIntent {
	return &intents.MsgCancelIntent{Principal: r.Actor("funder").String(), IntentId: r.Intent}
}

func bReleaseMsg(r *R1) *collateral.MsgRelease {
	return &collateral.MsgRelease{Owner: r.Actor("funder").String(), Reservation: r.Reservation}
}

// bPending runs a command that must not pay and must stay queued. It returns
// the recorded reason.
func bPending(r *R1, command string) string {
	r.t.Helper()
	money, state := bSnap(r.Chain), r.State(bMoneyModules...)
	cmd := r.Execute(command)
	require.Equal(r.t, topics.CommandState_COMMAND_STATE_PENDING, cmd.State, "%v", cmd)
	require.NotNil(r.t, cmd.LastAttempt)
	require.NotEmpty(r.t, cmd.LastAttempt.Reason)
	require.Empty(r.t, cmd.Effects)
	bUnmoved(r.Chain, money)
	require.Equal(r.t, state, r.State(bMoneyModules...), "a failed attempt changed something")
	return cmd.LastAttempt.Reason
}

// bRejected runs a command that can never pay.
func bRejected(r *R1, command string) string {
	r.t.Helper()
	money, state := bSnap(r.Chain), r.State(bMoneyModules...)
	cmd := r.Execute(command)
	require.Equal(r.t, topics.CommandState_COMMAND_STATE_REJECTED, cmd.State, "%v", cmd)
	require.NotEmpty(r.t, cmd.Reason)
	bUnmoved(r.Chain, money)
	require.Equal(r.t, state, r.State(bMoneyModules...), "a rejection changed something")
	return cmd.Reason
}

func bPaid(r *R1, command string) topics.Command {
	r.t.Helper()
	cmd := r.Execute(command)
	require.Equal(r.t, topics.CommandState_COMMAND_STATE_SUCCEEDED, cmd.State, "%s %v", cmd.Reason, cmd.LastAttempt)
	return cmd
}

func bAlloc(obligation string, amount int64) obligations.Allocation {
	return obligations.Allocation{Obligation: obligation, Amount: sdkmath.NewInt(amount), SettlementAmount: sdkmath.ZeroInt()}
}

func bTierAlloc(obligation string, tier uint32, amount int64) obligations.Allocation {
	a := bAlloc(obligation, amount)
	a.Tier = tier
	return a
}

// bReceipt attests that money cleared at the bank, about no one invoice.
func bReceipt(r *R1, source string, amount int64) string {
	r.t.Helper()
	return r.Attest(r.ReceiptStatement(source, amount), r.ServicerKey)
}

func bCollect(r *R1, op, receipt string, allocs ...obligations.Allocation) int64 {
	r.t.Helper()
	return Must[obligations.MsgRecordCollectionResponse](r.Chain, r.CollectMsg(op, receipt, allocs...)).Unallocated.Int64()
}

func bTransferMsg(c *Chain, from, op, to string, amount int64) *obligations.MsgTransfer {
	return &obligations.MsgTransfer{Payer: c.Actor(from).String(), OperationId: op, Beneficiary: bAddress(c, to), Amount: sdk.NewInt64Coin(Denom, amount)}
}

func bTransfer(c *Chain, op, to string, amount int64) string {
	c.t.Helper()
	return Must[obligations.MsgTransferResponse](c, bTransferMsg(c, "servicer", op, to, amount)).TransferId
}

func bRemitMsg(c *Chain, op, transfer string, allocs ...obligations.Allocation) *obligations.MsgRecordRemittance {
	return &obligations.MsgRecordRemittance{Servicer: c.Actor("servicer").String(), OperationId: op, TransferId: transfer, Allocations: allocs}
}

func bRemit(c *Chain, op, transfer string, allocs ...obligations.Allocation) *obligations.MsgRecordRemittanceResponse {
	c.t.Helper()
	return Must[obligations.MsgRecordRemittanceResponse](c, bRemitMsg(c, op, transfer, allocs...))
}

func bUse(c *Chain, source string) obligations.QueryUnallocatedResponse {
	c.t.Helper()
	res, err := c.Obligations().Unallocated(c.Ctx, &obligations.QueryUnallocatedRequest{Source: source})
	require.NoError(c.t, err)
	return *res
}

// bTiers reads what each tier is owed and has been paid.
func bTiers(c *Chain, obligation string) (due, paid []int64) {
	c.t.Helper()
	res, err := c.Obligations().Obligation(c.Ctx, &obligations.QueryObligationRequest{Id: obligation})
	require.NoError(c.t, err)
	for _, b := range res.Tiers {
		due, paid = append(due, b.Due.Int64()), append(paid, b.Paid.Int64())
	}
	return due, paid
}

func bJournal(c *Chain, obligation string) []obligations.JournalEntry {
	c.t.Helper()
	var out []obligations.JournalEntry
	var key []byte
	for {
		res, err := c.Obligations().Journal(c.Ctx, &obligations.QueryJournalRequest{Obligation: obligation, Pagination: &query.PageRequest{Key: key}})
		require.NoError(c.t, err)
		out = append(out, res.Entries...)
		if res.Pagination == nil || len(res.Pagination.NextKey) == 0 {
			break
		}
		key = res.Pagination.NextKey
	}
	for i, e := range out {
		require.EqualValues(c.t, out[0].Sequence+uint64(i), e.Sequence, "a hole in the journal")
	}
	return out
}

func bCount(entries []obligations.JournalEntry, kind obligations.EntryKind) (n int, total int64) {
	for _, e := range entries {
		if e.Kind == kind {
			n++
			if !e.Amount.IsNil() {
				total += e.Amount.Int64()
			}
		}
	}
	return n, total
}

func bExceptions(c *Chain, obligation string) (all []obligations.Exception, open int) {
	c.t.Helper()
	res, err := c.Obligations().Exceptions(c.Ctx, &obligations.QueryExceptionsRequest{Obligation: obligation})
	require.NoError(c.t, err)
	for _, e := range res.Exceptions {
		if e.State == obligations.ExceptionState_EXCEPTION_STATE_OPEN {
			open++
		}
	}
	require.EqualValues(c.t, open, bOb(c, obligation).OpenExceptions)
	return res.Exceptions, open
}

func bOb(c *Chain, id string) obligations.Obligation {
	c.t.Helper()
	res, err := c.Obligations().Obligation(c.Ctx, &obligations.QueryObligationRequest{Id: id})
	require.NoError(c.t, err)
	return res.Obligation
}

func bTotals(c *Chain, id string) [3]int64 {
	c.t.Helper()
	o := bOb(c, id)
	return [3]int64{o.Cleared.Int64(), o.Collected.Int64(), o.Remitted.Int64()}
}

func bRevoke(c *Chain, who, id string) *attestation.MsgRevoke {
	return &attestation.MsgRevoke{Signer: c.Actor(who).String(), AttestationId: id, Reason: "withdrawn"}
}

func bResolve(c *Chain, who, op string, id uint64, reverse bool) *obligations.MsgResolve {
	return &obligations.MsgResolve{Resolver: c.Actor(who).String(), OperationId: op, ExceptionId: id, Resolution: "checked with the bank", ReverseCollection: reverse}
}

func bAdjust(c *Chain, who, op, obligation, kind string, amount int64) *obligations.MsgAdjust {
	return &obligations.MsgAdjust{Resolver: c.Actor(who).String(), OperationId: op, Obligation: obligation, Amount: sdkmath.NewInt(amount), Kind: kind, Reason: "agreed"}
}

func bClose(c *Chain, who, obligation string) *obligations.MsgClose {
	return &obligations.MsgClose{Signer: c.Actor(who).String(), Obligation: obligation}
}

// bGuarantee is a second namespace with its own vault, type and guarantee.
type bGuarantee struct {
	*Chain
	Vault, Reservation, Type string
}

const bGuaranteeSchema = `syntax = "proto3"; message GuaranteePayload { string reservation = 1; string claim_id = 2; string beneficiary = 3; }`

// bNewGuarantee funds 25,000 and reserves 20,000 of it for the claimant.
func bNewGuarantee(c *Chain, expires pledgeway.Deadline, partial bool) *bGuarantee {
	c.t.Helper()
	g := &bGuarantee{c, "guard/pool", "guard/G1", "guard/claim"}
	owner := c.Actor("guarantor").String()
	c.OK(&policy.MsgCreateNamespace{Owner: owner, Name: "guard"})
	c.OK(&collateral.MsgCreateVault{Owner: owner, Id: g.Vault, Handlers: []string{"collateral.guarantee"}, Denoms: []string{Denom}, Backend: collateral.Backend_BACKEND_ESCROW})
	c.OK(&intents.MsgRegisterType{Publisher: owner, Name: g.Type, Version: 1, Schema: bGuaranteeSchema, Handler: "collateral.guarantee", FillRule: intents.FillRule_FILL_RULE_EXACT})
	c.OK(bDepositMsg(c, "guarantor", "dep-guard", g.Vault, 25_000))
	c.OK(&collateral.MsgReserve{
		Signer: owner, Id: g.Reservation, Vault: g.Vault, Amount: sdk.NewInt64Coin(Denom, 20_000), Beneficiary: c.Actor("claimant").String(),
		Purpose: "guard/G1", Handler: "collateral.guarantee", Expires: expires, AllowPartial: partial,
	})
	return g
}

func (g *bGuarantee) With(c *Chain) *bGuarantee { n := *g; n.Chain = c; return &n }

func (g *bGuarantee) Claim(who, id string, amount int64) *collateral.MsgOpenClaim {
	return &collateral.MsgOpenClaim{Beneficiary: g.Actor(who).String(), Reservation: g.Reservation, ClaimId: id, Amount: sdkmath.NewInt(amount)}
}

// Pay has the guarantor sign the payment of a claim. It returns the intent.
func (g *bGuarantee) Pay(claim, to, nonce string, amount int64) (string, error) {
	g.t.Helper()
	doc := intents.IntentDoc{
		ChainId: ChainID, Type: g.Type, TypeVersion: 1, SchemaHash: sum([]byte(bGuaranteeSchema)), Principal: g.Actor("guarantor").String(),
		Nonce: nonce, Deadline: g.In(1_000), Denom: Denom, Quantity: sdkmath.NewInt(amount),
		Payload: GuaranteePayload(collateral.GuaranteePayload{Reservation: g.Reservation, ClaimId: claim, Beneficiary: g.Actor(to).String()}),
	}
	res, err := Try[intents.MsgSubmitIntentResponse](g.Chain, SignedIntent(g.Actor("worker"), g.Actor("guarantor"), doc))
	if err != nil {
		return "", err
	}
	return res.IntentId, nil
}

func bFill(c *Chain, who, intent, fill string, amount int64) *intents.MsgFill {
	return &intents.MsgFill{Executor: c.Actor(who).String(), IntentId: intent, FillId: fill, Quantity: sdkmath.NewInt(amount)}
}

func bClaims(c *Chain, reservation string) map[string]collateral.ClaimState {
	c.t.Helper()
	res, err := c.Collateral().Reservation(c.Ctx, &collateral.QueryReservationRequest{Id: reservation})
	require.NoError(c.t, err)
	out := map[string]collateral.ClaimState{}
	for _, cl := range res.Claims {
		out[cl.ClaimId] = cl.State
	}
	return out
}

// bEach runs the same check on a chain that keeps running and on one that
// was exported and imported into a fresh application just before.
func bEach(t *testing.T, setup func(t *testing.T) *R1, check func(t *testing.T, r *R1)) {
	t.Helper()
	for _, fresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("imported=%v", fresh), func(t *testing.T) {
			r := setup(t)
			if fresh {
				r.Restart()
			}
			check(t, r)
		})
	}
}

func compactJSON(out *bytes.Buffer, in []byte) error { return json.Compact(out, in) }
