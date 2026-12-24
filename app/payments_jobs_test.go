package app_test

import (
	"testing"
	"time"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/app/ante/blacklist"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	jobs "github.com/terra-money/core/v2/x/jobs/types"
	payments "github.com/terra-money/core/v2/x/payments/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policy "github.com/terra-money/core/v2/x/policy/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

const shopVault = "shop/vault"

func (d *desk) reserveFor(id, handler, beneficiary string, amount int64) {
	d.t.Helper()
	d.do(&collateral.MsgReserve{Signer: d.address("funder"), Id: id, Vault: shopVault, Amount: sdk.NewInt64Coin(dollar, amount), Beneficiary: beneficiary,
		Purpose: id, Handler: handler, Expires: pledgeway.Deadline{Height: 10_000}, AllowPartial: true}, nil)
}

// newShop is a chain whose funder pays a service and keepers from one vault.
func newShop(t *testing.T) *desk {
	d := newDesk(t, deskChain)
	funder := d.address("funder")
	d.do(&policy.MsgCreateNamespace{Owner: funder, Name: "shop"}, nil)
	d.do(&collateral.MsgCreateVault{Owner: funder, Id: shopVault, Handlers: []string{expected.HandlerSettle, expected.HandlerJobPay},
		Denoms: []string{dollar}, Backend: collateral.Backend_BACKEND_ESCROW}, nil)
	d.do(&collateral.MsgDeposit{Depositor: funder, OperationId: "deposit", Vault: shopVault, Amount: sdk.NewInt64Coin(dollar, 500)}, nil)
	d.do(&intents.MsgRegisterType{Publisher: funder, Name: "shop/exact", Version: 1, Schema: payments.IntentSchema,
		Handler: expected.HandlerSettle, FillRule: intents.FillRule_FILL_RULE_EXACT}, nil)
	d.reserveFor("shop/reports", expected.HandlerSettle, d.address("supplier"), 100)
	return d
}

// settle returns a payment of ten for a charge, authorized with a nonce.
func (d *desk) settle(relay, charge, nonce string) *payments.MsgSettlePayment {
	d.t.Helper()
	terms, err := (&payments.SettlePayload{Vault: shopVault, Reservation: "shop/reports", Charge: payments.Charge{
		ChainId: d.chainID, Scheme: payments.SchemeExact, Id: charge, Payee: d.address("supplier"), Denom: dollar, Amount: math.NewInt(10),
		ResourceHash: pledgeway.Hash([]byte("GET /report")), Expires: pledgeway.Deadline{UnixTime: d.now.Add(time.Hour).Unix()},
	}}).Marshal()
	require.NoError(d.t, err)
	doc := intents.IntentDoc{ChainId: d.chainID, Type: "shop/exact", TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte(payments.IntentSchema)),
		Principal: d.address("funder"), Nonce: nonce, Deadline: pledgeway.Deadline{UnixTime: d.now.Add(time.Hour).Unix()}, Denom: dollar, Quantity: math.NewInt(10), Payload: terms}
	body, _, err := doc.SigningBytes()
	require.NoError(d.t, err)
	signature, err := d.keys["funder"].Sign(body)
	require.NoError(d.t, err)
	return &payments.MsgSettlePayment{Submitter: d.address(relay), Doc: doc, PublicKey: d.keys["funder"].PubKey().Bytes(), Signature: signature}
}

// restarted is the chain that starts from an export of this one.
func (d *desk) restarted() *desk {
	d.t.Helper()
	d.next()
	exported, err := d.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(d.t, err)
	next := &desk{TerraApp: openDeskApp(d.t, d.chainID), t: d.t, chainID: d.chainID, now: d.now, keys: d.keys}
	_, err = next.InitChain(&abci.RequestInitChain{ChainId: d.chainID, Time: d.now, InitialHeight: exported.Height,
		ConsensusParams: &exported.ConsensusParams, AppStateBytes: exported.AppState})
	require.NoError(d.t, err)
	next.block(exported.Height)
	again, err := next.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(d.t, err)
	for module, want := range pledgewayState(d.t, exported.AppState) {
		require.JSONEq(d.t, string(want), string(pledgewayState(d.t, again.AppState)[module]), module)
	}
	return next
}

// PA1 and PA2 on the whole application: one charge, two relayers, a fresh
// authorization and a restart, one transfer.
func TestPaymentOnce(t *testing.T) {
	d := newShop(t)
	first := d.settle("relay", "c1", "n1")
	var one, two payments.MsgSettlePaymentResponse
	d.do(first, &one)
	require.False(t, one.Existing)
	require.EqualValues(t, 1_010, d.balance("supplier"))
	d = d.restarted()
	for _, retry := range []*payments.MsgSettlePayment{first, d.settle("servicer", "c1", "n1"), d.settle("servicer", "c1", "n2")} {
		d.do(retry, &two)
		require.True(t, two.Existing)
		require.Equal(t, one.Payment.Effect, two.Payment.Effect)
	}
	require.Error(t, d.try(d.settle("relay", "c2", "n1"), nil), "the nonce was used")
	require.EqualValues(t, 1_010, d.balance("supplier"))
}

