package keeper_test

import (
	"fmt"
	"math"
	"testing"

	sdkmath "cosmossdk.io/math"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/jobs/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

const (
	succeeded = types.ExecutionState_EXECUTION_STATE_SUCCEEDED
	missed    = types.ExecutionState_EXECUTION_STATE_MISSED
	running   = types.ExecutionState_EXECUTION_STATE_RUNNING
)

func (f *fixture) snapshot(epoch uint64, member string) *types.QueryWeightsResponse {
	f.Helper()
	res, err := f.query.Weights(f.ctx, &types.QueryWeightsRequest{Ledger: ledger, Epoch: epoch, Member: member})
	require.NoError(f, err)
	return res
}

// EP1: power reassigned one block before the cutoff counts for the epoch, and
// one block later it does not. The vote is cast once, and rewards are claimed
// by the same snapshot after a restart.
func TestSnapshotAtCutoff(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.create("dao/vote", f.terms(expected.HandlerVote, nil)))
	require.NoError(t, f.create("dao/share", f.terms(expected.HandlerShare, func(t *types.Terms) { t.Reward = sdkmath.ZeroInt() })))
	require.EqualValues(t, 1, f.weigh(alice, 300, bob, 100).CountsFrom)

	// The cutoff of epoch 1 is height 120.
	f.at(119)
	require.False(t, f.snapshot(1, alice).Final)
	res := f.weigh(alice, 100, bob, 300)
	require.EqualValues(t, 1, res.CountsFrom)
	require.EqualValues(t, 400, res.Total.Int64())
	f.at(120)
	res = f.weigh(alice, 1_000, bob, 0)
	require.EqualValues(t, 2, res.CountsFrom)

	for epoch, want := range map[uint64][2]int64{1: {100, 300}, 2: {1_000, 0}} {
		a, b := f.snapshot(epoch, alice), f.snapshot(epoch, bob)
		require.Equal(t, want, [2]int64{a.Weights[0].Weight.Int64(), b.Weights[0].Weight.Int64()}, epoch)
		require.Equal(t, epoch == 1, a.Final)
	}
	a := f.snapshot(1, alice)
	require.EqualValues(t, 120, a.Cutoff)
	require.EqualValues(t, 119, a.Weights[0].Position)

	f.at(130)
	f.runs(keeper1, "dao/vote", 1)
	f.runs(keeper1, "dao/share", 1)
	vote := func(f *fixture) types.Vote {
		v, err := f.query.Vote(f.ctx, &types.QueryVoteRequest{Job: "dao/vote", Epoch: 1})
		require.NoError(t, err)
		return v.Vote
	}
	require.Equal(t, types.Vote{Job: "dao/vote", Epoch: 1, Choice: "yes", Weight: sdkmath.NewInt(400), Height: 130}, vote(f))

	f = f.restart()
	before := f.dump()
	require.True(t, f.runs(keeper2, "dao/vote", 1).Existing)
	require.Equal(t, before, f.dump(), "a retry changed the vote")

	claim := func(who string) (*types.MsgClaimShareResponse, error) {
		return f.msg.ClaimShare(f.ctx, &types.MsgClaimShare{Member: who, Job: "dao/share", Epoch: 1})
	}
	for who, amount := range map[string]int64{alice: 250, bob: 750} {
		share, err := f.query.Share(f.ctx, &types.QueryShareRequest{Job: "dao/share", Epoch: 1, Member: who})
		require.NoError(t, err)
		require.Equal(t, amount, share.Amount.Int64())
		c, err := claim(who)
		require.NoError(t, err)
		require.Equal(t, amount, c.Claim.Amount.Int64())
		c, err = claim(who)
		require.NoError(t, err)
		require.True(t, c.Existing)
		require.Equal(t, amount, f.balance(who))
	}
	f.refused(pledgeway.ErrInsufficient, func() error { _, err := claim(keeper1); return err })
	f.restart()
}

