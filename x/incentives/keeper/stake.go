package keeper

import (
	"errors"
	"slices"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/incentives/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// settled returns a gauge and an owner's position in it with everything
// earned up to this block. The budget already counts it as owed.
func (k *Keeper) settled(ctx sdk.Context, program string, gauge uint64, owner string) (types.Program, types.Gauge, types.Position, error) {
	p, err := k.current(ctx, program)
	if err != nil {
		return p, types.Gauge{}, types.Position{}, err
	}
	g, err := k.accrued(ctx, p, gauge)
	if err != nil {
		return p, g, types.Position{}, err
	}
	pos, err := k.Positions.Get(ctx, collections.Join3(program, gauge, owner))
	if errors.Is(err, collections.ErrNotFound) {
		pos, err = types.Position{Program: program, Gauge: gauge, Owner: owner, Staked: sdkmath.ZeroInt()}, nil
		for _, s := range g.Streams {
			pos.Credits = append(pos.Credits, types.Credit{Index: s.Index, Amount: sdkmath.ZeroInt()})
		}
	}
	if err != nil {
		return p, g, pos, err
	}
	for d := range pos.Credits {
		pos.Credits[d].Settle(pos.Staked, g.Streams[d].Index)
	}
	return p, g, pos, nil
}

// store writes a gauge and a position back. A position with nothing in it is
// dropped.
func (k *Keeper) store(ctx sdk.Context, g types.Gauge, pos types.Position) error {
	if err := k.setGauge(ctx, g); err != nil {
		return err
	}
	key := collections.Join3(pos.Program, pos.Gauge, pos.Owner)
	empty := pos.Staked.IsZero()
	for _, c := range pos.Credits {
		empty = empty && c.Amount.IsZero()
	}
	if empty {
		return k.Positions.Remove(ctx, key)
	}
	return k.Positions.Set(ctx, key, pos)
}

// restake changes a stake. The divisions start afresh, because their divisor
// changes with it.
func restake(g *types.Gauge, pos *types.Position, by sdkmath.Int) {
	g.Staked, pos.Staked = g.Staked.Add(by), pos.Staked.Add(by)
	for d := range g.Streams {
		g.Streams[d].Remainder = sdkmath.ZeroInt()
	}
}

// Stake takes an LP asset in. It earns from this block on.
func (k *Keeper) Stake(ctx sdk.Context, msg *types.MsgStake) (*types.MsgStakeResponse, error) {
	owner, err := pledgeway.Address("owner", msg.Owner)
	if err != nil {
		return nil, err
	}
	if err := types.ValidateAmount(msg.Amount); err != nil {
		return nil, err
	}
	// The treasury's own liquidity may not earn the treasury's rewards.
	if treasury, err := k.custody.IsCustody(ctx, msg.Owner); err != nil {
		return nil, err
	} else if treasury || owner.Equals(types.Address()) {
		return nil, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "%s cannot earn incentives", msg.Owner)
	}
	res := new(types.MsgStakeResponse)
	return res, k.once(ctx, msg.Owner, msg.OperationId, msg, res, func(ctx sdk.Context) error {
		p, g, pos, err := k.settled(ctx, msg.Program, msg.Gauge, msg.Owner)
		if err != nil {
			return err
		}
		if p.Retired || g.Retired {
			return errorsmod.Wrapf(pledgeway.ErrState, "gauge %d of %s is retired", g.Id, p.Id)
		}
		if g.Staked.Add(msg.Amount).GT(types.MaxStaked) {
			return errorsmod.Wrapf(pledgeway.ErrLimit, "gauge %d of %s is full", g.Id, p.Id)
		}
		coins := sdk.NewCoins(sdk.NewCoin(g.LpDenom, msg.Amount))
		if err := k.receive(ctx, coins, func() error { return k.bank.SendCoins(ctx, owner, types.Address(), coins) }); err != nil {
			return err
		}
		restake(&g, &pos, msg.Amount)
		res.Staked = pos.Staked
		emit(ctx, types.EventStaked, p.Id, "operation_id", msg.OperationId, "gauge", strconv.FormatUint(g.Id, 10), "owner", msg.Owner, "amount", coins.String())
		return k.store(ctx, g, pos)
	})
}

// Unstake gives it back. No pause, retirement or lack of rewards stops it.
func (k *Keeper) Unstake(ctx sdk.Context, msg *types.MsgUnstake) (*types.MsgUnstakeResponse, error) {
	owner, err := pledgeway.Address("owner", msg.Owner)
	if err != nil {
		return nil, err
	}
	if err := types.ValidateAmount(msg.Amount); err != nil {
		return nil, err
	}
	res := new(types.MsgUnstakeResponse)
	return res, k.once(ctx, msg.Owner, msg.OperationId, msg, res, func(ctx sdk.Context) error {
		p, g, pos, err := k.settled(ctx, msg.Program, msg.Gauge, msg.Owner)
		if err != nil {
			return err
		}
		if msg.Amount.GT(pos.Staked) {
			return errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s has %s in gauge %d", msg.Owner, pos.Staked, g.Id)
		}
		restake(&g, &pos, msg.Amount.Neg())
		res.Staked = pos.Staked
		if err := k.store(ctx, g, pos); err != nil {
			return err
		}
		coins := sdk.NewCoins(sdk.NewCoin(g.LpDenom, msg.Amount))
		emit(ctx, types.EventUnstaked, p.Id, "operation_id", msg.OperationId, "gauge", strconv.FormatUint(g.Id, 10), "owner", msg.Owner, "amount", coins.String())
		return k.pay(ctx, owner, coins)
	})
}

// Claim pays what was earned, in whole units. Each unit is paid once: it
// leaves the credit in the same step.
func (k *Keeper) Claim(ctx sdk.Context, msg *types.MsgClaim) (*types.MsgClaimResponse, error) {
	owner, err := pledgeway.Address("owner", msg.Owner)
	if err != nil {
		return nil, err
	}
	res := new(types.MsgClaimResponse)
	return res, k.once(ctx, msg.Owner, msg.OperationId, msg, res, func(ctx sdk.Context) error {
		p, g, pos, err := k.settled(ctx, msg.Program, msg.Gauge, msg.Owner)
		if err != nil {
			return err
		}
		if msg.Denom != "" && !slices.Contains(p.Denoms, msg.Denom) {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%.80q is not a reward of %s", msg.Denom, p.Id)
		}
		var paid sdk.Coins
		for d, denom := range p.Denoms {
			whole := pos.Credits[d].Whole()
			if whole.IsZero() || msg.Denom != "" && msg.Denom != denom {
				continue
			}
			scaled := whole.Mul(types.Scale)
			pos.Credits[d].Amount = pos.Credits[d].Amount.Sub(scaled)
			if _, err := k.budget(ctx, p.Id, denom, func(b *types.Budget) {
				b.Owed, b.Paid = b.Owed.Sub(scaled), b.Paid.Add(whole)
			}); err != nil {
				return err
			}
			paid = append(paid, sdk.NewCoin(denom, whole))
		}
		if len(paid) == 0 {
			return errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s has no whole unit to claim", msg.Owner)
		}
		if err := k.store(ctx, g, pos); err != nil {
			return err
		}
		res.Paid = paid
		emit(ctx, types.EventClaimed, p.Id, "operation_id", msg.OperationId, "gauge", strconv.FormatUint(g.Id, 10), "owner", msg.Owner, "amount", paid.String())
		return k.pay(ctx, owner, paid)
	})
}
