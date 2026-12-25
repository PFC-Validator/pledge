package keeper

import (
	"errors"
	"fmt"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/jobs/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// Run resolves the epochs of a job up to the named one, the earliest first, as
// far as the job's limits allow. It returns existing with the stored outcome
// when the epoch was resolved before. An epoch that fails leaves nothing, and
// those before it stay done.
func (k *Keeper) Run(ctx sdk.Context, msg *types.MsgRunJob) (done []types.Execution, existing bool, err error) {
	if _, err := pledgeway.Address("keeper", msg.Keeper); err != nil {
		return nil, false, err
	}
	job, err := k.GetJob(ctx, msg.Job)
	if err != nil {
		return nil, false, err
	}
	if msg.Epoch < job.Terms.FirstEpoch {
		return nil, false, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "job %s starts with epoch %d", job.Id, job.Terms.FirstEpoch)
	}
	if msg.Epoch < job.NextEpoch {
		e, err := k.GetExecution(ctx, job.Id, msg.Epoch)
		return []types.Execution{e}, true, err
	}
	if job.Over() {
		return nil, false, errorsmod.Wrapf(pledgeway.ErrState, "job %s is over", job.Id)
	}
	if err := k.requireIdle(ctx, job.Id); err != nil {
		return nil, false, err
	}
	clock, err := k.GetClock(ctx, job.Terms.Clock)
	if err != nil {
		return nil, false, err
	}
	for work := job.Terms.MaxWork; work > 0 && len(done) < int(job.Terms.MaxEpochs) && job.NextEpoch <= msg.Epoch && !job.Over(); {
		var e types.Execution
		var used uint64
		next := job
		err := atomically(ctx, func(ctx sdk.Context) error {
			e, used, err = k.step(ctx, clock, &next, msg, work)
			return err
		})
		if err != nil {
			if len(done) == 0 {
				return nil, false, err
			}
			break
		}
		job, work, done = next, work-used, append(done, e)
		if e.State == types.ExecutionState_EXECUTION_STATE_RUNNING {
			break
		}
	}
	return done, false, nil
}

// step works on the job's next epoch and returns the work it used. The caller
// discards the writes of an error.
func (k *Keeper) step(ctx sdk.Context, clock types.Clock, job *types.Job, msg *types.MsgRunJob, work uint64) (types.Execution, uint64, error) {
	epoch := job.NextEpoch
	key := collections.Join(job.Id, epoch)
	e, err := k.Executions.Get(ctx, key)
	begun := err == nil
	if errors.Is(err, collections.ErrNotFound) {
		e = types.Execution{Job: job.Id, Epoch: epoch}
	} else if err != nil {
		return e, 0, err
	}
	position := clock.Position(ctx)
	if clock.Reached(position, job.Terms.OpenAfter) < epoch {
		return e, 0, errorsmod.Wrapf(pledgeway.ErrState, "the window of epoch %d of job %s is not open", epoch, job.Id)
	}
	cutoff, err := clock.Cutoff(epoch)
	if err != nil {
		return e, 0, err
	}
	handler, err := k.handler(job.Terms.Handler)
	if err != nil {
		return e, 0, err
	}
	e.Keeper, e.Height = msg.Keeper, ctx.BlockHeight()
	req := expected.JobRequest{Job: *job, Epoch: epoch, Cutoff: cutoff, Cursor: e.Cursor, MaxWork: work, Keeper: msg.Keeper}

	if err := k.Busy.Set(ctx, job.Id); err != nil {
		return e, 0, err
	}
	used := uint64(0)
	if !begun && missed(clock, *job, position) {
		if err := k.miss(ctx, handler, req, &e); err != nil {
			return e, 0, err
		}
	} else {
		if used, err = k.work(ctx, handler, req, &e); err != nil {
			return e, 0, err
		}
	}
	paid := e.State == types.ExecutionState_EXECUTION_STATE_SUCCEEDED && job.Terms.Reward.IsPositive() && !msg.WaiveReward
	if paid {
		effect := pledgeway.NewEffect(ctx, types.ModuleName, types.EffectReward, types.OperationID(job.Id, epoch))
		e.Reward = &effect
	}
	if e.State != types.ExecutionState_EXECUTION_STATE_RUNNING {
		job.NextEpoch++
		if job.State == types.JobState_JOB_STATE_ACTIVE && epoch == job.FinalEpoch {
			job.State = types.JobState_JOB_STATE_ENDED
		}
	}
	if err := errors.Join(k.Executions.Set(ctx, key, e), k.Jobs.Set(ctx, job.Id, *job)); err != nil {
		return e, 0, err
	}
	emitEpoch(ctx, epochEvent[e.State], e)
	if paid {
		if err := k.pay(ctx, *job, payment{
			reservation: job.RewardReservation, purpose: types.Purpose_PURPOSE_REWARD, operation: "reward." + strconv.FormatUint(epoch, 10),
			to: msg.Keeper, amount: job.Terms.Reward, signer: msg.Keeper,
		}); err != nil {
			return e, 0, errorsmod.Wrap(err, "the reward")
		}
		emit(ctx, types.EventRewardPaid, job.Id,
			attribute(types.AttributeOperationID, types.OperationID(job.Id, epoch)),
			attribute(types.AttributeRecipient, msg.Keeper),
			attribute(types.AttributeAmount, job.Terms.Reward.String()))
	}
	if job.State == types.JobState_JOB_STATE_ENDED {
		emit(ctx, types.EventJobEnded, job.Id)
	}
	return e, used, k.Busy.Remove(ctx, job.Id)
}

