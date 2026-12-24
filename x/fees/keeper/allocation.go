package keeper

import (
	"bytes"
	"errors"
	"slices"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/fees/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// currentPeriod returns the period of this block, or false before the first.
func (k *Keeper) currentPeriod(ctx sdk.Context) (uint64, bool, error) {
	calendar, set, err := item(ctx, k.Calendar)
	if err != nil || !set {
		return 0, false, err
	}
	period, open := calendar.Period(ctx.BlockHeight())
	return period, open, nil
}

// nextPeriod is the period after the last closed one.
func (k *Keeper) nextPeriod(ctx sdk.Context) (next uint64, last types.Close, err error) {
	last, found, err := latest(ctx, k.Closes, func(types.Close) bool { return true })
	if err != nil || !found {
		return 0, last, err
	}
	return last.Period + 1, last, nil
}

// policyFor returns the policy a period runs under.
func (k *Keeper) policyFor(ctx sdk.Context, period uint64) (types.AllocationPolicy, bool, error) {
	return latest(ctx, k.Policies, func(p types.AllocationPolicy) bool { return p.FirstPeriod <= period })
}

// policies returns the calendar, the policy in force and the pending one. A
// policy is in force from its first period, and pending before.
func (k *Keeper) policies(ctx sdk.Context) (calendar *types.Calendar, active, pending *types.AllocationPolicy, err error) {
	c, set, err := item(ctx, k.Calendar)
	if err != nil || !set {
		return nil, nil, nil, err
	}
	last, found, err := latest(ctx, k.Policies, func(types.AllocationPolicy) bool { return true })
	if err != nil || !found {
		return &c, nil, nil, err
	}
	period, open := c.Period(ctx.BlockHeight())
	if open && last.FirstPeriod <= period {
		return &c, &last, nil, nil
	}
	if open {
		before, found, err := k.policyFor(ctx, period)
		if err != nil {
			return nil, nil, nil, err
		}
		if found {
			return &c, &before, &last, nil
		}
	}
	return &c, nil, &last, nil
}

// SetPolicy stores the next allocation policy. The first one brings the
// calendar.
func (k *Keeper) SetPolicy(ctx sdk.Context, p types.AllocationPolicy, first *types.Calendar) (uint64, error) {
	calendar, active, pending, err := k.policies(ctx)
	if err != nil {
		return 0, err
	}
	if pending != nil {
		return 0, errorsmod.Wrapf(pledgeway.ErrState, "policy %d is pending: cancel it first", pending.Revision)
	}
	notice, predecessor, install := p.NoticeBlocks, uint64(0), active == nil
	if install {
		if calendar != nil && first != nil {
			return 0, errorsmod.Wrap(pledgeway.ErrState, "the calendar is set already")
		}
		if calendar == nil {
			if first == nil {
				return 0, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "the first policy needs a calendar")
			}
			calendar = first
		}
		if err := calendar.Validate(); err != nil {
			return 0, err
		}
		if calendar.AnchorHeight <= ctx.BlockHeight() || p.FirstPeriod != 0 {
			return 0, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "the first policy starts with period 0, in the future")
		}
	} else {
		notice, predecessor = active.NoticeBlocks, active.Revision
		if first != nil {
			return 0, errorsmod.Wrap(pledgeway.ErrState, "the calendar never changes")
		}
	}
	if p.Predecessor != predecessor {
		return 0, errorsmod.Wrapf(pledgeway.ErrConflict, "policy %d is in force, not %d", predecessor, p.Predecessor)
	}
	last, _, err := item(ctx, k.LastPolicy)
	if err != nil {
		return 0, err
	}
	if p.Revision, err = types.NextRevision(last); err != nil {
		return 0, err
	}
	if err := p.Validate(); err != nil {
		return 0, err
	}
	start, err := calendar.Start(p.FirstPeriod)
	if err != nil {
		return 0, err
	}
	if start < ctx.BlockHeight()+int64(notice) {
		return 0, errorsmod.Wrapf(pledgeway.ErrExpired, "period %d starts at %d, which is less than %d blocks away", p.FirstPeriod, start, notice)
	}
	if install {
		if err := k.Calendar.Set(ctx, *calendar); err != nil {
			return 0, err
		}
	}
	if err := k.Policies.Set(ctx, p.Revision, p); err != nil {
		return 0, err
	}
	if err := k.LastPolicy.Set(ctx, p.Revision); err != nil {
		return 0, err
	}
	emit(ctx, "AllocationPolicySet", decimal(p.Revision), number("first_period", p.FirstPeriod), number("start_height", start), text("reference", p.Reference))
	return p.Revision, nil
}