// EP2: the first keeper does nothing, the second runs in time and is paid once.
func TestSecondKeeperIsPaidOnce(t *testing.T) {
	f := newFixture(t)
	f.weigh(alice, 1)
	require.NoError(t, f.create("dao/vote", f.terms(expected.HandlerVote, nil)))
	f.at(129)
	f.refused(pledgeway.ErrState, func() error { _, err := f.run(keeper2, "dao/vote", 1); return err })
	f.at(199)
	res := f.runs(keeper2, "dao/vote", 1)
	require.Equal(t, succeeded, res.Executions[0].State)
	require.Equal(t, "dao/vote/1", res.Executions[0].Reward.Id)
	require.EqualValues(t, 10, f.balance(keeper2))
	for _, who := range []string{keeper1, keeper2} {
		again := f.runs(who, "dao/vote", 1)
		require.True(t, again.Existing)
		require.Equal(t, res.Executions[0], again.Executions[0])
	}
	require.EqualValues(t, 10, f.balance(keeper2))
	require.Zero(t, f.balance(keeper1))
	require.Zero(t, f.balance(module))
	require.Equal(t, 1, f.events(types.EventRewardPaid))
	require.Equal(t, 1, f.events(types.EventVoteRecorded))
}

// EP2: when nobody runs the vote in its window, the declared fallback is
// recorded, without reward, and the vote can never be cast.
func TestMissedWindow(t *testing.T) {
	f := newFixture(t)
	f.weigh(alice, 7)
	require.NoError(t, f.create("dao/vote", f.terms(expected.HandlerVote, nil)))
	f.at(200)
	res := f.runs(keeper1, "dao/vote", 1)
	require.Equal(t, missed, res.Executions[0].State)
	require.Nil(t, res.Executions[0].Reward)
	v, err := f.query.Vote(f.ctx, &types.QueryVoteRequest{Job: "dao/vote", Epoch: 1})
	require.NoError(t, err)
	require.Equal(t, types.Vote{Job: "dao/vote", Epoch: 1, Choice: "abstain", Weight: sdkmath.NewInt(7), Fallback: true, Height: 200}, v.Vote)
	require.True(t, f.runs(keeper1, "dao/vote", 1).Existing)
	require.Zero(t, f.balance(keeper1))
	require.Equal(t, 1, f.events(types.EventEpochMissed))
	f.at(230)
	require.Equal(t, succeeded, f.runs(keeper1, "dao/vote", 2).Executions[0].State)
	f.restart()
}

// EP2: work that failed or was revoked earns nothing.
func TestNoRewardWithoutSuccess(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.create("dao/job", f.terms(scripted, nil)))
	f.at(150)
	try := func() error { _, err := f.run(keeper1, "dao/job", 1); return err }

	f.script.run = func(ctx sdk.Context, req expected.JobRequest) (expected.JobProgress, error) {
		require.NoError(t, f.k.Votes.Set(ctx, epochKey("dao/job", 1), types.Vote{Weight: sdkmath.OneInt()}))
		return expected.JobProgress{Work: 1, Done: true}, errScript
	}
	f.refused(errScript, try)
	f.script.run = func(ctx sdk.Context, _ expected.JobRequest) (expected.JobProgress, error) {
		ctx.GasMeter().ConsumeGas(1_000_001, "endless")
		return expected.JobProgress{Work: 1, Done: true}, nil
	}
	f.refused(pledgeway.ErrLimit, try)
	f.script.run = func(sdk.Context, expected.JobRequest) (expected.JobProgress, error) { panic("broken") }
	f.refused(pledgeway.ErrState, try)
	for _, p := range []expected.JobProgress{
		{Done: true}, {Work: 11, Done: true}, {Work: 1}, {Work: 1, Done: true, Cursor: []byte("x")}, {Work: 1, Cursor: make([]byte, 4_097)},
	} {
		f.script.run = func(sdk.Context, expected.JobRequest) (expected.JobProgress, error) { return p, nil }
		f.refused(sdkerrors.ErrLogic, try)
	}
	f.script.run = func(sdk.Context, expected.JobRequest) (expected.JobProgress, error) {
		return expected.JobProgress{Work: 1, Done: true, Effects: make([]pledgeway.EffectRef, 101)}, nil
	}
	f.refused(pledgeway.ErrLimit, try)
	f.script.run = nil

	// A payment that fails takes the work with it, and another try succeeds.
	f.bank.fail = errBank
	f.refused(errBank, try)
	f.bank.fail, f.bank.blocked = nil, keeper1
	f.refused(sdkerrors.ErrUnauthorized, try)
	f.bank.blocked = ""

	f.refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.msg.CancelJob(f.ctx, &types.MsgCancelJob{Owner: alice, Job: "dao/job"})
		return err
	})
	_, err := f.msg.CancelJob(f.ctx, &types.MsgCancelJob{Owner: owner, Job: "dao/job"})
	require.NoError(t, err)
	f.refused(pledgeway.ErrState, try)
	f.refused(pledgeway.ErrState, func() error {
		_, err := f.msg.CancelJob(f.ctx, &types.MsgCancelJob{Owner: owner, Job: "dao/job"})
		return err
	})
	require.Zero(t, f.balance(keeper1))
	require.NoError(t, f.release(rewards))
	f.restart()
}

