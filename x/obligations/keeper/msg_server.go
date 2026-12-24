package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the transaction service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

var _ types.MsgServer = msgServer{}

func (s msgServer) OpenObligation(goCtx context.Context, msg *types.MsgOpenObligation) (*types.MsgOpenObligationResponse, error) {
	commitment, err := s.k.open(sdk.UnwrapSDKContext(goCtx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgOpenObligationResponse{Commitment: commitment}, nil
}

func (s msgServer) Approve(goCtx context.Context, msg *types.MsgApprove) (*types.MsgApproveResponse, error) {
	if err := s.k.approve(sdk.UnwrapSDKContext(goCtx), msg); err != nil {
		return nil, err
	}
	return &types.MsgApproveResponse{}, nil
}

func (s msgServer) CancelObligation(goCtx context.Context, msg *types.MsgCancelObligation) (*types.MsgCancelObligationResponse, error) {
	if err := s.k.cancel(sdk.UnwrapSDKContext(goCtx), msg); err != nil {
		return nil, err
	}
	return &types.MsgCancelObligationResponse{}, nil
}

func (s msgServer) RecordCollection(goCtx context.Context, msg *types.MsgRecordCollection) (*types.MsgRecordCollectionResponse, error) {
	ctx, res := sdk.UnwrapSDKContext(goCtx), &types.MsgRecordCollectionResponse{}
	err := s.k.Operations.Once(ctx, msg.Servicer, msg.OperationId, msg, res, func() (err error) {
		res.Unallocated, err = s.k.recordCollection(ctx, msg)
		return err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s msgServer) Transfer(goCtx context.Context, msg *types.MsgTransfer) (*types.MsgTransferResponse, error) {
	ctx, res := sdk.UnwrapSDKContext(goCtx), &types.MsgTransferResponse{}
	err := s.k.Operations.Once(ctx, msg.Payer, msg.OperationId, msg, res, func() (err error) {
		res.TransferId, err = s.k.transfer(ctx, msg)
		return err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s msgServer) RecordRemittance(goCtx context.Context, msg *types.MsgRecordRemittance) (*types.MsgRecordRemittanceResponse, error) {
	ctx, res := sdk.UnwrapSDKContext(goCtx), &types.MsgRecordRemittanceResponse{}
	err := s.k.Operations.Once(ctx, msg.Servicer, msg.OperationId, msg, res, func() (err error) {
		res.Unallocated, res.Closed, err = s.k.recordRemittance(ctx, msg)
		return err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s msgServer) Dispute(goCtx context.Context, msg *types.MsgDispute) (*types.MsgDisputeResponse, error) {
	id, err := s.k.dispute(sdk.UnwrapSDKContext(goCtx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgDisputeResponse{ExceptionId: id}, nil
}

func (s msgServer) Resolve(goCtx context.Context, msg *types.MsgResolve) (*types.MsgResolveResponse, error) {
	ctx, res := sdk.UnwrapSDKContext(goCtx), &types.MsgResolveResponse{}
	err := s.k.Operations.Once(ctx, msg.Resolver, msg.OperationId, msg, res, func() error { return s.k.resolve(ctx, msg) })
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s msgServer) Adjust(goCtx context.Context, msg *types.MsgAdjust) (*types.MsgAdjustResponse, error) {
	ctx, res := sdk.UnwrapSDKContext(goCtx), &types.MsgAdjustResponse{}
	err := s.k.Operations.Once(ctx, msg.Resolver, msg.OperationId, msg, res, func() error { return s.k.adjust(ctx, msg) })
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s msgServer) Close(goCtx context.Context, msg *types.MsgClose) (*types.MsgCloseResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	o, err := s.k.GetObligation(ctx, msg.Obligation)
	if err != nil {
		return nil, err
	}
	if msg.Signer != o.Terms.Servicer && msg.Signer != o.Terms.Resolver {
		return nil, errorsmod.Wrap(pledgeway.ErrUnauthorized, "only the servicer or the resolver can close an obligation")
	}
	if err := s.k.complete(ctx, o); err != nil {
		return nil, err
	}
	// An error would undo the exceptions that are opened instead of closing.
	closed, err := s.k.close(ctx, o, "")
	if err != nil {
		return nil, err
	}
	return &types.MsgCloseResponse{Closed: closed}, nil
}

func (s msgServer) UpdateParams(goCtx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	if msg.Authority != s.k.authority {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s can change the parameters", s.k.authority)
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	if msg.Params.ServicingFeeBps > 0 {
		if err := s.k.checkBeneficiary(msg.Params.ServicingFeeRecipient); err != nil {
			return nil, err
		}
	}
	if err := s.k.Params.Set(goCtx, msg.Params); err != nil {
		return nil, err
	}
	return &types.MsgUpdateParamsResponse{}, nil
}