// CancelPolicy removes the pending policy. Before the first period that takes
// the calendar with it.
func (k *Keeper) CancelPolicy(ctx sdk.Context, revision uint64) error {
	_, active, pending, err := k.policies(ctx)
	if err != nil {
		return err
	}
	if pending == nil || pending.Revision != revision {
		return errorsmod.Wrapf(pledgeway.ErrState, "policy %d is not pending", revision)
	}
	if active == nil {
		if err := k.Calendar.Remove(ctx); err != nil {
			return err
		}
	}
	emit(ctx, "AllocationPolicyCancelled", decimal(revision))
	return k.Policies.Remove(ctx, revision)
}

// pausedAt reports whether the allocation was paused after a block.
func (k *Keeper) pausedAt(ctx sdk.Context, height int64) (paused bool, err error) {
	err = k.Pauses.Walk(ctx, new(collections.Range[int64]).EndInclusive(height).Descending(), func(_ int64, v bool) (bool, error) {
		paused = v
		return true, nil
	})
	return paused, err
}

// SetPaused records a pause for the cutoffs from this block on. The guardian
// can only stop.
func (k *Keeper) SetPaused(ctx sdk.Context, signer string, paused bool) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if !paused || signer != params.Guardian {
		if err := k.authorize(signer); err != nil {
			return err
		}
	}
	now, err := k.pausedAt(ctx, ctx.BlockHeight())
	if err != nil || now == paused {
		return err
	}
	name := "AllocationResumed"
	if paused {
		name = "AllocationPaused"
	}
	emit(ctx, name, "allocation", text("signer", signer))
	return k.Pauses.Set(ctx, ctx.BlockHeight(), paused)
}

// Close seals the next period. It moves no funds.
func (k *Keeper) Close(ctx sdk.Context, msg types.MsgClosePeriod) (types.Close, error) {
	msg.Authority = ""
	b, err := pledgeway.SigningBytes(pledgeway.FeeCloseDomain, &msg)
	if err != nil {
		return types.Close{}, err
	}
	digest := pledgeway.Hash(b)
	if old, found, err := find(ctx, k.Closes, msg.Period); err != nil {
		return types.Close{}, err
	} else if found {
		if !bytes.Equal(old.RequestDigest, digest) {
			return types.Close{}, errorsmod.Wrapf(pledgeway.ErrConflict, "period %d is closed on another statement", msg.Period)
		}
		return old, nil
	}
	next, last, err := k.nextPeriod(ctx)
	if err != nil {
		return types.Close{}, err
	}
	if msg.Period != next || msg.PreviousId != last.Id {
		return types.Close{}, errorsmod.Wrapf(pledgeway.ErrConflict, "the next close is of period %d after %q", next, last.Id)
	}
	if len(msg.SourceDigest) != 32 {
		return types.Close{}, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "source_digest must be a SHA-256")
	}
	if msg.Reference == "" || len(msg.Reference) > 256 || len(msg.Statements) > types.MaxStatements {
		return types.Close{}, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "a close needs a reference and at most %d statements", types.MaxStatements)
	}
	calendar, set, err := item(ctx, k.Calendar)
	if err != nil {
		return types.Close{}, err
	}
	if !set {
		return types.Close{}, errorsmod.Wrap(pledgeway.ErrState, "there is no allocation policy")
	}
	end, err := calendar.Start(msg.Period + 1)
	if err != nil {
		return types.Close{}, err
	}
	if ctx.BlockHeight() < end {
		return types.Close{}, errorsmod.Wrapf(pledgeway.ErrState, "period %d ends before height %d", msg.Period, end)
	}
	policy, found, err := k.policyFor(ctx, msg.Period)
	if err != nil {
		return types.Close{}, err
	}
	if !found {
		return types.Close{}, errorsmod.Wrapf(pledgeway.ErrState, "period %d has no policy", msg.Period)
	}
	c := types.Close{Period: msg.Period, PreviousId: last.Id, PolicyRevision: policy.Revision, Height: ctx.BlockHeight(),
		SourceDigest: msg.SourceDigest, Reference: msg.Reference, RequestDigest: digest}
	if c.Paused, err = k.pausedAt(ctx, end-1); err != nil {
		return types.Close{}, err
	}
	if err := k.computeEntries(ctx, &c, policy, last, msg.Statements); err != nil {
		return types.Close{}, err
	}
	if b, err = pledgeway.SigningBytes(pledgeway.FeeCloseDomain, &c); err != nil {
		return types.Close{}, err
	}
	c.Id = pledgeway.HashHex(b)
	return c, k.seal(ctx, c, policy)
}

