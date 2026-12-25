package app_test

import (
	"math/rand"
	"testing"
	"time"

	"cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/app"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	riskkeeper "github.com/terra-money/core/v2/x/operationalrisk/keeper"
	risk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

const deskScope = "vault/" + deskVault

// send runs one signed transaction in a block of its own.
func (d *desk) send(signer string, msgs ...sdk.Msg) *abci.ExecTxResult {
	d.t.Helper()
	acc := d.Keepers.AccountKeeper.GetAccount(d.ctx(), d.addr(signer))
	txs := app.MakeEncodingConfig().TxConfig
	tx, err := simtestutil.GenSignedMockTx(rand.New(rand.NewSource(1)), txs, msgs, sdk.Coins{}, 2_000_000, d.chainID,
		[]uint64{acc.GetAccountNumber()}, []uint64{acc.GetSequence()}, d.keys[signer])
	require.NoError(d.t, err)
	body, err := txs.TxEncoder()(tx)
	require.NoError(d.t, err)
	d.now = d.now.Add(time.Second)
	res, err := d.FinalizeBlock(&abci.RequestFinalizeBlock{Height: d.LastBlockHeight() + 1, Time: d.now, Txs: [][]byte{body}, DecidedLastCommit: d.commit()})
	require.NoError(d.t, err)
	_, err = d.Commit()
	require.NoError(d.t, err)
	require.Len(d.t, res.TxResults, 1)
	return res.TxResults[0]
}

func deskScopeVersion(d *desk) risk.ScopeVersion {
	all := []risk.State{risk.State_STATE_NORMAL, risk.State_STATE_RESTRICTED, risk.State_STATE_EXIT_ONLY, risk.State_STATE_HALTED}
	pay := func(name string) risk.Action {
		return risk.Action{Name: name, Permitted: all[:1], Budgets: []string{"outflow"}}
	}
	return risk.ScopeVersion{
		Scope: deskScope, Handler: riskkeeper.NativeHandler(collateral.ModuleName, 1), EventVersion: risk.EventVersion,
		Actions: []risk.Action{pay(expected.ActionConsume), pay(expected.ActionWithdraw),
			{Name: risk.ActionReceive, Permitted: all}, {Name: risk.ActionRecord, Permitted: all}},
		Budgets: []risk.Budget{{Id: "outflow", Measure: dollar, Capacity: math.NewInt(150), MaxBoundaryBurst: math.NewInt(150),
			Algorithm: risk.WindowAlgorithm_WINDOW_ALGORITHM_ROLLING, Unit: risk.WindowUnit_WINDOW_UNIT_BLOCKS, Window: 20, BucketWidth: 5,
			Refill: risk.RefillRule_REFILL_RULE_EXPIRY}},
		Recovery: risk.RecoveryRule{Guardian: d.address("relay"), Requester: d.address("servicer"), Reconciler: d.address("buyer"),
			Authority: []string{d.address("supplier")}, Threshold: 1, DelayBlocks: 5, ExpiryBlocks: 50},
	}
}

func (d *desk) ownState() risk.State {
	d.t.Helper()
	r, err := riskkeeper.NewQueryServerImpl(d.Keepers.OperationalRiskKeeper).EffectiveState(d.ctx(), &risk.QueryEffectiveStateRequest{Scope: deskScope})
	require.NoError(d.t, err)
	return r.OwnState
}

// A trip in a committed transaction holds every payment of the vault, queued
// or direct, through failures and a restart, until two parties recover it.
func TestTrippedVaultPaysNothingUntilRecovered(t *testing.T) {
	d := newDesk(t, deskChain)
	d.open()
	d.next()
	res := d.send("funder", &risk.MsgRegisterScope{Owner: d.address("funder"), NamespaceOwner: d.address("funder"),
		Appointment: risk.Appointment_APPOINTMENT_NAMESPACE, Version: deskScopeVersion(d)})
	require.Zero(t, res.Code, res.Log)

	var run topics.MsgExecuteResponse
	d.do(d.queue("R1", d.approve("R1")), &run)
	require.Equal(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, run.Command.State, run.Command.Reason)
	require.EqualValues(t, 1_095, d.balance("supplier"))

	// Both routes out of the vault share what is left.
	second := d.queue("R2", d.approve("R2"))
	d.do(second, &run)
	require.Equal(t, topics.CommandState_COMMAND_STATE_PENDING, run.Command.State)
	require.Contains(t, run.Command.LastAttempt.Reason, "risk_capacity:outflow")
	withdraw := func(id string, amount int64) *collateral.MsgWithdraw {
		return &collateral.MsgWithdraw{Signer: d.address("funder"), OperationId: id, Vault: deskVault,
			Recipient: d.address("funder"), Amount: sdk.NewInt64Coin(dollar, amount)}
	}
	require.ErrorIs(t, d.try(withdraw("w1", 56), nil), pledgeway.ErrHeld)
	d.do(withdraw("w1", 55), nil)
	d.next()

	// A trip cannot be kept by a transaction that fails.
	trip := &risk.MsgTrip{Signer: d.address("relay"), Scope: deskScope, TargetState: risk.State_STATE_EXIT_ONLY, Reason: "INC-1"}
	tooMuch := banktypes.NewMsgSend(d.addr("relay"), d.addr("buyer"), sdk.NewCoins(sdk.NewInt64Coin(dollar, 1_000_000)))
	require.NotZero(t, d.send("relay", trip, tooMuch).Code)
	require.Equal(t, risk.State_STATE_NORMAL, d.ownState())
	supply := d.Keepers.BankKeeper.GetSupply(d.ctx(), dollar)
	res = d.send("relay", trip)
	require.Zero(t, res.Code, res.Log)
	require.Equal(t, risk.State_STATE_EXIT_ONLY, d.ownState())
	require.Equal(t, supply, d.Keepers.BankKeeper.GetSupply(d.ctx(), dollar))
	require.NotZero(t, d.send("funder", withdraw("w2", 1)).Code)
	require.Equal(t, risk.State_STATE_EXIT_ONLY, d.ownState())

	// Money still comes in.
	res = d.send("funder", &collateral.MsgDeposit{Depositor: d.address("funder"), OperationId: "more", Vault: deskVault, Amount: sdk.NewInt64Coin(dollar, 10)})
	require.Zero(t, res.Code, res.Log)
	for range 25 {
		d.next()
	}
	d.do(second, &run)
	require.Equal(t, topics.CommandState_COMMAND_STATE_PENDING, run.Command.State)
	require.Contains(t, run.Command.LastAttempt.Reason, "risk_tripped:guardian")
	d.next()

	exported, err := d.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(t, err)
	next := &desk{TerraApp: openDeskApp(t, deskChain), t: t, chainID: deskChain, now: d.now, keys: d.keys}
	_, err = next.InitChain(&abci.RequestInitChain{ChainId: deskChain, Time: d.now, InitialHeight: exported.Height,
		ConsensusParams: &exported.ConsensusParams, AppStateBytes: exported.AppState})
	require.NoError(t, err)
	next.block(exported.Height)
	d = next
	require.Equal(t, risk.State_STATE_EXIT_ONLY, d.ownState())
	require.ErrorIs(t, d.try(withdraw("w3", 1), nil), pledgeway.ErrHeld)

	books := pledgeway.Hash([]byte("books"))
	d.do(&risk.MsgReconcile{Reconciler: d.address("buyer"), Scope: deskScope, Commitment: books, SnapshotHeight: d.LastBlockHeight()}, nil)
	var asked risk.MsgRequestRecoveryResponse
	d.do(&risk.MsgRequestRecovery{Requester: d.address("servicer"), Scope: deskScope, TargetState: risk.State_STATE_NORMAL, Snapshot: books, Reason: "INC-1 closed"}, &asked)
	d.do(&risk.MsgApproveRecovery{Signer: d.address("supplier"), RecoveryId: asked.RecoveryId, TargetState: risk.State_STATE_NORMAL, ScopeVersion: 1}, nil)
	finalize := &risk.MsgFinalizeRecovery{Signer: d.address("buyer"), RecoveryId: asked.RecoveryId}
	require.ErrorIs(t, d.try(finalize, nil), pledgeway.ErrState)
	for range 6 {
		d.next()
	}
	d.do(finalize, nil)
	d.do(second, &run)
	require.Equal(t, topics.CommandState_COMMAND_STATE_SUCCEEDED, run.Command.State, run.Command.Reason)
	require.EqualValues(t, 1_190, d.balance("supplier"))
}

// Only the vault's owner can put a scope on it.
func TestVaultScopeNeedsTheVaultOwner(t *testing.T) {
	d := newDesk(t, deskChain)
	d.open()
	msg := &risk.MsgRegisterScope{Owner: d.address("buyer"), NamespaceOwner: d.address("funder"),
		Appointment: risk.Appointment_APPOINTMENT_NAMESPACE, Version: deskScopeVersion(d)}
	require.ErrorIs(t, d.try(msg, nil), pledgeway.ErrUnauthorized)
}