// The payer signs off chain, so the ante handler never sees the payer.
func TestPaymentRestrictions(t *testing.T) {
	d := newShop(t)
	blacklist.Blacklist[d.address("funder")] = true
	t.Cleanup(func() { delete(blacklist.Blacklist, d.address("funder")) })
	require.ErrorIs(t, d.try(d.settle("relay", "c1", "n1"), nil), pledgeway.ErrUnauthorized)
	require.EqualValues(t, 1_000, d.balance("supplier"))
	delete(blacklist.Blacklist, d.address("funder"))
	d.do(d.settle("relay", "c1", "n1"), nil)
}

// EP1 to EP3 on the whole application, with the last run queued in a topic.
func TestFundedJobs(t *testing.T) {
	d := newShop(t)
	funder, relay := d.address("funder"), d.address("relay")
	module := d.Keepers.AccountKeeper.GetModuleAccount(d.ctx(), jobs.ModuleName)
	require.Empty(t, module.GetPermissions())
	require.False(t, d.Keepers.BankKeeper.BlockedAddr(module.GetAddress()))
	d.reserveFor("shop/keepers", expected.HandlerJobPay, module.GetAddress().String(), 20)
	d.reserveFor("shop/rewards", expected.HandlerJobPay, module.GetAddress().String(), 200)
	start := d.LastBlockHeight() + 3
	d.do(&jobs.MsgCreateClock{Owner: funder, Id: "shop/clock", Unit: jobs.Unit_UNIT_HEIGHT, Start: start, Length: 10, CutoffAfter: 2}, nil)
	d.do(&jobs.MsgCreateLedger{Owner: funder, Id: "shop/power", Clock: "shop/clock"}, nil)
	weigh := func(buyer, servicer int64) {
		d.do(&jobs.MsgSetWeights{Owner: funder, Ledger: "shop/power", Weights: []jobs.MemberWeight{
			{Member: d.address("buyer"), Weight: math.NewInt(buyer)}, {Member: d.address("servicer"), Weight: math.NewInt(servicer)}}}, nil)
	}
	weigh(3, 1)
	plan, err := (&jobs.SharePlan{Ledger: "shop/power", Reservation: "shop/rewards", Amount: math.NewInt(100), ClaimFor: 50}).Marshal()
	require.NoError(t, err)
	d.do(&jobs.MsgCreateJob{Owner: funder, Id: "shop/share", RewardReservation: "shop/keepers", Terms: jobs.Terms{
		Clock: "shop/clock", Handler: expected.HandlerShare, Payload: plan, OpenAfter: 3, CloseAfter: 10, MissedRule: jobs.MissedRule_MISSED_RULE_FALLBACK,
		MaxEpochs: 3, MaxWork: 5, MaxGas: 2_000_000, Reward: math.NewInt(5)}}, nil)
	for d.LastBlockHeight()+1 < start+2 {
		d.next()
	}
	weigh(1, 100)
	d.next()
	run := &jobs.MsgRunJob{Keeper: relay, Job: "shop/share", Epoch: 1}
	d.do(run, nil)
	d = d.restarted()
	var res jobs.MsgRunJobResponse
	d.do(run, &res)
	require.True(t, res.Existing)
	require.EqualValues(t, 1_005, d.balance("relay"))
	for range 2 {
		d.do(&jobs.MsgClaimShare{Member: d.address("buyer"), Job: "shop/share", Epoch: 1}, nil)
	}
	require.EqualValues(t, 1_075, d.balance("buyer"))

	// Nobody runs the second epoch. A queued command runs the third.
	d.do(&topics.MsgCreateTopic{Owner: funder, Topic: topics.Topic{Id: "shop/jobs", Visibility: topics.Visibility_VISIBILITY_PUBLIC,
		Publishers: []string{relay}, Executors: []string{relay}, Handlers: []string{expected.HandlerJobRun}}}, nil)
	for d.LastBlockHeight()+1 < start+24 {
		d.next()
	}
	body, err := (&jobs.RunCommand{Job: "shop/share", Epoch: 3}).Marshal()
	require.NoError(t, err)
	d.do(&topics.MsgEnqueue{Publisher: relay, Topic: "shop/jobs", CommandId: "third", Handler: expected.HandlerJobRun, HandlerVersion: 1, Body: body}, nil)
	for range 2 {
		var done topics.MsgExecuteResponse
		d.do(&topics.MsgExecute{Executor: relay, Topic: "shop/jobs", CommandId: "third"}, &done)
		require.Equal(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, done.Command.State, done.Command.Reason)
	}
	require.EqualValues(t, 1_010, d.balance("relay"))
	second, err := d.Keepers.JobsKeeper.Executions.Get(d.ctx(), collections.Join("shop/share", uint64(2)))
	require.NoError(t, err)
	require.Equal(t, jobs.ExecutionState_EXECUTION_STATE_MISSED, second.State)
	require.True(t, d.Keepers.BankKeeper.GetAllBalances(d.ctx(), module.GetAddress()).IsZero())
	d.restarted()
}
