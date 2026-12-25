package keeper

import (
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/jobs/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// voteHandler records one vote for each epoch, with the ledger's whole weight
// at the cutoff. The ballot box is local: no venue hears of the vote.
type voteHandler struct{ k *Keeper }

var _ expected.JobHandler = voteHandler{}

func votePlan(job types.Job) (types.VotePlan, error) {
	var v types.VotePlan
	if err := pledgeway.DecodeCanonical(job.Terms.Payload, &v); err != nil {
		return v, err
	}
	return v, v.Validate(types.Ceilings())
}

// requireLedger checks that a job's ledger is on the job's clock, whose
// cutoffs are its snapshots.
func (k *Keeper) requireLedger(ctx sdk.Context, job types.Job, ledger string) error {
	l, err := k.GetLedger(ctx, ledger)
	if err == nil && l.Clock != job.Terms.Clock {
		err = errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "ledger %s is on clock %s", l.Id, l.Clock)
	}
	return err
}

func (h voteHandler) Validate(ctx sdk.Context, job types.Job) error {
	plan, err := votePlan(job)
	if err != nil {
		return err
	}
	return h.k.requireLedger(ctx, job, plan.Ledger)
}

func (h voteHandler) Run(ctx sdk.Context, req expected.JobRequest) (expected.JobProgress, error) {
	effects, err := h.cast(ctx, req, false)
	return expected.JobProgress{Work: 1, Done: true, Effects: effects}, err
}

func (h voteHandler) Missed(ctx sdk.Context, req expected.JobRequest) ([]pledgeway.EffectRef, error) {
	return h.cast(ctx, req, true)
}

func (h voteHandler) cast(ctx sdk.Context, req expected.JobRequest, fallback bool) ([]pledgeway.EffectRef, error) {
	plan, err := votePlan(req.Job)
	if err != nil {
		return nil, err
	}
	key := collections.Join(req.Job.Id, req.Epoch)
	id := types.OperationID(req.Job.Id, req.Epoch)
	has, err := h.k.Votes.Has(ctx, key)
	if err := unused(has, err, "vote", id); err != nil {
		return nil, err
	}
	v := types.Vote{Job: req.Job.Id, Epoch: req.Epoch, Choice: plan.Choice, Weight: sdkmath.Int{}, Fallback: fallback, Height: ctx.BlockHeight()}
	if fallback {
		v.Choice = plan.FallbackChoice
	}
	if v.Weight, err = h.k.totalBefore(ctx, plan.Ledger, req.Cutoff); err != nil {
		return nil, err
	}
	if err := h.k.Votes.Set(ctx, key, v); err != nil {
		return nil, err
	}
	emit(ctx, types.EventVoteRecorded, req.Job.Id,
		attribute(types.AttributeOperationID, id),
		attribute(types.AttributeChoice, v.Choice),
		attribute(types.AttributeTotal, v.Weight.String()),
		attribute(types.AttributeFallback, strconv.FormatBool(fallback)))
	return []pledgeway.EffectRef{pledgeway.NewEffect(ctx, types.ModuleName, types.EffectVote, id)}, nil
}

func (voteHandler) CanRelease(sdk.Context, types.Job, string) error { return nil }
