package keeper

import (
	"slices"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/incentives/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	scoringtypes "github.com/terra-money/core/v2/x/scoring/types"
)

// CreateProgram opens a program without a budget.
func (k *Keeper) CreateProgram(ctx sdk.Context, msg *types.MsgCreateProgram) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	p := types.Program{
		Id: msg.Id, Owner: msg.Owner, Admin: msg.Admin, Denoms: msg.Denoms, ReturnTo: msg.ReturnTo,
		StartHeight: msg.StartHeight, EpochBlocks: msg.EpochBlocks, Epochs: msg.Epochs, NoticeBlocks: msg.NoticeBlocks, NextGauge: 1,
	}
	if err := p.Validate(params); err != nil {
		return err
	}
	if p.StartHeight <= ctx.BlockHeight() {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "start_height must be in the future")
	}
	// Otherwise what is left of the budget could never come back.
	if p.ReturnTo != "" && k.bank.BlockedAddr(sdk.MustAccAddressFromBech32(p.ReturnTo)) {
		return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "%s is not allowed to receive funds", p.ReturnTo)
	}
	owner, err := k.policy.NamespaceOwner(ctx, pledgeway.Namespace(p.Id))
	if err != nil {
		return err
	}
	if owner.String() != p.Owner {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own namespace %s", p.Owner, pledgeway.Namespace(p.Id))
	}
	if taken, err := k.Programs.Has(ctx, p.Id); err != nil {
		return err
	} else if taken {
		return errorsmod.Wrapf(pledgeway.ErrConflict, "incentive program %s", p.Id)
	}
	emit(ctx, types.EventProgramCreated, p.Id, "owner", p.Owner, "admin", p.Admin)
	return k.Programs.Set(ctx, p.Id, p)
}

// change runs do on a current program that the owner controls and stores it.
func (k *Keeper) change(ctx sdk.Context, id, signer string, do func(sdk.Context, *types.Program) error) error {
	return atomic(ctx, func(ctx sdk.Context) error {
		p, err := k.current(ctx, id)
		if err != nil {
			return err
		}
		if signer != p.Owner {
			return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own program %s", signer, id)
		}
		if p.Retired {
			return errorsmod.Wrapf(pledgeway.ErrState, "program %s is retired", id)
		}
		if err := do(ctx, &p); err != nil {
			return err
		}
		return k.Programs.Set(ctx, id, p)
	})
}

// AddGauge opens a gauge.
func (k *Keeper) AddGauge(ctx sdk.Context, msg *types.MsgAddGauge) (uint64, error) {
	if err := sdk.ValidateDenom(msg.LpDenom); err != nil {
		return 0, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
	}
	if msg.MinBps > msg.MaxBps || msg.MaxBps > types.BasisPoints {
		return 0, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "min_bps must be at most max_bps, and that at most 10000")
	}
	var id uint64
	err := k.change(ctx, msg.Program, msg.Owner, func(ctx sdk.Context, p *types.Program) error {
		params, err := k.Params.Get(ctx)
		if err != nil {
			return err
		}
		gauges, err := k.gauges(ctx, p.Id)
		if err != nil {
			return err
		}
		if len(gauges) >= int(params.MaxGauges) {
			return errorsmod.Wrapf(pledgeway.ErrLimit, "program %s has %d gauges", p.Id, len(gauges))
		}
		least := uint64(msg.MinBps)
		for _, g := range gauges {
			if !g.Retired {
				least += uint64(g.MinBps)
				if g.LpDenom == msg.LpDenom {
					return errorsmod.Wrapf(pledgeway.ErrConflict, "gauge %d already takes %s", g.Id, g.LpDenom)
				}
			}
		}
		if least > types.BasisPoints {
			return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "no plan could give every gauge its min_bps")
		}
		if !k.bank.HasSupply(ctx, msg.LpDenom) {
			return errorsmod.Wrapf(pledgeway.ErrNotFound, "nobody has any %s", msg.LpDenom)
		}
		id = p.NextGauge
		p.NextGauge++
		g := types.Gauge{Program: p.Id, Id: id, LpDenom: msg.LpDenom, MinBps: msg.MinBps, MaxBps: msg.MaxBps, Staked: sdkmath.ZeroInt(), Height: ctx.BlockHeight()}
		for range p.Denoms {
			g.Streams = append(g.Streams, types.NewStream())
		}
		emit(ctx, types.EventGaugeAdded, p.Id, "gauge", strconv.FormatUint(id, 10), "lp_denom", g.LpDenom)
		return k.setGauge(ctx, g)
	})
	return id, err
}

