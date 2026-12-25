package keeper

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/jobs/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// InitGenesis restores exported state. x/collateral must have been restored
// first, because the reservations of jobs are checked there.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	// The first payment would otherwise make an ordinary account there.
	if k.accounts.GetModuleAccount(ctx, types.ModuleName) == nil {
		return errorsmod.Wrap(sdkerrors.ErrUnknownAddress, "the module has no account")
	}
	return atomically(ctx, func(ctx sdk.Context) error {
		if err := k.Params.Set(ctx, g.Params); err != nil {
			return err
		}
		for _, c := range g.Clocks {
			if err := k.Clocks.Set(ctx, c.Id, c); err != nil {
				return err
			}
		}
		for _, l := range g.Ledgers {
			if err := k.Ledgers.Set(ctx, l.Id, l); err != nil {
				return err
			}
		}
		if err := k.importWeights(ctx, g.Weights); err != nil {
			return err
		}
		for _, j := range g.Jobs {
			if _, err := k.handler(j.Terms.Handler); err != nil {
				return err
			}
			if err := k.Jobs.Set(ctx, j.Id, j); err != nil {
				return err
			}
		}
		for _, e := range g.Executions {
			if err := k.Executions.Set(ctx, collections.Join(e.Job, e.Epoch), e); err != nil {
				return err
			}
		}
		for _, b := range g.Bindings {
			r, err := k.collateral.GetReservation(ctx, b.Reservation)
			if err != nil {
				return err
			}
			if r.Handler != expected.HandlerJobPay || r.Beneficiary != k.address.String() {
				return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "reservation %s is not for this module", r.Id)
			}
			if err := k.Bindings.Set(ctx, b.Reservation, b); err != nil {
				return err
			}
		}
		return k.importEffects(ctx, g)
	})
}

// importWeights restores the histories and adds up the totals again, which are
// kept for every position at which a ledger changed.
func (k *Keeper) importWeights(ctx sdk.Context, list []types.WeightEntry) error {
	// Sorted by ledger and position, the changes can be applied one by one.
	list = slices.Clone(list)
	slices.SortFunc(list, func(a, b types.WeightEntry) int {
		return cmp.Or(cmp.Compare(a.Ledger, b.Ledger), cmp.Compare(a.Position, b.Position), cmp.Compare(a.Member, b.Member))
	})
	for i, e := range list {
		total, err := k.totalBefore(ctx, e.Ledger, e.Position+1)
		if err != nil {
			return err
		}
		old, err := k.weightBefore(ctx, e.Ledger, e.Member, e.Position)
		if err != nil {
			return err
		}
		if err := k.setWeight(ctx, e); err != nil {
			return err
		}
		total = total.Sub(old.Weight).Add(e.Weight)
		if err := k.Totals.Set(ctx, collections.Join(e.Ledger, e.Position), total); err != nil {
			return err
		}
		last := i == len(list)-1 || list[i+1].Ledger != e.Ledger || list[i+1].Position != e.Position
		if last && total.GT(types.MaxWeight) {
			return errorsmod.Wrapf(pledgeway.ErrLimit, "the total of ledger %s", e.Ledger)
		}
	}
	return nil
}

func (k *Keeper) importEffects(ctx sdk.Context, g types.GenesisState) error {
	for _, v := range g.Votes {
		if err := k.checkVote(ctx, v); err != nil {
			return err
		}
		if err := k.Votes.Set(ctx, collections.Join(v.Job, v.Epoch), v); err != nil {
			return err
		}
	}
	for _, p := range g.Pools {
		if err := k.importPool(ctx, p); err != nil {
			return err
		}
	}
	for _, e := range g.Executions {
		if err := k.checkOutcome(ctx, e); err != nil {
			return err
		}
	}
	for _, c := range g.Claims {
		pool, err := k.GetPool(ctx, c.Job, c.Epoch)
		if err != nil {
			return err
		}
		clock, err := k.clockOf(ctx, c.Job)
		if err != nil {
			return err
		}
		_, amount, err := k.share(ctx, clock, pool, c.Member)
		if err != nil {
			return err
		}
		if !amount.Equal(c.Amount) {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s claimed %s instead of %s", c.Member, c.Amount, amount)
		}
		if err := k.Claims.Set(ctx, collections.Join3(c.Job, c.Epoch, c.Member), c); err != nil {
			return err
		}
	}
	return nil
}