// missed tells whether the job's next epoch can no longer begin.
func missed(clock types.Clock, job types.Job, position int64) bool {
	closed := clock.Reached(position, job.Terms.CloseAfter)
	return closed >= job.NextEpoch && closed-job.NextEpoch >= job.Terms.MaxCatchUp
}

// miss records a missed window. A fallback that fails cannot keep the job from
// going on, so only its error's code is kept.
func (k *Keeper) miss(ctx sdk.Context, handler expected.JobHandler, req expected.JobRequest, e *types.Execution) error {
	e.State = types.ExecutionState_EXECUTION_STATE_MISSED
	failure, err := bounded(ctx, req.Job.Terms.MaxGas, func(ctx sdk.Context) (err error) {
		e.Effects, err = handler.Missed(ctx, req)
		return err
	})
	if err != nil {
		return err
	}
	if failure != nil {
		codespace, code, _ := errorsmod.ABCIInfo(failure, false)
		e.Effects, e.Reason = nil, fmt.Sprintf("%s/%d", codespace, code)
	}
	return k.checkEffects(ctx, *e)
}

func (k *Keeper) work(ctx sdk.Context, handler expected.JobHandler, req expected.JobRequest, e *types.Execution) (uint64, error) {
	var p expected.JobProgress
	failure, err := bounded(ctx, req.Job.Terms.MaxGas, func(ctx sdk.Context) (err error) {
		p, err = handler.Run(ctx, req)
		return err
	})
	if err := errors.Join(err, failure); err != nil {
		return 0, err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return 0, err
	}
	if p.Work == 0 || p.Work > req.MaxWork || p.Done != (len(p.Cursor) == 0) || len(p.Cursor) > int(params.MaxPayloadBytes) {
		return 0, errorsmod.Wrapf(sdkerrors.ErrLogic, "job handler %s: %v", req.Job.Terms.Handler, expected.ErrJobProgress)
	}
	e.State = types.ExecutionState_EXECUTION_STATE_RUNNING
	if p.Done {
		e.State = types.ExecutionState_EXECUTION_STATE_SUCCEEDED
	}
	e.Cursor, e.Work, e.Effects = p.Cursor, e.Work+p.Work, append(e.Effects, p.Effects...)
	return p.Work, k.checkEffects(ctx, *e)
}

func (k *Keeper) checkEffects(ctx sdk.Context, e types.Execution) error {
	params, err := k.Params.Get(ctx)
	if err == nil && len(e.Effects) > int(params.MaxListLength) {
		err = errorsmod.Wrapf(pledgeway.ErrLimit, "an epoch has at most %d effects", params.MaxListLength)
	}
	return err
}

// bounded runs a handler with gas of its own and keeps its writes only when it
// succeeds. failure is the handler's own error. err means that the transaction
// brought too little gas: the handler was not tried, so that nobody can make a
// fallback fail by being stingy.
func bounded(ctx sdk.Context, limit uint64, do func(sdk.Context) error) (failure, err error) {
	if ctx.GasMeter().GasRemaining() < limit {
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "the transaction needs %d gas for the handler", limit)
	}
	meter := storetypes.NewGasMeter(limit)
	failure = contained(ctx, limit, func() error { return atomically(ctx.WithGasMeter(meter), do) })
	ctx.GasMeter().ConsumeGas(meter.GasConsumedToLimit(), "job handler")
	return failure, nil
}

func contained(ctx sdk.Context, limit uint64, do func() error) (err error) {
	defer func() {
		switch r := recover().(type) {
		case nil:
		case storetypes.ErrorOutOfGas, storetypes.ErrorGasOverflow:
			err = errorsmod.Wrapf(pledgeway.ErrLimit, "the handler used more than %d gas", limit)
		default:
			ctx.Logger().Error("job handler panicked", "panic", r)
			err = errorsmod.Wrap(pledgeway.ErrState, "the handler panicked")
		}
	}()
	return do()
}

var epochEvent = map[types.ExecutionState]string{
	types.ExecutionState_EXECUTION_STATE_RUNNING:   types.EventEpochProgressed,
	types.ExecutionState_EXECUTION_STATE_SUCCEEDED: types.EventEpochSucceeded,
	types.ExecutionState_EXECUTION_STATE_MISSED:    types.EventEpochMissed,
}

func emitEpoch(ctx sdk.Context, event string, e types.Execution) {
	emit(ctx, event, e.Job,
		attribute(types.AttributeOperationID, types.OperationID(e.Job, e.Epoch)),
		attribute(types.AttributeEpoch, strconv.FormatUint(e.Epoch, 10)),
		attribute(types.AttributeKeeper, e.Keeper),
		attribute(types.AttributeWork, strconv.FormatUint(e.Work, 10)),
		attribute(types.AttributeReason, e.Reason))
}