// SchedulePlan announces a plan and returns its first cutoff.
func (k *Keeper) SchedulePlan(ctx sdk.Context, msg *types.MsgSchedulePlan) (int64, error) {
	var cutoff int64
	err := k.change(ctx, msg.Program, msg.Owner, func(ctx sdk.Context, p *types.Program) error {
		gauges, err := k.gauges(ctx, p.Id)
		if err != nil {
			return err
		}
		plan := msg.Plan
		if err := plan.Validate(*p, gauges); err != nil {
			return err
		}
		if plan.Scorecard != "" {
			if err := k.scores.CheckScorecard(ctx, plan.Scorecard, scoringtypes.Kind_KIND_POOLS); err != nil {
				return err
			}
		}
		plan.EffectiveHeight = ctx.BlockHeight() + int64(p.NoticeBlocks)
		var ok bool
		if cutoff, ok = p.CutoffAfter(plan.EffectiveHeight); !ok {
			return errorsmod.Wrapf(pledgeway.ErrExpired, "program %s has no cutoff left for a new plan", p.Id)
		}
		p.NextPlan = &plan
		emit(ctx, types.EventPlanScheduled, p.Id, "cutoff", strconv.FormatInt(cutoff, 10), "emissions", plan.Emissions.String())
		return nil
	})
	return cutoff, err
}

// SetPaused stops or resumes reservations. The admin can only stop them.
func (k *Keeper) SetPaused(ctx sdk.Context, msg *types.MsgSetPaused) error {
	return atomic(ctx, func(ctx sdk.Context) error {
		p, err := k.current(ctx, msg.Program)
		if err != nil {
			return err
		}
		if msg.Signer != p.Owner && (msg.Signer != p.Admin || !msg.Paused) {
			return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s cannot set paused to %t", msg.Signer, msg.Paused)
		}
		if p.Paused == msg.Paused {
			return nil
		}
		p.Paused = msg.Paused
		emit(ctx, types.EventProgramChanged, p.Id, "paused", strconv.FormatBool(p.Paused))
		return k.Programs.Set(ctx, p.Id, p)
	})
}

// RetireGauge ends one gauge's rewards.
func (k *Keeper) RetireGauge(ctx sdk.Context, msg *types.MsgRetireGauge) error {
	return k.change(ctx, msg.Program, msg.Owner, func(ctx sdk.Context, p *types.Program) error {
		g, err := k.gauge(ctx, p.Id, msg.Gauge)
		if err != nil {
			return err
		}
		if g.Retired {
			return errorsmod.Wrapf(pledgeway.ErrState, "gauge %d is already retired", g.Id)
		}
		return k.retire(ctx, *p, g.Id)
	})
}

// RetireProgram ends every reward.
func (k *Keeper) RetireProgram(ctx sdk.Context, msg *types.MsgRetireProgram) error {
	return k.change(ctx, msg.Program, msg.Owner, func(ctx sdk.Context, p *types.Program) error {
		gauges, err := k.gauges(ctx, p.Id)
		if err != nil {
			return err
		}
		for _, g := range gauges {
			if g.Retired {
				continue
			}
			if err := k.retire(ctx, *p, g.Id); err != nil {
				return err
			}
		}
		p.Retired, p.NextPlan = true, nil
		emit(ctx, types.EventProgramChanged, p.Id, "retired", "true")
		return nil
	})
}

// Fund adds to a budget exactly what arrives with it.
func (k *Keeper) Fund(ctx sdk.Context, msg *types.MsgFund) (*types.MsgFundResponse, error) {
	funder, err := pledgeway.Address("funder", msg.Funder)
	if err != nil {
		return nil, err
	}
	res := new(types.MsgFundResponse)
	return res, k.once(ctx, msg.Funder, msg.OperationId, msg, res, func(ctx sdk.Context) error {
		p, err := k.current(ctx, msg.Program)
		if err != nil {
			return err
		}
		if msg.Funder != k.authority && (msg.CommunityPool || msg.Funder != p.Owner) {
			return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s cannot fund program %s this way", msg.Funder, p.Id)
		}
		if p.Retired {
			return errorsmod.Wrapf(pledgeway.ErrState, "program %s is retired", p.Id)
		}
		if len(msg.Amount) == 0 {
			return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "name an amount")
		}
		if err := types.ValidateCoins(msg.Amount, uint32(len(p.Denoms))); err != nil {
			return err
		}
		for _, c := range msg.Amount {
			if !slices.Contains(p.Denoms, c.Denom) {
				return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s is not a reward of %s", c.Denom, p.Id)
			}
		}
		return k.fund(ctx, p, types.Funding{Id: msg.OperationId, From: msg.Funder, CommunityPool: msg.CommunityPool, Amount: msg.Amount}, func() error {
			if msg.CommunityPool {
				return k.pool.DistributeFromFeePool(ctx, msg.Amount, types.Address())
			}
			return k.bank.SendCoins(ctx, funder, types.Address(), msg.Amount)
		})
	})
}

