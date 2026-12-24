package keeper

import (
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/jobs/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// CreateJob schedules work and returns its first epoch.
func (k *Keeper) CreateJob(ctx sdk.Context, msg *types.MsgCreateJob) (uint64, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return 0, err
	}
	clock, err := k.GetClock(ctx, msg.Terms.Clock)
	if err != nil {
		return 0, err
	}
	terms := msg.Terms
	earliest := clock.Reached(clock.Position(ctx), terms.CloseAfter) + 1
	if terms.FirstEpoch == 0 {
		terms.FirstEpoch = max(earliest, clock.Reached(clock.Position(ctx), 0))
	}
	job := types.Job{
		Id: msg.Id, Owner: msg.Owner, Terms: terms, RewardReservation: msg.RewardReservation, State: types.JobState_JOB_STATE_ACTIVE,
		NextEpoch: terms.FirstEpoch, FinalEpoch: terms.LastEpoch, CreatedHeight: ctx.BlockHeight(),
	}
	if err := job.Validate(clock, params); err != nil {
		return 0, err
	}
	if terms.FirstEpoch < earliest {
		return 0, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "the window of epoch %d is closed", terms.FirstEpoch)
	}
	if err := k.requireNamespace(ctx, msg.Owner, job.Id); err != nil {
		return 0, err
	}
	has, err := k.Jobs.Has(ctx, job.Id)
	if err := unused(has, err, "job", job.Id); err != nil {
		return 0, err
	}
	handler, err := k.handler(terms.Handler)
	if err != nil {
		return 0, err
	}
	err = atomically(ctx, func(ctx sdk.Context) error {
		if err := k.Jobs.Set(ctx, job.Id, job); err != nil {
			return err
		}
		if job.RewardReservation != "" {
			if _, err := k.bind(ctx, job, job.RewardReservation, types.Purpose_PURPOSE_REWARD); err != nil {
				return err
			}
		}
		if err := handler.Validate(ctx, job); err != nil {
			return err
		}
		emit(ctx, types.EventJobCreated, job.Id,
			attribute(types.AttributeEpoch, strconv.FormatUint(terms.FirstEpoch, 10)),
			attribute(types.AttributeReservation, job.RewardReservation),
			attribute(types.AttributeAmount, terms.Reward.String()))
		return nil
	})
	return terms.FirstEpoch, err
}

// bind takes a reservation for one job and purpose, for ever.
func (k *Keeper) bind(ctx sdk.Context, job types.Job, id string, purpose types.Purpose) (collateral.Reservation, error) {
	r, err := k.collateral.GetReservation(ctx, id)
	if err != nil {
		return r, err
	}
	vault, err := k.collateral.GetVault(ctx, r.Vault)
	if err != nil {
		return r, err
	}
	switch {
	case vault.Owner != job.Owner:
		return r, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own the vault of reservation %s", job.Owner, id)
	case r.Handler != expected.HandlerJobPay || r.Beneficiary != k.address.String() || !r.AllowPartial:
		return r, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "reservation %s is not for handler %s and beneficiary %s in parts", id, expected.HandlerJobPay, k.address)
	case r.State != collateral.ReservationState_RESERVATION_STATE_ACTIVE:
		return r, errorsmod.Wrapf(pledgeway.ErrState, "reservation %s is closed", id)
	}
	b, err := k.Bindings.Get(ctx, id)
	if err == nil {
		if b.Job == job.Id && b.Purpose == purpose {
			return r, nil
		}
		return r, errorsmod.Wrapf(pledgeway.ErrConflict, "reservation %s belongs to job %s", id, b.Job)
	}
	if !errors.Is(err, collections.ErrNotFound) {
		return r, err
	}
	return r, k.Bindings.Set(ctx, id, types.Binding{Reservation: id, Job: job.Id, Purpose: purpose})
}

// editable returns a job that owner may change now.
func (k *Keeper) editable(ctx sdk.Context, owner, id string) (types.Job, error) {
	job, err := k.GetJob(ctx, id)
	if err != nil {
		return job, err
	}
	if job.Owner != owner {
		return job, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own job %s", owner, id)
	}
	if job.Over() {
		return job, errorsmod.Wrapf(pledgeway.ErrState, "job %s is over", id)
	}
	return job, k.requireIdle(ctx, id)
}