// EP3: after an interruption each epoch is applied once, in order, a few in
// each call, and those that are too old are published as missed.
func TestCatchUp(t *testing.T) {
	f := newFixture(t)
	f.weigh(alice, 1)
	require.NoError(t, f.create("dao/share", f.terms(expected.HandlerShare, func(t *types.Terms) {
		t.MissedRule, t.MaxCatchUp = types.MissedRule_MISSED_RULE_CATCH_UP, 2
	})))
	// Epoch 6 is open. Epochs 1 to 5 are closed, and the last two of them can
	// be caught up.
	f.at(640)
	res := f.runs(keeper1, "dao/share", 6)
	require.Len(t, res.Executions, 3)
	for i, e := range res.Executions {
		require.EqualValues(t, i+1, e.Epoch)
		require.Equal(t, missed, e.State)
	}
	f = f.restart()
	res = f.runs(keeper2, "dao/share", 6)
	require.Len(t, res.Executions, 3)
	for i, e := range res.Executions {
		require.EqualValues(t, i+4, e.Epoch)
		require.Equal(t, succeeded, e.State)
	}
	require.EqualValues(t, 30, f.balance(keeper2))
	require.Equal(t, 3, f.events(types.EventEpochMissed))
	require.Equal(t, 3, f.events(types.EventPoolOpened))
	for epoch := uint64(1); epoch <= 6; epoch++ {
		require.True(t, f.runs(keeper1, "dao/share", epoch).Existing)
	}
	require.EqualValues(t, 30, f.balance(keeper2))
	f.refused(pledgeway.ErrState, func() error { _, err := f.run(keeper1, "dao/share", 7); return err })
	list, err := f.query.Executions(f.ctx, &types.QueryExecutionsRequest{Job: "dao/share"})
	require.NoError(t, err)
	require.Len(t, list.Executions, 6)

	// The reservation of 3,000 is spoken for. The next epoch waits until the
	// claims of older pools are over, at 640 + 250.
	f.at(730)
	f.refused(pledgeway.ErrInsufficient, func() error { _, err := f.run(keeper1, "dao/share", 7); return err })
	f.at(889)
	_, err = f.msg.ClaimShare(f.ctx, &types.MsgClaimShare{Member: alice, Job: "dao/share", Epoch: 4})
	require.NoError(t, err)
	require.EqualValues(t, 1_000, f.balance(alice))
	f.at(890)
	f.refused(pledgeway.ErrExpired, func() error {
		_, err := f.msg.ClaimShare(f.ctx, &types.MsgClaimShare{Member: alice, Job: "dao/share", Epoch: 5})
		return err
	})
	res = f.runs(keeper1, "dao/share", 7)
	require.Equal(t, succeeded, res.Executions[0].State)
	require.Equal(t, 3, f.events(types.EventPoolClosed))
	f.restart()
}

