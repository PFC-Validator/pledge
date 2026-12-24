package keeper

import (
	"errors"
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

// maxClosedPools bounds how many expired pools one epoch closes. It opens one
// at most, so the rest cannot pile up.
const maxClosedPools = 10

// shareHandler sets an amount aside for each epoch, for the members to claim.
// Nothing scans the members: each claim reads one weight.
type shareHandler struct{ k *Keeper }

var _ expected.JobHandler = shareHandler{}

func sharePlan(job types.Job) (types.SharePlan, error) {
	var s types.SharePlan
	if err := pledgeway.DecodeCanonical(job.Terms.Payload, &s); err != nil {
		return s, err
	}
	return s, s.Validate()
}

func (h shareHandler) Validate(ctx sdk.Context, job types.Job) error {
	plan, err := sharePlan(job)
	if err != nil {
		return err
	}
	if err := h.k.requireLedger(ctx, job, plan.Ledger); err != nil {
		return err
	}
	clock, err := h.k.GetClock(ctx, job.Terms.Clock)
	if err != nil {
		return err
	}
	r, err := h.k.bind(ctx, job, plan.Reservation, types.Purpose_PURPOSE_POOL)
	if err != nil {
		return err
	}
	if _, err := expiry(clock, r.Expires); err != nil {
		return err
	}
	return nil
}

// expiry is a deadline as a position of the clock. A deadline in the other
// unit could come at any position.
func expiry(clock types.Clock, d pledgeway.Deadline) (int64, error) {
	if clock.Unit == types.Unit_UNIT_HEIGHT && d.Height != 0 && d.UnixTime == 0 {
		return d.Height, nil
	}
	if clock.Unit == types.Unit_UNIT_TIME && d.UnixTime != 0 && d.Height == 0 {
		return d.UnixTime, nil
	}
	return 0, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "the reservation's deadline is not in the unit of clock %s", clock.Id)
}

func (h shareHandler) Run(ctx sdk.Context, req expected.JobRequest) (expected.JobProgress, error) {
	fail := func(err error) (expected.JobProgress, error) { return expected.JobProgress{}, err }
	plan, err := sharePlan(req.Job)
	if err != nil {
		return fail(err)
	}
	clock, err := h.k.GetClock(ctx, req.Job.Terms.Clock)
	if err != nil {
		return fail(err)
	}
	position := clock.Position(ctx)
	if err := h.closeExpired(ctx, req.Job.Id, position); err != nil {
		return fail(err)
	}
	pool := types.Pool{
		Job: req.Job.Id, Epoch: req.Epoch, Ledger: plan.Ledger, Reservation: plan.Reservation, Amount: plan.Amount,
		Claimed: sdkmath.ZeroInt(), ClaimBy: position + plan.ClaimFor,
	}
	if pool.TotalWeight, err = h.k.totalBefore(ctx, plan.Ledger, req.Cutoff); err != nil {
		return fail(err)
	}
	if pool.TotalWeight.IsZero() {
		// Nobody has a share, so nothing is set aside.
		pool.Amount, pool.Closed = sdkmath.ZeroInt(), true
	} else if err := h.setAside(ctx, clock, pool); err != nil {
		return fail(err)
	}
	if err := h.k.Pools.Set(ctx, collections.Join(pool.Job, pool.Epoch), pool); err != nil {
		return fail(err)
	}
	id := types.OperationID(pool.Job, pool.Epoch)
	emit(ctx, types.EventPoolOpened, pool.Job,
		attribute(types.AttributeOperationID, id),
		attribute(types.AttributeReservation, pool.Reservation),
		attribute(types.AttributeAmount, pool.Amount.String()),
		attribute(types.AttributeTotal, pool.TotalWeight.String()))
	return expected.JobProgress{Work: 1, Done: true, Effects: []pledgeway.EffectRef{pledgeway.NewEffect(ctx, types.ModuleName, types.EffectPool, id)}}, nil
}

// setAside checks that the reservation can pay the pool besides those that are
// open, until the last claim.
func (h shareHandler) setAside(ctx sdk.Context, clock types.Clock, pool types.Pool) error {
	r, err := h.k.collateral.GetReservation(ctx, pool.Reservation)
	if err != nil {
		return err
	}
	end, err := expiry(clock, r.Expires)
	if err != nil {
		return err
	}
	if end < pool.ClaimBy {
		return errorsmod.Wrapf(pledgeway.ErrExpired, "reservation %s ends before the pool's claims do", r.Id)
	}
	owed, err := intOrZero(h.k.Outstanding.Get(ctx, pool.Job))
	if err != nil {
		return err
	}
	owed = owed.Add(pool.Amount)
	if r.Remaining.LT(owed) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "reservation %s has %s of the %s that its pools need", r.Id, r.Remaining, owed)
	}
	if err := h.k.setOwed(ctx, pool.Job, owed); err != nil {
		return err
	}
	return h.k.OpenPools.Set(ctx, collections.Join(pool.Job, pool.Epoch))
}

