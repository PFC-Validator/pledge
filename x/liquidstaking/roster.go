package liquidstaking

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
)

func (m AppModule) eligibleValidator(ctx sdk.Context, addr sdk.ValAddress) (stakingtypes.Validator, error) {
	v, err := m.staking.GetValidator(ctx, addr)
	if err != nil {
		return v, err
	}
	if !v.IsBonded() || v.Jailed || v.InvalidExRate() {
		return v, fmt.Errorf("validator %s cannot accept stake", addr)
	}
	return v, nil
}

func (m AppModule) AddValidator(goCtx context.Context, msg *MsgAddValidator) (*MsgAddValidatorResponse, error) {
	if msg.Authority != m.authority {
		return nil, govtypes.ErrInvalidSigner
	}
	ctx := sdk.UnwrapSDKContext(goCtx)
	p, err := m.params(ctx)
	if err != nil {
		return nil, err
	}
	if len(p.Targets) == 0 && !m.bank.GetSupply(ctx, ReceiptDenom).IsZero() {
		return nil, errors.New("receipt denom already has a supply")
	}
	next := append(slices.Clone(p.Targets), ValidatorWeight{Validator: msg.Validator, Weight: msg.Weight})
	addr, err := sdk.ValAddressFromBech32(msg.Validator)
	if err != nil {
		return nil, err
	}
	if _, err := m.eligibleValidator(ctx, addr); err != nil {
		return nil, err
	}
	if err := m.changeRoster(ctx, p, next); err != nil {
		return nil, err
	}
	return &MsgAddValidatorResponse{}, nil
}

func (m AppModule) RemoveValidator(goCtx context.Context, msg *MsgRemoveValidator) (*MsgRemoveValidatorResponse, error) {
	if msg.Authority != m.authority {
		return nil, govtypes.ErrInvalidSigner
	}
	ctx := sdk.UnwrapSDKContext(goCtx)
	p, err := m.params(ctx)
	if err != nil {
		return nil, err
	}
	index := slices.IndexFunc(p.Targets, func(t ValidatorWeight) bool { return t.Validator == msg.Validator })
	if index == -1 {
		return nil, errors.New("validator is not on the roster")
	}
	next := slices.Delete(slices.Clone(p.Targets), index, index+1)
	if err := m.changeRoster(ctx, p, next); err != nil {
		return nil, err
	}
	return &MsgRemoveValidatorResponse{}, nil
}

func (m AppModule) changeRoster(ctx sdk.Context, prev Params, next []ValidatorWeight) error {
	p := Params{Enabled: prev.Enabled && len(next) > 0, Targets: next}
	targets, err := validatedTargets(p)
	if err != nil {
		return err
	}
	cache, commit := ctx.CacheContext()
	pool := authtypes.NewModuleAddress(ModuleName)
	if len(targets) == 0 {
		// Only an empty pool can discard its last target.
		addr, err := sdk.ValAddressFromBech32(prev.Targets[0].Validator)
		if err != nil {
			return err
		}
		_, err = m.staking.GetDelegation(cache, pool, addr)
		if err == nil || !m.bank.GetSupply(cache, ReceiptDenom).IsZero() {
			return errors.New("add another target before removing the last funded validator")
		}
		if !errors.Is(err, stakingtypes.ErrNoDelegation) {
			return err
		}
	} else if err := m.rebalance(cache, pool, prev.Targets, targets); err != nil {
		return err
	}
	if err := m.saveParams(cache, paramsFromTargets(p.Enabled, targets)); err != nil {
		return err
	}
	commit()
	return nil
}

type adjustment struct {
	addr   sdk.ValAddress
	amount math.Int
	exit   bool
}