// Work that needs several calls goes on where it stopped, by another keeper
// and after the window closed. The one who finishes it is paid.
func TestPagedWork(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.create("dao/job", f.terms(scripted, func(t *types.Terms) { t.MaxWork = 4 })))
	total, applied := 10, 0
	handler := func(_ sdk.Context, req expected.JobRequest) (expected.JobProgress, error) {
		from := 0
		if len(req.Cursor) > 0 {
			from = int(req.Cursor[0])
		}
		n := min(int(req.MaxWork), total-from)
		applied += n
		p := expected.JobProgress{Work: uint64(n), Done: from+n == total}
		if !p.Done {
			p.Cursor = []byte{byte(from + n)}
		}
		return p, nil
	}
	f.script.run = handler
	f.at(199)
	e := f.runs(keeper1, "dao/job", 1).Executions[0]
	require.Equal(t, running, e.State)
	require.Nil(t, e.Reward)
	f = f.restart()
	f.script.run = handler
	f.at(250)
	require.Equal(t, running, f.runs(keeper1, "dao/job", 1).Executions[0].State)
	res := f.runs(keeper2, "dao/job", 2)
	require.Equal(t, succeeded, res.Executions[0].State)
	require.EqualValues(t, 10, res.Executions[0].Work)
	// What was left of the four units went into the next epoch.
	require.Len(t, res.Executions, 2)
	require.EqualValues(t, 2, res.Executions[1].Work)
	require.Equal(t, 12, applied)
	require.Zero(t, f.balance(keeper1))
	require.EqualValues(t, 10, f.balance(keeper2))

	// A cancellation drops what was begun.
	last, err := f.msg.CancelJob(f.ctx, &types.MsgCancelJob{Owner: owner, Job: "dao/job"})
	require.NoError(t, err)
	require.EqualValues(t, 1, last.FinalEpoch)
	got, err := f.query.Execution(f.ctx, &types.QueryExecutionRequest{Job: "dao/job", Epoch: 2})
	require.NoError(t, err)
	require.Equal(t, types.ExecutionState_EXECUTION_STATE_CANCELLED, got.Execution.State)
	f.restart()
}

// A cancellation can leave the open windows to the keepers.
func TestCancelAfterOpenWindows(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.create("dao/job", f.terms(scripted, func(t *types.Terms) { t.FinishOpenWindows = true })))
	f.at(230)
	res, err := f.msg.CancelJob(f.ctx, &types.MsgCancelJob{Owner: owner, Job: "dao/job"})
	require.NoError(t, err)
	require.EqualValues(t, 2, res.FinalEpoch)
	f.refused(pledgeway.ErrState, func() error { return f.release(rewards) })
	f = f.restart()
	done := f.runs(keeper1, "dao/job", 9)
	require.Len(t, done.Executions, 2)
	require.Equal(t, missed, done.Executions[0].State)
	require.Equal(t, succeeded, done.Executions[1].State)
	require.True(t, f.job("dao/job").Over())
	f.refused(pledgeway.ErrState, func() error { _, err := f.run(keeper1, "dao/job", 3); return err })
	require.NoError(t, f.release(rewards))
	f.restart()
}

// A job with a last epoch ends by itself. Its members can still claim, and the
// owner gets the reservation back only after that.
func TestEnd(t *testing.T) {
	f := newFixture(t)
	f.weigh(alice, 1, bob, 1)
	require.NoError(t, f.create("dao/share", f.terms(expected.HandlerShare, func(t *types.Terms) { t.LastEpoch = 1 })))
	f.refused(pledgeway.ErrState, func() error { return f.release(pool) })
	f.at(140)
	f.runs(keeper1, "dao/share", 1)
	require.Equal(t, types.JobState_JOB_STATE_ENDED, f.job("dao/share").State)
	require.NoError(t, f.release(rewards))
	f.refused(pledgeway.ErrState, func() error { return f.release(pool) })
	f.at(389)
	f = f.restart()
	_, err := f.msg.ClaimShare(f.ctx, &types.MsgClaimShare{Member: bob, Job: "dao/share", Epoch: 1})
	require.NoError(t, err)
	f.refused(pledgeway.ErrState, func() error { return f.release(pool) })
	f.at(390)
	require.NoError(t, f.release(pool))
	require.EqualValues(t, 500, f.balance(bob))
	f.restart()
}