// checkID repeats the hash of a sealed close.
func checkID(c types.Close) error {
	id := c.Id
	c.Id = ""
	b, err := pledgeway.SigningBytes(pledgeway.FeeCloseDomain, &c)
	if err != nil {
		return err
	}
	if pledgeway.HashHex(b) != id {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "the close of period %d does not match its ID", c.Period)
	}
	return nil
}

func (k *Keeper) computeEntries(ctx sdk.Context, c *types.Close, policy types.AllocationPolicy, last types.Close, statements []types.Statement) error {
	inputs, err := k.inputs(ctx, c.Period, last)
	if err != nil {
		return err
	}
	for i, s := range statements {
		if err := s.Validate(); err != nil {
			return err
		}
		if i > 0 && s.Denom <= statements[i-1].Denom {
			return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "the statements are repeated or out of order")
		}
		in, known := inputs[s.Denom]
		if !known {
			zero := sdkmath.ZeroInt()
			in = types.Inputs{Carry: zero, Fees: zero, Releases: zero, OpenAwards: zero}
		}
		delete(inputs, s.Denom)
		limit := policy.Limit(s.Denom)
		entry, below, err := types.Compute(s, in, limit)
		if err != nil {
			return err
		}
		if below {
			c.BelowFloor = append(c.BelowFloor, s.Denom)
		}
		c.Entries = append(c.Entries, entry)
	}
	for _, l := range policy.Limits {
		if !slices.ContainsFunc(statements, func(s types.Statement) bool { return s.Denom == l.Denom }) {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s has a limit and no statement", l.Denom)
		}
	}
	if len(inputs) > 0 {
		missing := make([]string, 0, len(inputs))
		for denom := range inputs {
			missing = append(missing, denom)
		}
		slices.Sort(missing)
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s has revenue, a carry or an award and no statement", missing[0])
	}
	if !c.Paused && len(c.BelowFloor) == 0 {
		for i := range c.Entries {
			c.Entries[i].Allot(policy)
		}
	}
	return nil
}

// inputs collects what the chain knows about each denom at the cutoff of a
// period. The period may be closed much later: what happened since then is
// left out.
func (k *Keeper) inputs(ctx sdk.Context, period uint64, last types.Close) (map[string]types.Inputs, error) {
	out := map[string]types.Inputs{}
	change := func(denom string, do func(*types.Inputs)) {
		in, ok := out[denom]
		if !ok {
			zero := sdkmath.ZeroInt()
			in = types.Inputs{Carry: zero, Fees: zero, Releases: zero, OpenAwards: zero}
		}
		do(&in)
		out[denom] = in
	}
	for _, e := range last.Entries {
		if !e.Carry.IsZero() {
			change(e.Statement.Denom, func(in *types.Inputs) { in.Carry = e.Carry })
		}
	}
	if err := k.Credits.Walk(ctx, nil, func(key periodKey, v sdkmath.Int) (bool, error) {
		if key.K2() == period {
			change(key.K1(), func(in *types.Inputs) { in.Fees = v })
		}
		return false, nil
	}); err != nil {
		return nil, err
	}
	if err := k.OpenAwards.Walk(ctx, nil, func(denom string, v sdkmath.Int) (bool, error) {
		change(denom, func(in *types.Inputs) { in.OpenAwards = in.OpenAwards.Add(v) })
		return false, nil
	}); err != nil {
		return nil, err
	}
	err := k.Releases.Walk(ctx, nil, func(key periodKey, v sdkmath.Int) (bool, error) {
		change(key.K1(), func(in *types.Inputs) {
			if key.K2() == period {
				in.Releases = v
			} else {
				// Released after the cutoff, so it was still open then.
				in.OpenAwards = in.OpenAwards.Add(v)
			}
		})
		return false, nil
	})
	return out, err
}

// seal stores a close, its awards and the rounding, and drops the sums that
// it used up.
func (k *Keeper) seal(ctx sdk.Context, c types.Close, policy types.AllocationPolicy) error {
	if err := k.Closes.Set(ctx, c.Period, c); err != nil {
		return err
	}
	for _, e := range c.Entries {
		denom := e.Statement.Denom
		if err := k.Credits.Remove(ctx, collections.Join(denom, c.Period)); err != nil {
			return err
		}
		if err := k.Releases.Remove(ctx, collections.Join(denom, c.Period)); err != nil {
			return err
		}
		if e.Budget.IsZero() {
			continue
		}
		for _, leg := range types.AwardLegs {
			if v := e.Amount(leg); v.IsPositive() {
				a := types.Award{Period: c.Period, Denom: denom, Leg: leg, Amount: v, Released: sdkmath.ZeroInt()}
				if err := k.Awards.Set(ctx, collections.Join3(c.Period, denom, int32(leg)), a); err != nil {
					return err
				}
			}
		}
		if err := add(ctx, k.OpenAwards, denom, e.Budget); err != nil {
			return err
		}
		if err := k.drift(ctx, policy, e); err != nil {
			return err
		}
	}
	emit(ctx, "RevenuePeriodClosed", decimal(c.Period), text("close_id", c.Id), number("policy_revision", c.PolicyRevision), text("reference", c.Reference))
	return nil
}

