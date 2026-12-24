package keeper

import (
	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/fees/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// InitGenesis checks the whole state and then loads it. x/bank must have
// loaded its balances before.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	height := ctx.BlockHeight()
	if err := k.Params.Set(ctx, g.Params); err != nil {
		return err
	}
	if err := k.LastRevision.Set(ctx, g.LastRevision); err != nil {
		return err
	}
	for i, s := range g.Schedules {
		if i < len(g.Schedules)-1 && s.EffectiveHeight > height {
			return errorsmod.Wrapf(pledgeway.ErrState, "schedule %d is replaced before it is in force at %d", s.Revision, height)
		}
		if err := k.Schedules.Set(ctx, s.Revision, s); err != nil {
			return err
		}
	}
	for _, r := range g.Receipts {
		if r.Height > height {
			return errorsmod.Wrapf(pledgeway.ErrState, "a receipt is from height %d, so the chain cannot start at %d", r.Height, height)
		}
		if err := k.Receipts.Set(ctx, collections.Join3(r.Module, r.Operation, r.Fill), r); err != nil {
			return err
		}
	}
	for _, s := range g.Series {
		if err := k.Series.Set(ctx, collections.Join(s.Module, s.Operation), s); err != nil {
			return err
		}
	}
	for _, r := range g.Reservations {
		if err := k.Reservations.Set(ctx, collections.Join(r.Charge.Module, r.Charge.Operation), r); err != nil {
			return err
		}
		if r.Held.Amount.IsPositive() {
			if err := add(ctx, k.Held, r.Held.Denom, r.Held.Amount); err != nil {
				return err
			}
		}
	}
	if err := k.Held.Walk(ctx, nil, func(denom string, _ sdkmath.Int) (bool, error) {
		return false, k.checkBacked(ctx, denom)
	}); err != nil {
		return err
	}
	for i, sums := range [][]types.PeriodAmount{g.Credits, g.Releases} {
		m := []collections.Map[periodKey, sdkmath.Int]{k.Credits, k.Releases}[i]
		for _, s := range sums {
			key := collections.Join(s.Denom, s.Period)
			if has, err := m.Has(ctx, key); err != nil {
				return err
			} else if has {
				return errorsmod.Wrapf(pledgeway.ErrConflict, "the sum of %s in period %d is repeated", s.Denom, s.Period)
			}
			if err := m.Set(ctx, key, s.Amount); err != nil {
				return err
			}
		}
	}
	if err := k.Operations.Import(ctx, g.Operations); err != nil {
		return err
	}
	return k.initAllocation(ctx, g.Allocation)
}

func (k *Keeper) initAllocation(ctx sdk.Context, a types.AllocationState) error {
	if err := k.LastPolicy.Set(ctx, a.LastRevision); err != nil {
		return err
	}
	if a.Calendar != nil {
		if err := k.Calendar.Set(ctx, *a.Calendar); err != nil {
			return err
		}
	}
	for _, p := range a.Policies {
		if err := k.Policies.Set(ctx, p.Revision, p); err != nil {
			return err
		}
	}
	for _, p := range a.Pauses {
		if p.Height > ctx.BlockHeight() {
			return errorsmod.Wrapf(pledgeway.ErrState, "a pause is from height %d, so the chain cannot start at %d", p.Height, ctx.BlockHeight())
		}
		if err := k.Pauses.Set(ctx, p.Height, p.Paused); err != nil {
			return err
		}
	}
	for _, c := range a.Closes {
		if err := checkID(c); err != nil {
			return err
		}
		if c.Height > ctx.BlockHeight() {
			return errorsmod.Wrapf(pledgeway.ErrState, "period %d was closed at height %d, so the chain cannot start at %d", c.Period, c.Height, ctx.BlockHeight())
		}
		policy, found, err := k.policyFor(ctx, c.Period)
		if err != nil {
			return err
		}
		if !found || policy.Revision != c.PolicyRevision {
			return errorsmod.Wrapf(pledgeway.ErrState, "period %d was closed under another policy", c.Period)
		}
		if err := k.Closes.Set(ctx, c.Period, c); err != nil {
			return err
		}
		for _, e := range c.Entries {
			if err := k.drift(ctx, policy, e); err != nil {
				return err
			}
		}
	}
	for _, w := range a.Awards {
		if err := k.Awards.Set(ctx, collections.Join3(w.Period, w.Denom, int32(w.Leg)), w); err != nil {
			return err
		}
		if err := add(ctx, k.OpenAwards, w.Denom, w.Open()); err != nil {
			return err
		}
	}
	return nil
}

func values[K, V any](ctx sdk.Context, m collections.Map[K, V]) ([]V, error) {
	it, err := m.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}

// ExportGenesis returns the whole state.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	g := &types.GenesisState{}
	var err error
	if g.Params, err = k.Params.Get(ctx); err != nil {
		return nil, err
	}
	if g.LastRevision, _, err = item(ctx, k.LastRevision); err != nil {
		return nil, err
	}
	if g.Schedules, err = values(ctx, k.Schedules); err != nil {
		return nil, err
	}
	if g.Receipts, err = values(ctx, k.Receipts); err != nil {
		return nil, err
	}
	if g.Series, err = values(ctx, k.Series); err != nil {
		return nil, err
	}
	if g.Reservations, err = values(ctx, k.Reservations); err != nil {
		return nil, err
	}
	if g.Operations, err = k.Operations.Export(ctx); err != nil {
		return nil, err
	}
	sums := func(m collections.Map[periodKey, sdkmath.Int]) (out []types.PeriodAmount, err error) {
		err = m.Walk(ctx, nil, func(key periodKey, v sdkmath.Int) (bool, error) {
			out = append(out, types.PeriodAmount{Denom: key.K1(), Period: key.K2(), Amount: v})
			return false, nil
		})
		return out, err
	}
	if g.Credits, err = sums(k.Credits); err != nil {
		return nil, err
	}
	if g.Releases, err = sums(k.Releases); err != nil {
		return nil, err
	}
	a := &g.Allocation
	if a.LastRevision, _, err = item(ctx, k.LastPolicy); err != nil {
		return nil, err
	}
	calendar, set, err := item(ctx, k.Calendar)
	if err != nil {
		return nil, err
	}
	if set {
		a.Calendar = &calendar
	}
	if a.Policies, err = values(ctx, k.Policies); err != nil {
		return nil, err
	}
	if a.Closes, err = values(ctx, k.Closes); err != nil {
		return nil, err
	}
	if a.Awards, err = values(ctx, k.Awards); err != nil {
		return nil, err
	}
	err = k.Pauses.Walk(ctx, nil, func(height int64, paused bool) (bool, error) {
		a.Pauses = append(a.Pauses, types.Pause{Height: height, Paused: paused})
		return false, nil
	})
	return g, err
}
