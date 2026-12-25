package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/payments/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the transaction service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

var _ types.MsgServer = msgServer{}

func (s msgServer) SettlePayment(ctx context.Context, msg *types.MsgSettlePayment) (*types.MsgSettlePaymentResponse, error) {
	payment, existing, err := s.k.Settle(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgSettlePaymentResponse{Payment: payment, Existing: existing}, nil
}

func (s msgServer) SetOfferKey(ctx context.Context, msg *types.MsgSetOfferKey) (*types.MsgSetOfferKeyResponse, error) {
	if err := s.k.SetOfferKey(sdk.UnwrapSDKContext(ctx), msg.Payee, msg.PublicKey); err != nil {
		return nil, err
	}
	return &types.MsgSetOfferKeyResponse{}, nil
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