// Money goes only where the vault's rules allow, and only from reservations
// made for this job.
func TestMoney(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.create("dao/one", f.terms(scripted, nil)))
	f.refused(pledgeway.ErrConflict, func() error { return f.create("dao/two", f.terms(scripted, nil)) })
	f.refused(pledgeway.ErrConflict, func() error {
		terms := f.terms(expected.HandlerShare, func(t *types.Terms) { t.Reward = sdkmath.ZeroInt() })
		terms.Payload = f.encode(&types.SharePlan{Ledger: ledger, Reservation: rewards, Amount: sdkmath.OneInt(), ClaimFor: 1})
		return f.create("dao/two", terms)
	})
	// Someone else's vault is no budget.
	f.refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.msg.CreateJob(f.ctx, &types.MsgCreateJob{Owner: alice, Id: "alice/job", Terms: f.terms(scripted, nil), RewardReservation: pool})
		return err
	})
	fund := func(who, reservation string) error {
		_, err := f.msg.FundJob(f.ctx, &types.MsgFundJob{Owner: who, Job: "dao/one", RewardReservation: reservation})
		return err
	}
	require.NoError(t, f.reserve("dao/more", 15))
	f.refused(pledgeway.ErrUnauthorized, func() error { return fund(alice, "dao/more") })
	require.NoError(t, fund(owner, "dao/more"))
	require.NoError(t, f.release(rewards))
	f.at(150)
	f.runs(keeper1, "dao/one", 1)

	// The rewards ran out: the work waits for money, or for someone who does
	// it without.
	f.at(250)
	f.refused(pledgeway.ErrInsufficient, func() error { _, err := f.run(keeper1, "dao/one", 2); return err })
	res, err := f.msg.RunJob(f.ctx, &types.MsgRunJob{Keeper: keeper1, Job: "dao/one", Epoch: 2, WaiveReward: true})
	require.NoError(t, err)
	require.Equal(t, succeeded, res.Executions[0].State)
	require.Nil(t, res.Executions[0].Reward)
	require.EqualValues(t, 10, f.balance(keeper1))

	require.NoError(t, f.reserve("dao/evenmore", 100))
	require.NoError(t, fund(owner, "dao/evenmore"))
	rules := policykeeper.NewMsgServerImpl(f.policy)
	_, err = rules.SetRules(f.ctx, &policy.MsgSetRules{Signer: owner, Rules: policy.Rules{
		Scope: vault, Admin: owner, Guardian: guardian, Recovery: []string{recovery}, RecoveryThreshold: 1, RelaxationDelayBlocks: 5,
	}})
	require.NoError(t, err)
	_, err = rules.BlockWallet(f.ctx, &policy.MsgBlockWallet{Signer: guardian, Scope: vault, Address: keeper1, Direction: policy.Direction_DIRECTION_DESTINATION, Reason: "stolen", ReviewUnixTime: 90_000})
	require.NoError(t, err)
	f.at(350)
	f.refused(pledgeway.ErrDenied, func() error { _, err := f.run(keeper1, "dao/one", 3); return err })
	f.runs(keeper2, "dao/one", 3)
	require.EqualValues(t, 10, f.balance(keeper2))
	f.restart()
}

