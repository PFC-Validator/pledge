package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the transaction service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

var _ types.MsgServer = msgServer{}

func (s msgServer) RegisterType(ctx context.Context, msg *types.MsgRegisterType) (*types.MsgRegisterTypeResponse, error) {
	hash, err := s.k.RegisterType(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgRegisterTypeResponse{SchemaHash: hash}, nil
}

func (s msgServer) DeprecateType(ctx context.Context, msg *types.MsgDeprecateType) (*types.MsgDeprecateTypeResponse, error) {
	if err := s.k.DeprecateType(sdk.UnwrapSDKContext(ctx), msg.Publisher, msg.Name, msg.Version); err != nil {
		return nil, err
	}
	return &types.MsgDeprecateTypeResponse{}, nil
}

func (s msgServer) SubmitIntent(ctx context.Context, msg *types.MsgSubmitIntent) (*types.MsgSubmitIntentResponse, error) {
	id, existing, err := s.k.Submit(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgSubmitIntentResponse{IntentId: id, Existing: existing}, nil
}

func (s msgServer) Fill(ctx context.Context, msg *types.MsgFill) (*types.MsgFillResponse, error) {
	fill, existing, err := s.k.Fill(sdk.UnwrapSDKContext(ctx), msg.Executor,
		types.FillCommand{IntentId: msg.IntentId, FillId: msg.FillId, Quantity: msg.Quantity})
	if err != nil {
		return nil, err
	}
	return &types.MsgFillResponse{Fill: fill, Existing: existing}, nil
}

func (s msgServer) CancelIntent(ctx context.Context, msg *types.MsgCancelIntent) (*types.MsgCancelIntentResponse, error) {
	released, err := s.k.Cancel(sdk.UnwrapSDKContext(ctx), msg.Principal, msg.IntentId)
	if err != nil {
		return nil, err
	}
	return &types.MsgCancelIntentResponse{Released: released}, nil
}

func (s msgServer) ExpireIntent(ctx context.Context, msg *types.MsgExpireIntent) (*types.MsgExpireIntentResponse, error) {
	if err := s.k.Expire(sdk.UnwrapSDKContext(ctx), msg.IntentId); err != nil {
		return nil, err
	}
	return &types.MsgExpireIntentResponse{}, nil
}

func (s msgServer) UpdateParams(ctx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	if msg.Authority != s.k.authority {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s may change the parameters", s.k.authority)
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	if err := s.k.Params.Set(ctx, msg.Params); err != nil {
		return nil, err
	}
	return &types.MsgUpdateParamsResponse{}, nil
}