// Reconcile existing positions and native rewards in the same cache as the roster change.
// Only the old and new rosters are visited. Iterate in address order for consensus.
func (m AppModule) rebalance(ctx sdk.Context, pool sdk.AccAddress, previous []ValidatorWeight, next []Target) error {
	withdraw, err := m.distr.GetDelegatorWithdrawAddr(ctx, pool)
	if err != nil {
		return err
	}
	if !bytes.Equal(withdraw, pool) {
		return errors.New("pool withdrawal address changed")
	}
	denom, err := m.staking.BondDenom(ctx)
	if err != nil {
		return err
	}
	keeper, err := NewKeeper(m.bank, m.staking, m.distr, next)
	if err != nil {
		return err
	}
	members := make(map[string]bool, len(next))
	var addresses []sdk.ValAddress
	for _, t := range keeper.targets {
		members[string(t.Validator)] = true
		addresses = append(addresses, t.Validator)
	}
	for _, t := range previous {
		addr, err := sdk.ValAddressFromBech32(t.Validator)
		if err != nil {
			return err
		}
		if !members[string(addr)] {
			addresses = append(addresses, addr)
		}
	}
	slices.SortFunc(addresses, func(a, b sdk.ValAddress) int { return bytes.Compare(a, b) })
	current := make(map[string]math.Int, len(addresses))
	rewards, total := math.ZeroInt(), math.ZeroInt()
	for _, addr := range addresses {
		current[string(addr)] = math.ZeroInt()
		d, err := m.staking.GetDelegation(ctx, pool, addr)
		if errors.Is(err, stakingtypes.ErrNoDelegation) {
			continue
		}
		if err != nil {
			return err
		}
		v, err := m.staking.GetValidator(ctx, addr)
		if err != nil {
			return err
		}
		amount := v.TokensFromShares(d.Shares).TruncateInt()
		coins, err := m.distr.WithdrawDelegationRewards(ctx, pool, addr)
		if err != nil {
			return err
		}
		rewards = rewards.Add(coins.AmountOf(denom))
		current[string(addr)] = amount
		total = total.Add(amount)
		// A fully slashed or sub-unit exit cannot create an SDK redelegation entry.
		// Burn only shares that the staking keeper values at zero base units.
		if !members[string(addr)] && amount.IsZero() {
			released, err := m.staking.Unbond(ctx, pool, addr, d.Shares)
			if err != nil {
				return err
			}
			if !released.IsZero() {
				return errors.New("unexpected nonzero dust exit")
			}
		}
	}
	goals := make(map[string]math.Int, len(next))
	for i, amount := range keeper.allocate(total.Add(rewards)) {
		goals[string(keeper.targets[i].Validator)] = amount
	}
	var donors, receivers []adjustment
	for _, addr := range addresses {
		goal, active := goals[string(addr)]
		if !active {
			goal = math.ZeroInt()
		}
		diff := current[string(addr)].Sub(goal)
		if diff.IsPositive() {
			donors = append(donors, adjustment{addr: addr, amount: diff, exit: !active})
		}
		if diff.IsNegative() {
			receivers = append(receivers, adjustment{addr: addr, amount: diff.Neg()})
		}
	}
	donor := 0
	for _, r := range receivers {
		v, err := m.eligibleValidator(ctx, r.addr)
		if err != nil {
			return err
		}
		// Fill deficits with attributable rewards first, leaving unsolicited coins alone.
		cash := math.MinInt(r.amount, rewards)
		if cash.IsPositive() {
			if _, err := m.staking.Delegate(ctx, pool, cash, stakingtypes.Unbonded, v, true); err != nil {
				return err
			}
			rewards = rewards.Sub(cash)
			r.amount = r.amount.Sub(cash)
		}
		for r.amount.IsPositive() {
			if donor == len(donors) {
				return errors.New("inconsistent rebalance budget")
			}
			d := &donors[donor]
			move := math.MinInt(d.amount, r.amount)
			if err := m.moveStake(ctx, pool, d.addr, r.addr, move, d.exit && move.Equal(d.amount)); err != nil {
				return err
			}
			r.amount = r.amount.Sub(move)
			d.amount = d.amount.Sub(move)
			if d.amount.IsZero() {
				donor++
			}
		}
	}
	return nil
}

// Use native share conversion and redelegation so cooldowns, entry limits and slashing follow staking.
func (m AppModule) moveStake(ctx sdk.Context, pool sdk.AccAddress, src, dst sdk.ValAddress, amount math.Int, exit bool) error {
	d, err := m.staking.GetDelegation(ctx, pool, src)
	if err != nil {
		return err
	}
	shares := d.Shares
	if !exit {
		shares, err = m.staking.ValidateUnbondAmount(ctx, pool, src, amount)
		if err != nil {
			return err
		}
		// SDK conversion can round a share fraction down and deliver one base unit too few.
		v, err := m.staking.GetValidator(ctx, src)
		if err != nil {
			return err
		}
		if v.TokensFromShares(shares).TruncateInt().LT(amount) && shares.LT(d.Shares) {
			shares = shares.Add(math.LegacySmallestDec())
		}
	}
	_, err = m.staking.BeginRedelegation(ctx, pool, src, dst, shares)
	return err
}
