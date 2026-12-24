package keeper

import (
	"context"
	"slices"
	"strconv"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/ticker/types"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the message service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

func (s msgServer) authorize(signer string) error {
	if signer != s.k.authority {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s can change the schedule", s.k.authority)
	}
	return nil
}

func (s msgServer) RegisterTarget(goCtx context.Context, msg *types.MsgRegisterTarget) (*types.MsgRegisterTargetResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if err := s.authorize(msg.Authority); err != nil {
		return nil, err
	}
	id, err := s.k.NextID.Get(ctx)
	if err != nil {
		return nil, err
	}
	t := types.Target{
		Id: id, Contract: msg.Contract, IntervalBlocks: msg.IntervalBlocks,
		GasLimit: msg.GasLimit, FailureThreshold: msg.FailureThreshold, Enabled: msg.Enabled,
	}
	if err := schedule(ctx, &t, msg.AnchorHeight); err != nil {
		return nil, err
	}
	contract, err := pledgeway.Address("contract", t.Contract)
	if err != nil {
		return nil, err
	}
	if !s.k.wasm.HasContractInfo(ctx, contract) {
		return nil, errorsmod.Wrapf(pledgeway.ErrNotFound, "contract %s", t.Contract)
	}
	targets, err := s.k.targets(ctx)
	if err != nil {
		return nil, err
	}
	if i := slices.IndexFunc(targets, func(o types.Target) bool { return o.Contract == t.Contract }); i >= 0 {
		return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "contract %s is target %d", t.Contract, targets[i].Id)
	}
	if err := s.save(ctx, append(targets, t), t); err != nil {
		return nil, err
	}
	if err := s.k.NextID.Set(ctx, id+1); err != nil {
		return nil, err
	}
	changed(ctx, "TickTargetRegistered", t)
	return &types.MsgRegisterTargetResponse{Id: id}, nil
}

func (s msgServer) UpdateTarget(goCtx context.Context, msg *types.MsgUpdateTarget) (*types.MsgUpdateTargetResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if err := s.authorize(msg.Authority); err != nil {
		return nil, err
	}
	t, err := s.k.target(ctx, msg.Id)
	if err != nil {
		return nil, err
	}
	t.IntervalBlocks, t.GasLimit, t.FailureThreshold = msg.IntervalBlocks, msg.GasLimit, msg.FailureThreshold
	t.Enabled, t.Suspended, t.ConsecutiveFailures = msg.Enabled, false, 0
	if err := schedule(ctx, &t, msg.AnchorHeight); err != nil {
		return nil, err
	}
	targets, err := s.k.targets(ctx)
	if err != nil {
		return nil, err
	}
	targets[slices.IndexFunc(targets, func(o types.Target) bool { return o.Id == t.Id })] = t
	if err := s.save(ctx, targets, t); err != nil {
		return nil, err
	}
	changed(ctx, "TickTargetUpdated", t)
	return &types.MsgUpdateTargetResponse{}, nil
}

// schedule checks the settings and sets the next height, which is always
// after this block. A past anchor would only say that ticks were missed, so a
// new one must be in the future.
func schedule(ctx sdk.Context, t *types.Target, anchor int64) error {
	now := ctx.BlockHeight()
	switch {
	case anchor != 0 && anchor <= now:
		return errorsmod.Wrapf(pledgeway.ErrExpired, "anchor_height %d is not in the future", anchor)
	case anchor != 0:
		t.AnchorHeight = anchor
	case t.AnchorHeight == 0:
		// Validate refuses an interval that is too large for this sum.
		t.AnchorHeight = now + int64(t.IntervalBlocks%(1<<62))
	}
	if err := t.Validate(); err != nil {
		return err
	}
	t.NextHeight = 0
	if t.Enabled {
		t.NextHeight = t.DueAfter(now)
	}
	return nil
}

// save stores a target when all of them fit into a block together.
func (s msgServer) save(ctx sdk.Context, targets []types.Target, t types.Target) error {
	params, err := s.k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if _, err := types.Admit(params, targets); err != nil {
		return err
	}
	return s.k.Targets.Set(ctx, t.Id, t)
}

func changed(ctx sdk.Context, name string, t types.Target) {
	emit(ctx, name, t.Id, sdk.NewAttribute("contract", t.Contract), sdk.NewAttribute("enabled", strconv.FormatBool(t.Enabled)),
		number("interval_blocks", t.IntervalBlocks), number("gas_limit", t.GasLimit), number("next_height", t.NextHeight))
}

func (s msgServer) RemoveTarget(goCtx context.Context, msg *types.MsgRemoveTarget) (*types.MsgRemoveTargetResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if err := s.authorize(msg.Authority); err != nil {
		return nil, err
	}
	t, err := s.k.target(ctx, msg.Id)
	if err != nil {
		return nil, err
	}
	if err := s.k.Targets.Remove(ctx, msg.Id); err != nil {
		return nil, err
	}
	emit(ctx, "TickTargetRemoved", t.Id, sdk.NewAttribute("contract", t.Contract))
	return &types.MsgRemoveTargetResponse{}, nil
}

func (s msgServer) UpdateParams(goCtx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if err := s.authorize(msg.Authority); err != nil {
		return nil, err
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	targets, err := s.k.targets(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := types.Admit(msg.Params, targets); err != nil {
		return nil, err
	}
	return &types.MsgUpdateParamsResponse{}, s.k.Params.Set(ctx, msg.Params)
}