func (k *Keeper) requireIdle(ctx sdk.Context, id string) error {
	busy, err := k.Busy.Has(ctx, id)
	if err == nil && busy {
		err = errorsmod.Wrapf(pledgeway.ErrState, "job %s is running", id)
	}
	return err
}

// FundJob pays the rewards from another reservation from now on. The denom
// stays, because keepers rely on the terms.
func (k *Keeper) FundJob(ctx sdk.Context, owner, id, reservation string) error {
	job, err := k.editable(ctx, owner, id)
	if err != nil {
		return err
	}
	if !job.Terms.Reward.IsPositive() {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "job %s has no reward", id)
	}
	old, err := k.collateral.GetReservation(ctx, job.RewardReservation)
	if err != nil {
		return err
	}
	return atomically(ctx, func(ctx sdk.Context) error {
		r, err := k.bind(ctx, job, reservation, types.Purpose_PURPOSE_REWARD)
		if err != nil {
			return err
		}
		if r.Denom != old.Denom {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "the rewards of job %s are in %s", id, old.Denom)
		}
		job.RewardReservation = reservation
		if err := k.Jobs.Set(ctx, id, job); err != nil {
			return err
		}
		emit(ctx, types.EventJobFunded, id, attribute(types.AttributeReservation, reservation))
		return nil
	})
}

// CancelJob stops a job and returns the last epoch that can still be resolved.
func (k *Keeper) CancelJob(ctx sdk.Context, owner, id string) (uint64, error) {
	job, err := k.editable(ctx, owner, id)
	if err != nil {
		return 0, err
	}
	if job.State != types.JobState_JOB_STATE_ACTIVE {
		return 0, errorsmod.Wrapf(pledgeway.ErrState, "job %s is cancelled", id)
	}
	clock, err := k.GetClock(ctx, job.Terms.Clock)
	if err != nil {
		return 0, err
	}
	last := job.NextEpoch - 1
	if job.Terms.FinishOpenWindows {
		last = max(last, clock.Reached(clock.Position(ctx), job.Terms.OpenAfter))
		if job.FinalEpoch != 0 {
			last = min(last, job.FinalEpoch)
		}
	}
	job.State, job.FinalEpoch, job.CancelledHeight = types.JobState_JOB_STATE_CANCELLED, last, ctx.BlockHeight()
	return last, atomically(ctx, func(ctx sdk.Context) error {
		if err := k.Jobs.Set(ctx, id, job); err != nil {
			return err
		}
		emit(ctx, types.EventJobCancelled, id, attribute(types.AttributeEpoch, strconv.FormatUint(last, 10)))
		if !job.Over() {
			return nil
		}
		return k.abandon(ctx, job)
	})
}

// abandon closes the epoch that a cancelled job had begun.
func (k *Keeper) abandon(ctx sdk.Context, job types.Job) error {
	key := collections.Join(job.Id, job.NextEpoch)
	e, err := k.Executions.Get(ctx, key)
	if errors.Is(err, collections.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	e.State, e.Cursor, e.Height = types.ExecutionState_EXECUTION_STATE_CANCELLED, nil, ctx.BlockHeight()
	if err := k.Executions.Set(ctx, key, e); err != nil {
		return err
	}
	emitEpoch(ctx, types.EventEpochCancelled, e)
	return nil
}

// CanRelease refuses while the job can still pay from the reservation.
func (k *Keeper) CanRelease(ctx sdk.Context, reservation collateral.Reservation) error {
	b, err := k.Bindings.Get(ctx, reservation.Id)
	if errors.Is(err, collections.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	job, err := k.GetJob(ctx, b.Job)
	if err != nil {
		return err
	}
	if err := k.requireIdle(ctx, job.Id); err != nil {
		return err
	}
	// A reservation that was replaced pays no more rewards.
	if !job.Over() && (b.Purpose != types.Purpose_PURPOSE_REWARD || job.RewardReservation == reservation.Id) {
		return errorsmod.Wrapf(pledgeway.ErrState, "job %s still needs reservation %s", job.Id, reservation.Id)
	}
	if b.Purpose == types.Purpose_PURPOSE_REWARD {
		return nil
	}
	handler, err := k.handler(job.Terms.Handler)
	if err != nil {
		return err
	}
	return handler.CanRelease(ctx, job, reservation.Id)
}
