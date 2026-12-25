package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/agents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the transaction service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

var _ types.MsgServer = msgServer{}

func (s msgServer) SetAdministrator(ctx context.Context, msg *types.MsgSetAdministrator) (*types.MsgSetAdministratorResponse, error) {
	if err := s.k.SetAdministrator(sdk.UnwrapSDKContext(ctx), msg.Principal, msg.Administrator); err != nil {
		return nil, err
	}
	return &types.MsgSetAdministratorResponse{}, nil
}

func (s msgServer) GrantMandate(ctx context.Context, msg *types.MsgGrantMandate) (*types.MsgGrantMandateResponse, error) {
	id, existing, err := s.k.Grant(sdk.UnwrapSDKContext(ctx), msg.Granter, msg.Terms)
	if err != nil {
		return nil, err
	}
	return &types.MsgGrantMandateResponse{MandateId: id, Existing: existing}, nil
}

func (s msgServer) ReduceMandate(ctx context.Context, msg *types.MsgReduceMandate) (*types.MsgReduceMandateResponse, error) {
	version, err := s.k.Reduce(sdk.UnwrapSDKContext(ctx), msg.Signer, msg.MandateId, msg.Scope)
	if err != nil {
		return nil, err
	}
	return &types.MsgReduceMandateResponse{Version: version}, nil
}

func (s msgServer) RevokeMandate(ctx context.Context, msg *types.MsgRevokeMandate) (*types.MsgRevokeMandateResponse, error) {
	if err := s.k.Revoke(sdk.UnwrapSDKContext(ctx), msg.Signer, msg.MandateId, msg.Reason); err != nil {
		return nil, err
	}
	return &types.MsgRevokeMandateResponse{}, nil
}

func (s msgServer) SubmitDelegated(ctx context.Context, msg *types.MsgSubmitDelegated) (*types.MsgSubmitDelegatedResponse, error) {
	id, existing, err := s.k.Submit(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgSubmitDelegatedResponse{IntentId: id, Existing: existing}, nil
}

func (s msgServer) CancelDelegated(ctx context.Context, msg *types.MsgCancelDelegated) (*types.MsgCancelDelegatedResponse, error) {
	released, err := s.k.Cancel(sdk.UnwrapSDKContext(ctx), msg.Delegate, msg.IntentId)
	if err != nil {
		return nil, err
	}
	return &types.MsgCancelDelegatedResponse{Released: released}, nil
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
