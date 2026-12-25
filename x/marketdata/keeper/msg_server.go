package keeper

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/marketdata/types"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the message service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

func (s msgServer) SetAsset(goCtx context.Context, msg *types.MsgSetAsset) (*types.MsgSetAssetResponse, error) {
	if err := s.k.authorize(msg.Authority); err != nil {
		return nil, err
	}
	binding, err := s.k.SetAsset(sdk.UnwrapSDKContext(goCtx), msg.Asset)
	return &types.MsgSetAssetResponse{Binding: binding}, err
}

func (s msgServer) SetSource(goCtx context.Context, msg *types.MsgSetSource) (*types.MsgSetSourceResponse, error) {
	if err := s.k.authorize(msg.Authority); err != nil {
		return nil, err
	}
	version, err := s.k.SetSource(sdk.UnwrapSDKContext(goCtx), msg.Source)
	return &types.MsgSetSourceResponse{Version: version}, err
}

func (s msgServer) RetireSource(goCtx context.Context, msg *types.MsgRetireSource) (*types.MsgRetireSourceResponse, error) {
	if err := s.k.authorize(msg.Authority); err != nil {
		return nil, err
	}
	return &types.MsgRetireSourceResponse{}, s.k.RetireSource(sdk.UnwrapSDKContext(goCtx), msg.Source)
}

func (s msgServer) SetCalendar(goCtx context.Context, msg *types.MsgSetCalendar) (*types.MsgSetCalendarResponse, error) {
	if err := s.k.authorize(msg.Authority); err != nil {
		return nil, err
	}
	version, err := s.k.SetCalendar(sdk.UnwrapSDKContext(goCtx), msg.Calendar)
	return &types.MsgSetCalendarResponse{Version: version}, err
}

func (s msgServer) SetHalt(goCtx context.Context, msg *types.MsgSetHalt) (*types.MsgSetHaltResponse, error) {
	revision, err := s.k.SetHalt(sdk.UnwrapSDKContext(goCtx), msg.Signer, msg.Calendar, msg.Halted, msg.Reason)
	return &types.MsgSetHaltResponse{Revision: revision}, err
}

func (s msgServer) SetPin(goCtx context.Context, msg *types.MsgSetPin) (*types.MsgSetPinResponse, error) {
	if err := s.k.authorize(msg.Authority); err != nil {
		return nil, err
	}
	return &types.MsgSetPinResponse{}, s.k.SetPin(sdk.UnwrapSDKContext(goCtx), msg.Pin)
}

func (s msgServer) SetSimulatedPool(goCtx context.Context, msg *types.MsgSetSimulatedPool) (*types.MsgSetSimulatedPoolResponse, error) {
	if err := s.k.authorize(msg.Authority); err != nil {
		return nil, err
	}
	if err := msg.Pool.Validate(); err != nil {
		return nil, err
	}
	ctx := sdk.UnwrapSDKContext(goCtx)
	emit(ctx, "SimulatedPoolSet", msg.Pool.Id, 0)
	return &types.MsgSetSimulatedPoolResponse{}, s.k.SimulatedPools.Set(ctx, msg.Pool.Id, msg.Pool)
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