// checkVote compares a vote with its job's plan and snapshot.
func (k *Keeper) checkVote(ctx sdk.Context, v types.Vote) error {
	job, err := k.GetJob(ctx, v.Job)
	if err != nil {
		return err
	}
	plan, err := votePlan(job)
	if err != nil {
		return err
	}
	clock, err := k.GetClock(ctx, job.Terms.Clock)
	if err != nil {
		return err
	}
	cutoff, err := clock.Cutoff(v.Epoch)
	if err != nil {
		return err
	}
	total, err := k.totalBefore(ctx, plan.Ledger, cutoff)
	if err != nil {
		return err
	}
	choice := plan.Choice
	if v.Fallback {
		choice = plan.FallbackChoice
	}
	if v.Choice != choice || !v.Weight.Equal(total) {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "vote %s is not the one its job casts", types.OperationID(v.Job, v.Epoch))
	}
	return nil
}

// checkOutcome requires what an epoch of this module's own handlers left.
func (k *Keeper) checkOutcome(ctx sdk.Context, e types.Execution) error {
	if e.State != types.ExecutionState_EXECUTION_STATE_SUCCEEDED {
		return nil
	}
	job, err := k.GetJob(ctx, e.Job)
	if err != nil {
		return err
	}
	has := true
	switch job.Terms.Handler {
	case expected.HandlerVote:
		has, err = k.Votes.Has(ctx, collections.Join(e.Job, e.Epoch))
	case expected.HandlerShare:
		has, err = k.Pools.Has(ctx, collections.Join(e.Job, e.Epoch))
	}
	if err == nil && !has {
		err = errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "epoch %s lacks its effect", types.OperationID(e.Job, e.Epoch))
	}
	return err
}

func (k *Keeper) clockOf(ctx sdk.Context, job string) (types.Clock, error) {
	j, err := k.GetJob(ctx, job)
	if err != nil {
		return types.Clock{}, err
	}
	return k.GetClock(ctx, j.Terms.Clock)
}

func (k *Keeper) importPool(ctx sdk.Context, p types.Pool) error {
	clock, err := k.clockOf(ctx, p.Job)
	if err != nil {
		return err
	}
	cutoff, err := clock.Cutoff(p.Epoch)
	if err != nil {
		return err
	}
	total, err := k.totalBefore(ctx, p.Ledger, cutoff)
	if err != nil {
		return err
	}
	if !total.Equal(p.TotalWeight) {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "pool %s has another total than its ledger", types.OperationID(p.Job, p.Epoch))
	}
	key := collections.Join(p.Job, p.Epoch)
	if err := k.Pools.Set(ctx, key, p); err != nil || p.Closed {
		return err
	}
	owed, err := intOrZero(k.Outstanding.Get(ctx, p.Job))
	if err != nil {
		return err
	}
	return errors.Join(k.OpenPools.Set(ctx, key), k.setOwed(ctx, p.Job, owed.Add(p.Left())))
}

func values[K, V any](ctx context.Context, m collections.Map[K, V]) ([]V, error) {
	it, err := m.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}

// ExportGenesis returns the whole state in key order. Totals, members and what
// pools owe are sums of what is in it.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	g := &types.GenesisState{}
	err := k.Weights.Walk(ctx, nil, func(key entryKey, weight sdkmath.Int) (bool, error) {
		g.Weights = append(g.Weights, types.WeightEntry{Ledger: key.K1(), Member: key.K2(), Position: key.K3(), Weight: weight})
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	for _, read := range []func() error{
		func() (err error) { g.Params, err = k.Params.Get(ctx); return },
		func() (err error) { g.Clocks, err = values(ctx, k.Clocks); return },
		func() (err error) { g.Ledgers, err = values(ctx, k.Ledgers); return },
		func() (err error) { g.Jobs, err = values(ctx, k.Jobs); return },
		func() (err error) { g.Executions, err = values(ctx, k.Executions); return },
		func() (err error) { g.Bindings, err = values(ctx, k.Bindings); return },
		func() (err error) { g.Votes, err = values(ctx, k.Votes); return },
		func() (err error) { g.Pools, err = values(ctx, k.Pools); return },
		func() (err error) { g.Claims, err = values(ctx, k.Claims); return },
	} {
		if err := read(); err != nil {
			return nil, err
		}
	}
	return g, nil
}