// closeExpired gives what nobody claimed back to later epochs. The claims of a
// job's pools end in the order of their epochs.
func (h shareHandler) closeExpired(ctx sdk.Context, job string, position int64) error {
	var expired []types.Pool
	err := h.k.OpenPools.Walk(ctx, collections.NewPrefixedPairRange[string, uint64](job), func(key epochKey) (bool, error) {
		pool, err := h.k.Pools.Get(ctx, key)
		if err != nil || pool.ClaimBy > position {
			return true, err
		}
		expired = append(expired, pool)
		return len(expired) == maxClosedPools, nil
	})
	if err != nil {
		return err
	}
	for _, pool := range expired {
		key := collections.Join(pool.Job, pool.Epoch)
		pool.Closed = true
		if err := errors.Join(h.k.Pools.Set(ctx, key, pool), h.k.OpenPools.Remove(ctx, key), h.k.settle(ctx, job, pool.Left())); err != nil {
			return err
		}
		emit(ctx, types.EventPoolClosed, job,
			attribute(types.AttributeOperationID, types.OperationID(job, pool.Epoch)),
			attribute(types.AttributeAmount, pool.Left().String()))
	}
	return nil
}

// settle lowers what a job's pools owe.
func (k *Keeper) settle(ctx sdk.Context, job string, amount sdkmath.Int) error {
	owed, err := intOrZero(k.Outstanding.Get(ctx, job))
	if err != nil {
		return err
	}
	return k.setOwed(ctx, job, owed.Sub(amount))
}

func (k *Keeper) setOwed(ctx sdk.Context, job string, owed sdkmath.Int) error {
	if owed.IsZero() {
		return k.Outstanding.Remove(ctx, job)
	}
	return k.Outstanding.Set(ctx, job, owed)
}

// Missed opens no pool. The epoch's amount stays in the reservation.
func (shareHandler) Missed(sdk.Context, expected.JobRequest) ([]pledgeway.EffectRef, error) {
	return nil, nil
}

// CanRelease refuses until the claims of the last pool are over.
func (h shareHandler) CanRelease(ctx sdk.Context, job types.Job, _ string) error {
	clock, err := h.k.GetClock(ctx, job.Terms.Clock)
	if err != nil {
		return err
	}
	owed, err := intOrZero(h.k.Outstanding.Get(ctx, job.Id))
	if err != nil || !owed.IsPositive() {
		return err
	}
	return h.k.OpenPools.Walk(ctx, collections.NewPrefixedPairRange[string, uint64](job.Id).Descending(), func(key epochKey) (bool, error) {
		pool, err := h.k.Pools.Get(ctx, key)
		if err == nil && pool.ClaimBy > clock.Position(ctx) {
			err = errorsmod.Wrapf(pledgeway.ErrState, "members can claim from epoch %d of job %s", pool.Epoch, job.Id)
		}
		return true, err
	})
}

// ClaimShare pays a member's share of an epoch, by its weight before the
// epoch's cutoff. A second claim returns the first.
func (k *Keeper) ClaimShare(ctx sdk.Context, member, job string, epoch uint64) (claim types.Claim, existing bool, err error) {
	if _, err := pledgeway.Address("member", member); err != nil {
		return claim, false, err
	}
	key := collections.Join3(job, epoch, member)
	claim, err = k.Claims.Get(ctx, key)
	if err == nil || !errors.Is(err, collections.ErrNotFound) {
		return claim, err == nil, err
	}
	j, err := k.GetJob(ctx, job)
	if err != nil {
		return claim, false, err
	}
	pool, err := k.GetPool(ctx, job, epoch)
	if err != nil {
		return claim, false, err
	}
	clock, err := k.GetClock(ctx, j.Terms.Clock)
	if err != nil {
		return claim, false, err
	}
	if pool.Closed || clock.Position(ctx) >= pool.ClaimBy {
		return claim, false, errorsmod.Wrapf(pledgeway.ErrExpired, "the claims of epoch %d of job %s", epoch, job)
	}
	_, amount, err := k.share(ctx, clock, pool, member)
	if err != nil {
		return claim, false, err
	}
	if !amount.IsPositive() {
		return claim, false, errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s has no share in epoch %d of job %s", member, epoch, job)
	}
	id := types.OperationID(job, epoch)
	err = atomically(ctx, func(ctx sdk.Context) error {
		claim = types.Claim{Job: job, Epoch: epoch, Member: member, Amount: amount, Effect: pledgeway.NewEffect(ctx, types.ModuleName, types.EffectClaim, id+"/"+member)}
		pool.Claimed = pool.Claimed.Add(amount)
		// Everything is written before the send, because a denom's send hook
		// can call back.
		if err := errors.Join(k.Claims.Set(ctx, key, claim), k.Pools.Set(ctx, collections.Join(job, epoch), pool), k.settle(ctx, job, amount)); err != nil {
			return err
		}
		if err := k.pay(ctx, j, payment{
			reservation: pool.Reservation, purpose: types.Purpose_PURPOSE_POOL, operation: "claim." + strconv.FormatUint(epoch, 10) + "." + member,
			to: member, amount: amount, signer: member,
		}); err != nil {
			return err
		}
		emit(ctx, types.EventShareClaimed, job,
			attribute(types.AttributeOperationID, id),
			attribute(types.AttributeMember, member),
			attribute(types.AttributeAmount, amount.String()))
		return nil
	})
	if err != nil {
		return types.Claim{}, false, err
	}
	return claim, false, nil
}

// share is a member's weight in a pool's snapshot and what it brings.
func (k *Keeper) share(ctx sdk.Context, clock types.Clock, pool types.Pool, member string) (weight, amount sdkmath.Int, err error) {
	cutoff, err := clock.Cutoff(pool.Epoch)
	if err != nil {
		return weight, amount, err
	}
	e, err := k.weightBefore(ctx, pool.Ledger, member, cutoff)
	if err != nil {
		return weight, amount, err
	}
	return e.Weight, pool.Share(e.Weight), nil
}
