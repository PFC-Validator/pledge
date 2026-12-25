package keeper

import (
	"slices"
	"strconv"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"

	lptypes "github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/liquidity/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	scoringtypes "github.com/terra-money/core/v2/x/scoring/types"
)

// CreateMandate opens an account in the book. Nothing can move before the
// owner has written the account's rules in x/policy.
func (k *Keeper) CreateMandate(ctx sdk.Context, msg *types.MsgCreateMandate) (*types.MsgCreateMandateResponse, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	if msg.DelayBlocks < params.MinDelayBlocks || msg.DelayBlocks > types.MaxBlocks {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "delay_blocks must be %d to %d", params.MinDelayBlocks, types.MaxBlocks)
	}
	if err := k.checkNew(ctx, params, msg.Config); err != nil {
		return nil, err
	}
	m := types.Mandate{
		Id: msg.Id, Owner: msg.Owner, DelayBlocks: msg.DelayBlocks, Config: msg.Config,
		NextPlanId: 1, Epoch: types.NewEpoch(0), NextEpochHeight: ctx.BlockHeight(),
	}
	res := new(types.MsgCreateMandateResponse)
	err = atomic(ctx, func(ctx sdk.Context) error {
		if err := k.book.OpenAccount(ctx, lptypes.Account{
			Id: msg.Id, Owner: msg.Owner, Admin: msg.Config.Admin, Funders: msg.Funders,
		}, msg.Config.Terms); err != nil {
			return err
		}
		a, err := k.book.GetAccount(ctx, msg.Id)
		if err != nil {
			return err
		}
		res.Custody = a.Custody
		if err := k.openPositions(ctx, m); err != nil {
			return err
		}
		emit(ctx, types.EventMandateCreated, m.Id, "owner", m.Owner, "admin", m.Config.Admin, "strategist", m.Config.Strategist)
		return k.Mandates.Set(ctx, m.Id, m)
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (k *Keeper) openPositions(ctx sdk.Context, m types.Mandate) error {
	for _, p := range m.Config.Positions {
		if _, err := k.book.OpenPosition(ctx, m.Id, p.Venue); err != nil {
			return err
		}
	}
	return nil
}

// checkConfig compares a configuration with the venues that governance
// registered.
func (k *Keeper) checkConfig(ctx sdk.Context, params types.Params, c types.Config) error {
	if err := c.Validate(params); err != nil {
		return err
	}
	for _, id := range c.Venues() {
		v, err := k.book.GetVenue(ctx, id)
		if err != nil {
			return err
		}
		for _, denom := range v.Denoms {
			if _, ok := c.Asset(denom); !ok {
				return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "venue %s needs a price for %s", id, denom)
			}
		}
	}
	return nil
}

// checkNew also requires the scorecard. One that is removed later stops the
// scored moves and nothing else, so a mandate that names it stays valid.
func (k *Keeper) checkNew(ctx sdk.Context, params types.Params, c types.Config) error {
	if c.Scorecard != "" {
		if err := k.scores.CheckScorecard(ctx, c.Scorecard, scoringtypes.Kind_KIND_POOLS); err != nil {
			return err
		}
	}
	return k.checkConfig(ctx, params, c)
}

// owned returns a mandate to its owner.
func (k *Keeper) owned(ctx sdk.Context, id, signer string) (types.Mandate, error) {
	m, err := k.GetMandate(ctx, id)
	if err == nil && signer != m.Owner {
		err = unauthorized("%s does not own %s", signer, id)
	}
	return m, err
}

// ScheduleConfig announces a configuration.
func (k *Keeper) ScheduleConfig(ctx sdk.Context, msg *types.MsgScheduleConfig) (*types.MsgScheduleConfigResponse, error) {
	m, err := k.owned(ctx, msg.Mandate, msg.Owner)
	if err != nil {
		return nil, err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	if err := k.checkNew(ctx, params, msg.Config); err != nil {
		return nil, err
	}
	m.Pending = &types.PendingConfig{Config: msg.Config, EffectiveHeight: ctx.BlockHeight() + int64(m.DelayBlocks)}
	emit(ctx, types.EventConfigScheduled, m.Id, "effective_height", strconv.FormatInt(m.Pending.EffectiveHeight, 10))
	return &types.MsgScheduleConfigResponse{EffectiveHeight: m.Pending.EffectiveHeight}, k.Mandates.Set(ctx, m.Id, m)
}

// CancelConfig drops the configuration that is waiting.
func (k *Keeper) CancelConfig(ctx sdk.Context, msg *types.MsgCancelConfig) error {
	m, err := k.GetMandate(ctx, msg.Mandate)
	if err != nil {
		return err
	}
	if msg.Signer != m.Owner && msg.Signer != m.Config.Admin {
		return unauthorized("%s is neither the owner nor the admin of %s", msg.Signer, m.Id)
	}
	if m.Pending == nil {
		return state("no configuration of %s is waiting", m.Id)
	}
	m.Pending = nil
	emit(ctx, types.EventConfigDropped, m.Id, "signer", msg.Signer)
	return k.Mandates.Set(ctx, m.Id, m)
}

// applyConfig puts a due configuration into force between two epochs. One that
// would lose sight of a position or an asset waits until that is empty.
func (k *Keeper) applyConfig(ctx sdk.Context, m *types.Mandate) error {
	next := m.Pending.Config
	return atomic(ctx, func(ctx sdk.Context) error {
		if err := k.checkConfig(ctx, types.Ceilings(), next); err != nil {
			return err
		}
		for _, old := range m.Config.Positions {
			if slices.ContainsFunc(next.Positions, func(b types.Band) bool { return b.Venue == old.Venue }) {
				continue
			}
			p, err := k.book.GetPosition(ctx, m.Id, old.Venue)
			if err != nil {
				return err
			}
			if p.Shares.IsPositive() {
				return state("position %s still has shares", old.Venue)
			}
			if p.FeesOwed {
				return state("venue %s still owes fees", old.Venue)
			}
		}
		for _, old := range m.Config.Assets {
			if _, ok := next.Asset(old.Denom); ok {
				continue
			}
			b, err := k.book.GetBalance(ctx, m.Id, old.Denom)
			if err != nil {
				return err
			}
			if b.Idle.IsPositive() {
				return state("%s of asset %s is still idle", b.Idle, old.Denom)
			}
		}
		if err := k.book.SetTerms(ctx, m.Id, next.Terms); err != nil {
			return err
		}
		if err := k.book.SetAdmin(ctx, m.Id, next.Admin); err != nil {
			return err
		}
		applied := *m
		applied.Config, applied.Pending = next, nil
		// The unit may be another one, and then the old closing compares with
		// nothing.
		if next.Unit != m.Config.Unit || next.UnitExponent != m.Config.UnitExponent {
			applied.Closing = nil
		}
		if err := k.openPositions(ctx, applied); err != nil {
			return err
		}
		for _, p := range []**types.Plan{&applied.Plan, &applied.NextPlan} {
			if *p == nil {
				continue
			}
			if err := (*p).Validate(next); err != nil || (*p).Strategist != next.Strategist {
				emit(ctx, types.EventPlanDropped, m.Id, "plan", number((*p).Id), "reason", "configuration")
				*p = nil
			}
		}
		*m = applied
		emit(ctx, types.EventConfigApplied, m.Id)
		return nil
	})
}

// ProposePlan announces targets. They wait for the notice, so that the owner
// and the admin can cancel them.
func (k *Keeper) ProposePlan(ctx sdk.Context, msg *types.MsgProposePlan) (*types.MsgProposePlanResponse, error) {
	m, err := k.GetMandate(ctx, msg.Mandate)
	if err != nil {
		return nil, err
	}
	if msg.Strategist != m.Config.Strategist {
		return nil, unauthorized("%s is not the strategist of %s", msg.Strategist, m.Id)
	}
	if m.Config.Scorecard != "" {
		return nil, state("the scores of %s make the plans of %s", m.Config.Scorecard, m.Id)
	}
	if msg.Blocks == 0 || msg.Blocks > m.Config.MaxPlanBlocks {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "a plan of %s lasts 1 to %d blocks", m.Id, m.Config.MaxPlanBlocks)
	}
	effective := ctx.BlockHeight() + int64(m.Config.NoticeBlocks)
	p := &types.Plan{
		Id: m.NextPlanId, Strategist: msg.Strategist, Targets: msg.Targets, Disclosure: msg.Disclosure,
		EffectiveHeight: effective, ExpiresHeight: effective + int64(msg.Blocks),
	}
	if err := p.Validate(m.Config); err != nil {
		return nil, err
	}
	m.NextPlanId++
	m.NextPlan = p
	emit(ctx, types.EventPlanProposed, m.Id, "plan", number(p.Id), "strategist", p.Strategist,
		"effective_height", strconv.FormatInt(effective, 10), "disclosed", strconv.FormatBool(p.Disclosure != ""))
	return &types.MsgProposePlanResponse{Plan: p.Id, EffectiveHeight: effective}, k.Mandates.Set(ctx, m.Id, m)
}

// ApprovePlan lets a plan with a disclosed interest take effect. The
// strategist cannot give it, not even as the owner.
func (k *Keeper) ApprovePlan(ctx sdk.Context, msg *types.MsgApprovePlan) error {
	m, err := k.owned(ctx, msg.Mandate, msg.Owner)
	if err != nil {
		return err
	}
	if m.NextPlan == nil || m.NextPlan.Id != msg.Plan {
		return errorsmod.Wrapf(pledgeway.ErrNotFound, "waiting plan %d of %s", msg.Plan, m.Id)
	}
	if m.NextPlan.Strategist == msg.Owner {
		return unauthorized("the strategist cannot approve a plan of their own")
	}
	if m.NextPlan.Usable() {
		return state("plan %d of %s needs no approval", msg.Plan, m.Id)
	}
	m.NextPlan.Approved = true
	emit(ctx, types.EventPlanApproved, m.Id, "plan", number(msg.Plan))
	return k.Mandates.Set(ctx, m.Id, m)
}

// CancelPlan drops a plan. Positions stay as they are.
func (k *Keeper) CancelPlan(ctx sdk.Context, msg *types.MsgCancelPlan) error {
	m, err := k.GetMandate(ctx, msg.Mandate)
	if err != nil {
		return err
	}
	if !slices.Contains([]string{m.Owner, m.Config.Admin, m.Config.Strategist}, msg.Signer) {
		return unauthorized("%s has no role in %s", msg.Signer, m.Id)
	}
	switch {
	case m.NextPlan != nil && m.NextPlan.Id == msg.Plan:
		m.NextPlan = nil
	case m.Plan != nil && m.Plan.Id == msg.Plan:
		m.Plan = nil
	default:
		return errorsmod.Wrapf(pledgeway.ErrNotFound, "plan %d of %s", msg.Plan, m.Id)
	}
	emit(ctx, types.EventPlanDropped, m.Id, "plan", number(msg.Plan), "reason", "cancelled", "signer", msg.Signer)
	return k.Mandates.Set(ctx, m.Id, m)
}

// SetStopped changes the stops. A pause in x/policy or of a venue is another
// matter, and binds whatever these say.
func (k *Keeper) SetStopped(ctx sdk.Context, msg *types.MsgSetStopped) error {
	m, err := k.GetMandate(ctx, msg.Mandate)
	if err != nil {
		return err
	}
	switch {
	case msg.Signer == m.Owner:
		m.StoppedByOwner = msg.Stopped
		if !msg.Stopped {
			m.StoppedByAdmin, m.StoppedByStrategist = false, false
		}
	case msg.Signer == m.Config.Admin:
		m.StoppedByAdmin = msg.Stopped
		if !msg.Stopped {
			m.StoppedByStrategist = false
		}
	case msg.Signer == m.Config.Strategist && msg.Stopped:
		m.StoppedByStrategist = true
	default:
		return unauthorized("%s cannot do this to %s", msg.Signer, m.Id)
	}
	emit(ctx, types.EventStopped, m.Id, "signer", msg.Signer, "stopped", strconv.FormatBool(m.Stopped()))
	return k.Mandates.Set(ctx, m.Id, m)
}

// UpdateParams replaces the parameters.
func (k *Keeper) UpdateParams(ctx sdk.Context, msg *types.MsgUpdateParams) error {
	if msg.Authority != k.authority {
		return errorsmod.Wrapf(govtypes.ErrInvalidSigner, "expected %s, got %s", k.authority, msg.Authority)
	}
	if err := msg.Params.Validate(); err != nil {
		return err
	}
	return k.Params.Set(ctx, msg.Params)
}
