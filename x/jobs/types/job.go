package types

import (
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// maxNameLength bounds a handler's name.
const maxNameLength = 64

// Validate checks the terms on a clock.
func (t Terms) Validate(c Clock, p Params) error {
	if t.Clock != c.Id {
		return invalid("the job is on clock %.80q", t.Clock)
	}
	if err := pledgeway.ValidateID(t.Handler, maxNameLength); err != nil {
		return errorsmod.Wrap(err, "handler")
	}
	if len(t.Payload) > int(p.MaxPayloadBytes) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "a payload has at most %d bytes", p.MaxPayloadBytes)
	}
	if _, err := c.At(t.FirstEpoch, 0); err != nil {
		return err
	}
	if t.LastEpoch != 0 {
		if t.LastEpoch < t.FirstEpoch {
			return invalid("the last epoch is before the first")
		}
		if _, err := c.At(t.LastEpoch, 0); err != nil {
			return err
		}
	}
	if t.OpenAfter < c.CutoffAfter {
		return invalid("the window cannot open before the snapshot's cutoff")
	}
	if t.CloseAfter <= t.OpenAfter || t.CloseAfter/MaxWindowEpochs > c.Length {
		return invalid("the window closes after it opens and within %d epochs", MaxWindowEpochs)
	}
	switch t.MissedRule {
	case MissedRule_MISSED_RULE_FALLBACK:
		if t.MaxCatchUp != 0 {
			return invalid("the fallback rule catches nothing up")
		}
	case MissedRule_MISSED_RULE_CATCH_UP:
		if t.MaxCatchUp == 0 || t.MaxCatchUp > uint64(MaxPosition) {
			return invalid("the catch-up rule needs a positive number of epochs")
		}
	default:
		return invalid("a rule for missed windows is required")
	}
	if t.MaxEpochs == 0 || t.MaxEpochs > p.MaxEpochs || t.MaxWork == 0 || t.MaxWork > p.MaxWork || t.MaxGas == 0 || t.MaxGas > p.MaxGas {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "one call can have up to %d epochs, %d units of work and %d gas", p.MaxEpochs, p.MaxWork, p.MaxGas)
	}
	if t.Reward.IsNil() || t.Reward.IsNegative() || t.Reward.GT(MaxAmount) {
		return invalid("a reward is between zero and 2^128")
	}
	return nil
}

// Over tells that nothing more will be done.
func (j Job) Over() bool {
	return j.State == JobState_JOB_STATE_ENDED || j.State == JobState_JOB_STATE_CANCELLED && j.NextEpoch > j.FinalEpoch
}

// Validate checks a stored job.
func (j Job) Validate(c Clock, p Params) error {
	if _, _, err := pledgeway.ParseRef(j.Id, p.MaxIdLength); err != nil {
		return errorsmod.Wrap(err, "job")
	}
	if _, err := pledgeway.Address("owner", j.Owner); err != nil {
		return err
	}
	if err := j.Terms.Validate(c, p); err != nil {
		return errorsmod.Wrapf(err, "job %s", j.Id)
	}
	if j.Terms.Reward.IsPositive() == (j.RewardReservation == "") {
		return invalid("job %s has a reward without a reservation, or a reservation without a reward", j.Id)
	}
	consistent := false
	switch j.State {
	case JobState_JOB_STATE_ACTIVE:
		consistent = j.FinalEpoch == j.Terms.LastEpoch && (j.FinalEpoch == 0 || j.NextEpoch <= j.FinalEpoch)
	case JobState_JOB_STATE_ENDED:
		consistent = j.FinalEpoch != 0 && j.FinalEpoch == j.Terms.LastEpoch && j.NextEpoch == j.FinalEpoch+1
	case JobState_JOB_STATE_CANCELLED:
		consistent = j.NextEpoch <= j.FinalEpoch+1 && (j.Terms.LastEpoch == 0 || j.FinalEpoch <= j.Terms.LastEpoch)
	}
	if !consistent || j.NextEpoch < j.Terms.FirstEpoch || (j.CancelledHeight != 0) != (j.State == JobState_JOB_STATE_CANCELLED) {
		return invalid("job %s is at epoch %d in a state that cannot be", j.Id, j.NextEpoch)
	}
	return nil
}

// Validate checks a stored execution.
func (e Execution) Validate() error {
	running := e.State == ExecutionState_EXECUTION_STATE_RUNNING
	if e.State < ExecutionState_EXECUTION_STATE_RUNNING || e.State > ExecutionState_EXECUTION_STATE_CANCELLED || running == (len(e.Cursor) == 0) {
		return invalid("epoch %s has no valid state", OperationID(e.Job, e.Epoch))
	}
	if e.Reward != nil && e.State != ExecutionState_EXECUTION_STATE_SUCCEEDED {
		return invalid("epoch %s was rewarded without success", OperationID(e.Job, e.Epoch))
	}
	_, err := pledgeway.Address("keeper", e.Keeper)
	return err
}

// Validate checks a vote's plan.
func (v VotePlan) Validate(p Params) error {
	for _, c := range []string{v.Choice, v.FallbackChoice} {
		if err := pledgeway.ValidateID(c, p.MaxIdLength); err != nil {
			return errorsmod.Wrap(err, "choice")
		}
	}
	return nil
}

// Validate checks a sharing plan.
func (s SharePlan) Validate() error {
	if s.Amount.IsNil() || !s.Amount.IsPositive() || s.Amount.GT(MaxAmount) {
		return invalid("an amount must be positive and at most 2^128")
	}
	if s.ClaimFor < 1 || s.ClaimFor >= MaxPosition {
		return invalid("a pool can be claimed for a positive time")
	}
	return nil
}

// Share is what a weight gets of the pool, rounded down.
func (p Pool) Share(weight sdkmath.Int) sdkmath.Int {
	if !p.TotalWeight.IsPositive() {
		return sdkmath.ZeroInt()
	}
	return p.Amount.Mul(weight).Quo(p.TotalWeight)
}

// Left is what was not claimed yet.
func (p Pool) Left() sdkmath.Int { return p.Amount.Sub(p.Claimed) }