// Neither a handler nor a denom's send hook can call back into a running job.
func TestReentry(t *testing.T) {
	f := newFixture(t)
	f.weigh(alice, 1, bob, 1)
	require.NoError(t, f.create("dao/share", f.terms(expected.HandlerShare, nil)))
	f.at(150)
	calls := 0
	f.bank.hook = func(ctx sdk.Context) {
		calls++
		_, err := f.msg.CancelJob(ctx, &types.MsgCancelJob{Owner: owner, Job: "dao/share"})
		require.ErrorIs(t, err, pledgeway.ErrState)
		res, err := f.msg.RunJob(ctx, &types.MsgRunJob{Keeper: keeper2, Job: "dao/share", Epoch: 1})
		require.NoError(t, err)
		require.True(t, res.Existing)
		_, err = f.msg.RunJob(ctx, &types.MsgRunJob{Keeper: keeper2, Job: "dao/share", Epoch: 2})
		require.ErrorIs(t, err, pledgeway.ErrState)
	}
	f.runs(keeper1, "dao/share", 1)
	require.Equal(t, 2, calls)
	f.bank.hook = func(ctx sdk.Context) {
		res, err := f.msg.ClaimShare(ctx, &types.MsgClaimShare{Member: alice, Job: "dao/share", Epoch: 1})
		require.NoError(t, err)
		require.True(t, res.Existing)
	}
	_, err := f.msg.ClaimShare(f.ctx, &types.MsgClaimShare{Member: alice, Job: "dao/share", Epoch: 1})
	require.NoError(t, err)
	require.EqualValues(t, 500, f.balance(alice))
	f.bank.hook = nil
	f.restart()

	require.NoError(t, f.create("dao/job", f.terms(scripted, func(t *types.Terms) { t.Reward = sdkmath.ZeroInt() })))
	f.script.run = func(ctx sdk.Context, _ expected.JobRequest) (expected.JobProgress, error) {
		_, err := f.msg.RunJob(ctx, &types.MsgRunJob{Keeper: keeper2, Job: "dao/job", Epoch: 1})
		require.ErrorIs(t, err, pledgeway.ErrState)
		return expected.JobProgress{Work: 1, Done: true}, nil
	}
	f.runs(keeper1, "dao/job", 1)
	require.Len(t, f.script.calls, 1)
}

// A fallback that fails does not stop the job, but a keeper cannot make it
// fail by bringing too little gas.
func TestFailingFallback(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.create("dao/job", f.terms(scripted, nil)))
	f.script.missed = func(ctx sdk.Context, _ expected.JobRequest) ([]pledgeway.EffectRef, error) {
		ctx.GasMeter().ConsumeGas(900_000, "fallback")
		if ctx.BlockHeight() < 300 {
			return nil, pledgeway.ErrHeld
		}
		return []pledgeway.EffectRef{{Module: "x"}}, nil
	}
	f.at(200)
	plenty := f.ctx
	f.ctx = plenty.WithGasMeter(storetypes.NewGasMeter(900_000))
	f.refused(pledgeway.ErrLimit, func() error { _, err := f.run(keeper1, "dao/job", 1); return err })
	f.ctx = plenty
	e := f.runs(keeper1, "dao/job", 1).Executions[0]
	require.Equal(t, missed, e.State)
	require.Equal(t, fmt.Sprintf("pledgeway/%d", pledgeway.ErrHeld.ABCICode()), e.Reason)
	f.at(300)
	e = f.runs(keeper1, "dao/job", 2).Executions[0]
	require.Empty(t, e.Reason)
	require.Len(t, e.Effects, 1)
}

func TestTopicsCommand(t *testing.T) {
	f := newFixture(t)
	require.NoError(t, f.create("dao/job", f.terms(scripted, nil)))
	h := f.k.CommandHandler()
	body := f.encode(&types.RunCommand{Job: "dao/job", Epoch: 1})
	require.NoError(t, h.Validate(f.ctx, 1, body))
	require.True(t, pledgeway.IsTerminal(h.Validate(f.ctx, 1, []byte("x"))))
	req := expected.CommandRequest{Executor: keeper1, Body: body}
	f.refused(pledgeway.ErrState, func() error {
		_, err := h.Handle(f.ctx, req)
		require.False(t, pledgeway.IsTerminal(err))
		return err
	})
	f.at(150)
	effects, err := h.Handle(f.ctx, req)
	require.NoError(t, err)
	require.Equal(t, types.EffectReward, effects[0].Kind)
	req.Executor = keeper2
	again, err := h.Handle(f.ctx, req)
	require.NoError(t, err)
	require.Equal(t, effects, again)
	require.EqualValues(t, 10, f.balance(keeper1))

	// Money that is missing can still come.
	require.NoError(t, f.reserve("dao/little", 5))
	_, err = f.msg.FundJob(f.ctx, &types.MsgFundJob{Owner: owner, Job: "dao/job", RewardReservation: "dao/little"})
	require.NoError(t, err)
	f.at(250)
	req.Body = f.encode(&types.RunCommand{Job: "dao/job", Epoch: 2})
	f.refused(pledgeway.ErrInsufficient, func() error {
		_, err := h.Handle(f.ctx, req)
		require.False(t, pledgeway.IsTerminal(err))
		return err
	})
}

