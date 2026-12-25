package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/marketapps/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the transaction service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

var _ types.MsgServer = msgServer{}

// answer drops the response of a failed call.
func answer[T any](res *T, err error) (*T, error) {
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s msgServer) PublishVersion(ctx context.Context, msg *types.MsgPublishVersion) (*types.MsgPublishVersionResponse, error) {
	existing, err := s.k.PublishVersion(sdk.UnwrapSDKContext(ctx), msg)
	return answer(&types.MsgPublishVersionResponse{Existing: existing}, err)
}

func (s msgServer) RetireVersion(ctx context.Context, msg *types.MsgRetireVersion) (*types.MsgRetireVersionResponse, error) {
	return answer(&types.MsgRetireVersionResponse{}, s.k.RetireVersion(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) SetListing(ctx context.Context, msg *types.MsgSetListing) (*types.MsgSetListingResponse, error) {
	return answer(&types.MsgSetListingResponse{}, s.k.SetListing(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) UpdateParams(ctx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	if msg.Authority != s.k.authority {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s may change the parameters", s.k.authority)
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	return answer(&types.MsgUpdateParamsResponse{}, s.k.Params.Set(ctx, msg.Params))
}
