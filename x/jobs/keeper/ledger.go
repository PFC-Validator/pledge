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
)

// CreateClock stores a clock for good.
func (k *Keeper) CreateClock(ctx sdk.Context, msg *types.MsgCreateClock) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	c := types.Clock{
		Id: msg.Id, Owner: msg.Owner, Unit: msg.Unit, Start: msg.Start, Length: msg.Length, CutoffAfter: msg.CutoffAfter,
		CreatedHeight: ctx.BlockHeight(),
	}
	if err := c.Validate(params); err != nil {
		return err
	}
	if err := k.requireNamespace(ctx, msg.Owner, c.Id); err != nil {
		return err
	}
	has, err := k.Clocks.Has(ctx, c.Id)
	if err := unused(has, err, "clock", c.Id); err != nil {
		return err
	}
	if err := k.Clocks.Set(ctx, c.Id, c); err != nil {
		return err
	}
	emit(ctx, types.EventClockCreated, c.Id)
	return nil
}

// CreateLedger opens a ledger on a clock.
func (k *Keeper) CreateLedger(ctx sdk.Context, msg *types.MsgCreateLedger) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	l := types.Ledger{Id: msg.Id, Owner: msg.Owner, Clock: msg.Clock, CreatedHeight: ctx.BlockHeight()}
	if err := l.Validate(params); err != nil {
		return err
	}
	if err := k.requireNamespace(ctx, msg.Owner, l.Id); err != nil {
		return err
	}
	if _, err := k.GetClock(ctx, l.Clock); err != nil {
		return err
	}
	has, err := k.Ledgers.Has(ctx, l.Id)
	if err := unused(has, err, "ledger", l.Id); err != nil {
		return err
	}
	if err := k.Ledgers.Set(ctx, l.Id, l); err != nil {
		return err
	}
	emit(ctx, types.EventLedgerCreated, l.Id)
	return nil
}

// SetWeights changes weights from the current position on. It returns the new
// total and the first epoch that counts it.
func (k *Keeper) SetWeights(ctx sdk.Context, owner, ledger string, weights []types.MemberWeight) (total sdkmath.Int, from uint64, err error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return total, 0, err
	}
	if len(weights) == 0 || len(weights) > int(params.MaxListLength) {
		return total, 0, errorsmod.Wrapf(pledgeway.ErrLimit, "one change has 1 to %d members", params.MaxListLength)
	}
	l, err := k.GetLedger(ctx, ledger)
	if err != nil {
		return total, 0, err
	}
	if l.Owner != owner {
		return total, 0, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own ledger %s", owner, l.Id)
	}
	clock, err := k.GetClock(ctx, l.Clock)
	if err != nil {
		return total, 0, err
	}
	seen := make(map[string]bool, len(weights))
	for _, w := range weights {
		if _, err := pledgeway.Address("member", w.Member); err != nil {
			return total, 0, err
		}
		if err := types.ValidateWeight(w.Weight); err != nil {
			return total, 0, err
		}
		if seen[w.Member] {
			return total, 0, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "member %s appears twice", w.Member)
		}
		seen[w.Member] = true
	}
	position := clock.Position(ctx)
	err = atomically(ctx, func(ctx sdk.Context) error {
		if total, err = k.totalBefore(ctx, l.Id, position+1); err != nil {
			return err
		}
		changed := false
		for _, w := range weights {
			old, err := k.weightBefore(ctx, l.Id, w.Member, position+1)
			if err != nil {
				return err
			}
			if old.Weight.Equal(w.Weight) {
				continue
			}
			total, changed = total.Sub(old.Weight).Add(w.Weight), true
			if err := k.setWeight(ctx, types.WeightEntry{Ledger: l.Id, Member: w.Member, Position: position, Weight: w.Weight}); err != nil {
				return err
			}
		}
		if !changed {
			return nil
		}
		if total.GT(types.MaxWeight) {
			return errorsmod.Wrap(pledgeway.ErrLimit, "a ledger's total is at most 2^120")
		}
		if err := k.Totals.Set(ctx, collections.Join(l.Id, position), total); err != nil {
			return err
		}
		emit(ctx, types.EventWeightsSet, l.Id,
			attribute(types.AttributePosition, strconv.FormatInt(position, 10)),
			attribute(types.AttributeEpoch, strconv.FormatUint(clock.CountsFrom(position), 10)),
			attribute(types.AttributeTotal, total.String()))
		return nil
	})
	return total, clock.CountsFrom(position), err
}

func (k *Keeper) setWeight(ctx sdk.Context, e types.WeightEntry) error {
	if err := k.Weights.Set(ctx, collections.Join3(e.Ledger, e.Member, e.Position), e.Weight); err != nil {
		return err
	}
	return k.Members.Set(ctx, collections.Join(e.Ledger, e.Member))
}

// weightBefore returns a member's weight as it stood before a position, with
// the position it was set at. A stranger has weight zero.
func (k *Keeper) weightBefore(ctx sdk.Context, ledger, member string, position int64) (types.WeightEntry, error) {
	e := types.WeightEntry{Ledger: ledger, Member: member, Weight: sdkmath.ZeroInt()}
	it, err := k.Weights.Iterate(ctx, new(collections.Range[entryKey]).
		StartInclusive(collections.Join3(ledger, member, int64(0))).EndExclusive(collections.Join3(ledger, member, position)).Descending())
	if err != nil {
		return e, err
	}
	defer it.Close()
	if !it.Valid() {
		return e, nil
	}
	entry, err := it.KeyValue()
	if err != nil {
		return e, err
	}
	e.Position, e.Weight = entry.Key.K3(), entry.Value
	return e, nil
}

func (k *Keeper) totalBefore(ctx sdk.Context, ledger string, position int64) (sdkmath.Int, error) {
	it, err := k.Totals.Iterate(ctx, new(collections.Range[totalKey]).
		StartInclusive(collections.Join(ledger, int64(0))).EndExclusive(collections.Join(ledger, position)).Descending())
	if err != nil {
		return sdkmath.Int{}, err
	}
	defer it.Close()
	if !it.Valid() {
		return sdkmath.ZeroInt(), nil
	}
	return it.Value()
}
