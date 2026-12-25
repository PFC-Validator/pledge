package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/marketexecution/types"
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

func (s msgServer) CreateMarket(ctx context.Context, msg *types.MsgCreateMarket) (*types.MsgCreateMarketResponse, error) {
	return answer(&types.MsgCreateMarketResponse{}, s.k.CreateMarket(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) PauseMarket(ctx context.Context, msg *types.MsgPauseMarket) (*types.MsgPauseMarketResponse, error) {
	return answer(&types.MsgPauseMarketResponse{}, s.k.PauseMarket(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) SetMinLots(ctx context.Context, msg *types.MsgSetMinLots) (*types.MsgSetMinLotsResponse, error) {
	return answer(&types.MsgSetMinLotsResponse{}, s.k.SetMinLots(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) SettleBatch(ctx context.Context, msg *types.MsgSettleBatch) (*types.MsgSettleBatchResponse, error) {
	return s.k.SettleBatch(sdk.UnwrapSDKContext(ctx), msg)
}

func (s msgServer) SettleQuote(ctx context.Context, msg *types.MsgSettleQuote) (*types.MsgSettleQuoteResponse, error) {
	trade, existing, err := s.k.SettleQuote(sdk.UnwrapSDKContext(ctx), msg)
	return answer(&types.MsgSettleQuoteResponse{Trade: trade, Existing: existing}, err)
}

func (s msgServer) CancelOrder(ctx context.Context, msg *types.MsgCancelOrder) (*types.MsgCancelOrderResponse, error) {
	released, early, err := s.k.CancelOrder(sdk.UnwrapSDKContext(ctx), msg)
	return answer(&types.MsgCancelOrderResponse{Released: released, BeforeArrival: early}, err)
}

func (s msgServer) ResumeOrder(ctx context.Context, msg *types.MsgResumeOrder) (*types.MsgResumeOrderResponse, error) {
	return answer(&types.MsgResumeOrderResponse{}, s.k.ResumeOrder(sdk.UnwrapSDKContext(ctx), msg))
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
