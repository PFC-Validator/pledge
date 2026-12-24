package keeper

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/liquidity/types"
)

type msgServer struct{ k *Keeper }

var _ types.MsgServer = msgServer{}

// NewMsgServerImpl returns the module's message service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

// answer drops the response of a call that failed.
func answer[T any](res *T, err error) (*T, error) {
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s msgServer) CreateMandate(ctx context.Context, msg *types.MsgCreateMandate) (*types.MsgCreateMandateResponse, error) {
	return answer(s.k.CreateMandate(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) ScheduleConfig(ctx context.Context, msg *types.MsgScheduleConfig) (*types.MsgScheduleConfigResponse, error) {
	return answer(s.k.ScheduleConfig(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) ProposePlan(ctx context.Context, msg *types.MsgProposePlan) (*types.MsgProposePlanResponse, error) {
	return answer(s.k.ProposePlan(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) CancelConfig(ctx context.Context, msg *types.MsgCancelConfig) (*types.MsgCancelConfigResponse, error) {
	return answer(&types.MsgCancelConfigResponse{}, s.k.CancelConfig(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) ApprovePlan(ctx context.Context, msg *types.MsgApprovePlan) (*types.MsgApprovePlanResponse, error) {
	return answer(&types.MsgApprovePlanResponse{}, s.k.ApprovePlan(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) CancelPlan(ctx context.Context, msg *types.MsgCancelPlan) (*types.MsgCancelPlanResponse, error) {
	return answer(&types.MsgCancelPlanResponse{}, s.k.CancelPlan(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) SetStopped(ctx context.Context, msg *types.MsgSetStopped) (*types.MsgSetStoppedResponse, error) {
	return answer(&types.MsgSetStoppedResponse{}, s.k.SetStopped(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) UpdateParams(ctx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	return answer(&types.MsgUpdateParamsResponse{}, s.k.UpdateParams(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) Tick(ctx context.Context, msg *types.MsgTick) (*types.MsgTickResponse, error) {
	epoch, err := s.k.Tick(sdk.UnwrapSDKContext(ctx), msg)
	return answer(&types.MsgTickResponse{Epoch: epoch}, err)
}