// drift adds up how far the rounding is from the exact shares.
func (k *Keeper) drift(ctx sdk.Context, p types.AllocationPolicy, e types.CloseEntry) error {
	reserve := e.Amount(types.Leg_LEG_RESERVE)
	parts := uint64(p.BtcParts) + uint64(p.UsdParts)
	for _, l := range []struct {
		leg             types.Leg
		parent          sdkmath.Int
		weight, divisor uint64
	}{
		{types.Leg_LEG_BURN, e.Budget, uint64(p.BurnBps), types.Bps},
		{types.Leg_LEG_POL, e.Budget, uint64(p.PolBps), types.Bps},
		{types.Leg_LEG_RESERVE, e.Budget, uint64(p.ReserveBps), types.Bps},
		{types.Leg_LEG_BTC, reserve, uint64(p.BtcParts), parts},
		{types.Leg_LEG_USD, reserve, uint64(p.UsdParts), parts},
	} {
		if l.divisor == 0 || !l.parent.IsPositive() {
			continue
		}
		key := collections.Join3(p.Revision, e.Statement.Denom, int32(l.leg))
		d, found, err := find(ctx, k.Drifts, key)
		if err != nil {
			return err
		}
		if !found {
			d = types.Drift{Revision: p.Revision, Denom: e.Statement.Denom, Leg: l.leg, Assigned: sdkmath.ZeroInt(), Target: sdkmath.ZeroInt(), Divisor: l.divisor}
		}
		d.Assigned = d.Assigned.Add(e.Amount(l.leg))
		d.Target = d.Target.Add(l.parent.Mul(sdkmath.NewIntFromUint64(l.weight)))
		if err := k.Drifts.Set(ctx, key, d); err != nil {
			return err
		}
		if d.Exceeds(p.DriftAlert) {
			emit(ctx, "AllocationDrift", decimal(p.Revision), text("denom", d.Denom), text("leg", d.Leg.String()),
				text("assigned", d.Assigned.String()), text("target", d.Target.String()), number("divisor", d.Divisor))
		}
	}
	return nil
}

// Release gives a part of an award back. It counts as a release of the
// current period, and as an open award at every cutoff before.
func (k *Keeper) Release(ctx sdk.Context, msg types.MsgReleaseAward) (open sdkmath.Int, err error) {
	if err := types.CheckAmount("amount", msg.Amount); err != nil {
		return open, err
	}
	key := collections.Join3(msg.Period, msg.Denom, int32(msg.Leg))
	a, err := k.Awards.Get(ctx, key)
	if errors.Is(err, collections.ErrNotFound) {
		return open, errorsmod.Wrapf(pledgeway.ErrNotFound, "award %s of %.80q in period %d", msg.Leg, msg.Denom, msg.Period)
	}
	if err != nil {
		return open, err
	}
	if !msg.Amount.IsPositive() || msg.Amount.GT(a.Open()) {
		return open, errorsmod.Wrapf(pledgeway.ErrInsufficient, "the award has %s left", a.Open())
	}
	period, started, err := k.currentPeriod(ctx)
	if err != nil {
		return open, err
	}
	if !started {
		return open, errorsmod.Wrap(sdkerrors.ErrLogic, "an award exists before the first period")
	}
	a.Released = a.Released.Add(msg.Amount)
	if err := k.Awards.Set(ctx, key, a); err != nil {
		return open, err
	}
	if err := add(ctx, k.OpenAwards, a.Denom, msg.Amount.Neg()); err != nil {
		return open, err
	}
	if err := add(ctx, k.Releases, collections.Join(a.Denom, period), msg.Amount); err != nil {
		return open, err
	}
	emit(ctx, "AwardReleased", awardID(a), text("operation_id", msg.OperationId), text("amount", msg.Amount.String()), text("open", a.Open().String()))
	return a.Open(), nil
}

func awardID(a types.Award) string {
	return decimal(a.Period) + "/" + a.Denom + "/" + a.Leg.String()
}