// fund records a payment once and credits it.
func (k *Keeper) fund(ctx sdk.Context, p types.Program, f types.Funding, send func() error) error {
	f.Program, f.Height = p.Id, ctx.BlockHeight()
	key := collections.Join(p.Id, f.Id)
	if taken, err := k.Fundings.Has(ctx, key); err != nil {
		return err
	} else if taken {
		return errorsmod.Wrapf(pledgeway.ErrConflict, "funding %s of %s", f.Id, p.Id)
	}
	if err := k.receive(ctx, f.Amount, send); err != nil {
		return err
	}
	for _, c := range f.Amount {
		if _, err := k.budget(ctx, p.Id, c.Denom, func(b *types.Budget) {
			b.Funded, b.Free = b.Funded.Add(c.Amount), b.Free.Add(c.Amount)
		}); err != nil {
			return err
		}
	}
	emit(ctx, types.EventBudgetFunded, p.Id, "operation_id", f.Id, "from", f.From, "amount", f.Amount.String(),
		"community_pool", strconv.FormatBool(f.CommunityPool), "harvest", strconv.FormatBool(f.Harvest))
	return k.Fundings.Set(ctx, key, f)
}

// ReceiveHarvest takes the incentive leg of a harvest from the LP book, once.
// A retired program and a coin that is no reward are accepted too: the money
// is then free to be returned, and the harvest is not stuck.
func (k *Keeper) ReceiveHarvest(ctx sdk.Context, from sdk.AccAddress, program, leg string, amount sdk.Coin) error {
	if leg == "" || len(leg) > types.MaxFundingID {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a harvest leg needs an ID")
	}
	coins := sdk.Coins{amount}
	if err := types.ValidateCoins(coins, 1); err != nil {
		return err
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		p, err := k.current(ctx, program)
		if err != nil {
			return err
		}
		return k.fund(ctx, p, types.Funding{Id: leg, From: from.String(), Harvest: true, Amount: coins}, func() error {
			return k.bank.SendCoins(ctx, from, types.Address(), coins)
		})
	})
}

// Withdraw returns free budget to where the program says.
func (k *Keeper) Withdraw(ctx sdk.Context, msg *types.MsgWithdraw) (*types.MsgWithdrawResponse, error) {
	if _, err := pledgeway.Address("signer", msg.Signer); err != nil {
		return nil, err
	}
	res := new(types.MsgWithdrawResponse)
	return res, k.once(ctx, msg.Signer, msg.OperationId, msg, res, func(ctx sdk.Context) error {
		p, err := k.current(ctx, msg.Program)
		if err != nil {
			return err
		}
		if msg.Signer != p.Owner && msg.Signer != k.authority {
			return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own program %s", msg.Signer, p.Id)
		}
		coins := sdk.Coins{msg.Amount}
		if err := types.ValidateCoins(coins, 1); err != nil {
			return err
		}
		if _, err := k.budget(ctx, p.Id, msg.Amount.Denom, func(b *types.Budget) {
			b.Free, b.Withdrawn = b.Free.Sub(msg.Amount.Amount), b.Withdrawn.Add(msg.Amount.Amount)
		}); err != nil {
			return err
		}
		emit(ctx, types.EventBudgetReturned, p.Id, "operation_id", msg.OperationId, "to", p.ReturnTo, "amount", msg.Amount.String())
		if p.ReturnTo == "" {
			return k.pool.FundCommunityPool(ctx, coins, types.Address())
		}
		return k.pay(ctx, sdk.MustAccAddressFromBech32(p.ReturnTo), coins)
	})
}