func TestTimeClock(t *testing.T) {
	f := newFixture(t)
	_, err := f.msg.CreateClock(f.ctx, &types.MsgCreateClock{Owner: owner, Id: "dao/hourly", Unit: types.Unit_UNIT_TIME, Start: 1_000, Length: 60})
	require.NoError(t, err)
	terms := f.terms(scripted, func(t *types.Terms) { t.Clock, t.OpenAfter, t.CloseAfter = "dao/hourly", 0, 60 })
	f.at(119)
	require.NoError(t, f.create("dao/job", terms))
	res, err := f.query.Job(f.ctx, &types.QueryJobRequest{Id: "dao/job"})
	require.NoError(t, err)
	require.Equal(t, types.QueryJobResponse{Job: f.job("dao/job"), Runnable: true, Opens: 1_060, Closes: 1_120, Position: 1_119}, *res)
	require.EqualValues(t, 2, res.Job.NextEpoch)
	c, err := f.query.Clock(f.ctx, &types.QueryClockRequest{Id: "dao/hourly"})
	require.NoError(t, err)
	require.EqualValues(t, 2, c.Epoch)
	f.runs(keeper1, "dao/job", 2)
	// A pool in blocks cannot be promised on a clock in seconds.
	_, err = f.msg.CreateLedger(f.ctx, &types.MsgCreateLedger{Owner: owner, Id: "dao/timed", Clock: "dao/hourly"})
	require.NoError(t, err)
	f.refused(sdkerrors.ErrInvalidRequest, func() error {
		terms.Handler, terms.Reward = expected.HandlerShare, sdkmath.ZeroInt()
		terms.Payload = f.encode(&types.SharePlan{Ledger: "dao/timed", Reservation: pool, Amount: sdkmath.OneInt(), ClaimFor: 1})
		return f.create("dao/two", terms)
	})
}

