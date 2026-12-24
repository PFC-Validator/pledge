package keeper

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/fees/types"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the message service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

func (s msgServer) SetSchedule(goCtx context.Context, msg *types.MsgSetSchedule) (*types.MsgSetScheduleResponse, error) {
	if err := s.k.authorize(msg.Authority); err != nil {
		return nil, err
	}
	revision, err := s.k.SetSchedule(sdk.UnwrapSDKContext(goCtx), msg.Schedule)
	return &types.MsgSetScheduleResponse{Revision: revision}, err
}

func (s msgServer) CancelSchedule(goCtx context.Context, msg *types.MsgCancelSchedule) (*types.MsgCancelScheduleResponse, error) {
	if err := s.k.authorize(msg.Authority); err != nil {
		return nil, err
	}
	return &types.MsgCancelScheduleResponse{}, s.k.CancelSchedule(sdk.UnwrapSDKContext(goCtx), msg.Revision)
}

func (s msgServer) SetPolicy(goCtx context.Context, msg *types.MsgSetPolicy) (*types.MsgSetPolicyResponse, error) {
	if err := s.k.authorize(msg.Authority); err != nil {
		return nil, err
	}
	revision, err := s.k.SetPolicy(sdk.UnwrapSDKContext(goCtx), msg.Policy, msg.Calendar)
	return &types.MsgSetPolicyResponse{Revision: revision}, err
}

func (s msgServer) CancelPolicy(goCtx context.Context, msg *types.MsgCancelPolicy) (*types.MsgCancelPolicyResponse, error) {
	if err := s.k.authorize(msg.Authority); err != nil {
		return nil, err
	}
	return &types.MsgCancelPolicyResponse{}, s.k.CancelPolicy(sdk.UnwrapSDKContext(goCtx), msg.Revision)
}

func (s msgServer) ClosePeriod(goCtx context.Context, msg *types.MsgClosePeriod) (*types.MsgClosePeriodResponse, error) {
	if err := s.k.authorize(msg.Authority); err != nil {
		return nil, err
	}
	c, err := s.k.Close(sdk.UnwrapSDKContext(goCtx), *msg)
	return &types.MsgClosePeriodResponse{Close: c}, err
}

func (s msgServer) ReleaseAward(goCtx context.Context, msg *types.MsgReleaseAward) (*types.MsgReleaseAwardResponse, error) {
	if err := s.k.authorize(msg.Authority); err != nil {
		return nil, err
	}
	ctx, res := sdk.UnwrapSDKContext(goCtx), &types.MsgReleaseAwardResponse{}
	return res, s.k.Operations.Once(ctx, msg.Authority, msg.OperationId, msg, res, func() (err error) {
		res.Open, err = s.k.Release(ctx, *msg)
		return err
	})
}

func (s msgServer) SetPaused(goCtx context.Context, msg *types.MsgSetPaused) (*types.MsgSetPausedResponse, error) {
	return &types.MsgSetPausedResponse{}, s.k.SetPaused(sdk.UnwrapSDKContext(goCtx), msg.Signer, msg.Paused)
}

func (s msgServer) UpdateParams(goCtx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	if err := s.k.authorize(msg.Authority); err != nil {
		return nil, err
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	return &types.MsgUpdateParamsResponse{}, s.k.Params.Set(sdk.UnwrapSDKContext(goCtx), msg.Params)
}
