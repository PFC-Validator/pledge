package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"

	"github.com/terra-money/core/v2/x/dispatch/types"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the transaction service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k} }

var _ types.MsgServer = msgServer{}

func (s msgServer) RegisterBinding(ctx context.Context, msg *types.MsgRegisterBinding) (*types.MsgRegisterBindingResponse, error) {
	state, err := s.k.RegisterBinding(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgRegisterBindingResponse{State: state}, nil
}

func (s msgServer) AcceptBinding(ctx context.Context, msg *types.MsgAcceptBinding) (*types.MsgAcceptBindingResponse, error) {
	if err := s.k.AcceptBinding(sdk.UnwrapSDKContext(ctx), msg.Signer, msg.Binding); err != nil {
		return nil, err
	}
	return &types.MsgAcceptBindingResponse{}, nil
}

func (s msgServer) DisableBinding(ctx context.Context, msg *types.MsgDisableBinding) (*types.MsgDisableBindingResponse, error) {
	if err := s.k.DisableBinding(sdk.UnwrapSDKContext(ctx), msg.Signer, msg.Binding); err != nil {
		return nil, err
	}
	return &types.MsgDisableBindingResponse{}, nil
}

func (s msgServer) SendCall(ctx context.Context, msg *types.MsgSendCall) (*types.MsgSendCallResponse, error) {
	res, err := s.k.SendCall(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

func (s msgServer) CancelCall(ctx context.Context, msg *types.MsgCancelCall) (*types.MsgCancelCallResponse, error) {
	if err := s.k.CancelCall(sdk.UnwrapSDKContext(ctx), msg.Sender, msg.Call); err != nil {
		return nil, err
	}
	return &types.MsgCancelCallResponse{}, nil
}

func (s msgServer) RequeueCall(ctx context.Context, msg *types.MsgRequeueCall) (*types.MsgRequeueCallResponse, error) {
	command, err := s.k.RequeueCall(sdk.UnwrapSDKContext(ctx), msg.Signer, msg.Call)
	if err != nil {
		return nil, err
	}
	return &types.MsgRequeueCallResponse{Command: command}, nil
}

func (s msgServer) UpdateParams(ctx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	if msg.Authority != s.k.authority {
		return nil, errorsmod.Wrapf(govtypes.ErrInvalidSigner, "expected %s, got %s", s.k.authority, msg.Authority)
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	return &types.MsgUpdateParamsResponse{}, s.k.Params.Set(ctx, msg.Params)
}