func TestInvalidMessages(t *testing.T) {
	f := newFixture(t)
	for name, change := range map[string]func(*types.Terms){
		"unknown clock":      func(t *types.Terms) { t.Clock = "dao/none" },
		"unknown handler":    func(t *types.Terms) { t.Handler = "test.none" },
		"before the cutoff":  func(t *types.Terms) { t.OpenAfter = 19 },
		"empty window":       func(t *types.Terms) { t.CloseAfter = t.OpenAfter },
		"endless window":     func(t *types.Terms) { t.CloseAfter = math.MaxInt64 },
		"no missed rule":     func(t *types.Terms) { t.MissedRule = 0 },
		"no catch-up":        func(t *types.Terms) { t.MissedRule = types.MissedRule_MISSED_RULE_CATCH_UP },
		"fallback, catch-up": func(t *types.Terms) { t.MaxCatchUp = 1 },
		"backwards":          func(t *types.Terms) { t.FirstEpoch, t.LastEpoch = 3, 2 },
		"never":              func(t *types.Terms) { t.FirstEpoch = math.MaxUint64 },
		"too many epochs":    func(t *types.Terms) { t.MaxEpochs = 21 },
		"too much work":      func(t *types.Terms) { t.MaxWork = 1_001 },
		"no gas":             func(t *types.Terms) { t.MaxGas = 0 },
		"negative reward":    func(t *types.Terms) { t.Reward = sdkmath.NewInt(-1) },
		"huge reward":        func(t *types.Terms) { t.Reward = types.MaxAmount.AddRaw(1) },
		"payload":            func(t *types.Terms) { t.Payload = make([]byte, 4_097) },
		"trailing bytes":     func(t *types.Terms) { t.Payload = append(t.Payload, 0x78, 1) },
		"ledger": func(t *types.Terms) {
			t.Payload = f.encode(&types.VotePlan{Ledger: "dao/none", Choice: "a", FallbackChoice: "b"})
		},
		"choice": func(t *types.Terms) { t.Payload = f.encode(&types.VotePlan{Ledger: ledger, FallbackChoice: "b"}) },
	} {
		t.Run(name, func(t *testing.T) {
			f.refused(nil, func() error { return f.create("dao/vote", f.terms(expected.HandlerVote, change)) })
		})
	}
	f.refused(pledgeway.ErrUnauthorized, func() error { return f.create("alice/vote", f.terms(expected.HandlerVote, nil)) })
	require.NoError(t, f.create("dao/vote", f.terms(expected.HandlerVote, nil)))
	f.refused(pledgeway.ErrConflict, func() error { return f.create("dao/vote", f.terms(expected.HandlerVote, nil)) })
	f.at(210)
	f.refused(sdkerrors.ErrInvalidRequest, func() error {
		return f.create("dao/late", f.terms(expected.HandlerVote, func(t *types.Terms) { t.FirstEpoch, t.Reward = 1, sdkmath.ZeroInt() }))
	})

	for name, m := range map[string]types.MsgCreateClock{
		"stranger":    {Owner: alice, Id: "dao/c", Unit: types.Unit_UNIT_HEIGHT, Length: 1},
		"no unit":     {Owner: owner, Id: "dao/c", Length: 1},
		"no length":   {Owner: owner, Id: "dao/c", Unit: types.Unit_UNIT_HEIGHT},
		"late cutoff": {Owner: owner, Id: "dao/c", Unit: types.Unit_UNIT_HEIGHT, Length: 5, CutoffAfter: 5},
		"far start":   {Owner: owner, Id: "dao/c", Unit: types.Unit_UNIT_HEIGHT, Length: 5, Start: math.MaxInt64},
		"again":       {Owner: owner, Id: clock, Unit: types.Unit_UNIT_HEIGHT, Length: 1},
	} {
		t.Run("clock "+name, func(t *testing.T) {
			f.refused(nil, func() error { _, err := f.msg.CreateClock(f.ctx, &m); return err })
		})
	}
	weigh := func(who string, list ...types.MemberWeight) func() error {
		return func() error {
			_, err := f.msg.SetWeights(f.ctx, &types.MsgSetWeights{Owner: who, Ledger: ledger, Weights: list})
			return err
		}
	}
	f.refused(pledgeway.ErrUnauthorized, weigh(alice, members(alice, 1)...))
	f.refused(pledgeway.ErrLimit, weigh(owner))
	f.refused(pledgeway.ErrLimit, weigh(owner, make([]types.MemberWeight, 101)...))
	f.refused(sdkerrors.ErrInvalidRequest, weigh(owner, members(alice, 1, alice, 2)...))
	f.refused(sdkerrors.ErrInvalidRequest, weigh(owner, members(alice, -1)...))
	f.refused(pledgeway.ErrLimit, weigh(owner, types.MemberWeight{Member: alice, Weight: types.MaxWeight}, types.MemberWeight{Member: bob, Weight: sdkmath.OneInt()}))

	f.refused(pledgeway.ErrUnauthorized, func() error {
		_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: owner, Params: types.DefaultParams()})
		return err
	})
	f.refused(sdkerrors.ErrInvalidRequest, func() error { _, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov}); return err })
	p := types.DefaultParams()
	p.MaxPageSize = 1
	_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: p})
	require.NoError(t, err)
	f.weigh(alice, 1, bob, 1)
	page, err := f.query.Weights(f.ctx, &types.QueryWeightsRequest{Ledger: ledger, Epoch: 9})
	require.NoError(t, err)
	require.Len(t, page.Weights, 1)
	require.NotEmpty(t, page.Pagination.NextKey)
}

// The largest amounts there can be do not overflow.
func TestLargestShare(t *testing.T) {
	p := types.Pool{Amount: types.MaxAmount, TotalWeight: types.MaxWeight}
	require.Equal(t, types.MaxAmount, p.Share(types.MaxWeight))
	require.True(t, collateral.MaxAmount.Equal(types.MaxAmount))
}
