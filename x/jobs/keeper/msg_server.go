package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/jobs/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the transaction service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

var _ types.MsgServer = msgServer{}

func (s msgServer) CreateClock(ctx context.Context, msg *types.MsgCreateClock) (*types.MsgCreateClockResponse, error) {
	if err := s.k.CreateClock(sdk.UnwrapSDKContext(ctx), msg); err != nil {
		return nil, err
	}
	return &types.MsgCreateClockResponse{}, nil
}

func (s msgServer) CreateLedger(ctx context.Context, msg *types.MsgCreateLedger) (*types.MsgCreateLedgerResponse, error) {
	if err := s.k.CreateLedger(sdk.UnwrapSDKContext(ctx), msg); err != nil {
		return nil, err
	}
	return &types.MsgCreateLedgerResponse{}, nil
}

func (s msgServer) SetWeights(ctx context.Context, msg *types.MsgSetWeights) (*types.MsgSetWeightsResponse, error) {
	total, from, err := s.k.SetWeights(sdk.UnwrapSDKContext(ctx), msg.Owner, msg.Ledger, msg.Weights)
	if err != nil {
		return nil, err
	}
	return &types.MsgSetWeightsResponse{Total: total, CountsFrom: from}, nil
}

func (s msgServer) CreateJob(ctx context.Context, msg *types.MsgCreateJob) (*types.MsgCreateJobResponse, error) {
	first, err := s.k.CreateJob(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgCreateJobResponse{FirstEpoch: first}, nil
}

func (s msgServer) FundJob(ctx context.Context, msg *types.MsgFundJob) (*types.MsgFundJobResponse, error) {
	if err := s.k.FundJob(sdk.UnwrapSDKContext(ctx), msg.Owner, msg.Job, msg.RewardReservation); err != nil {
		return nil, err
	}
	return &types.MsgFundJobResponse{}, nil
}

func (s msgServer) CancelJob(ctx context.Context, msg *types.MsgCancelJob) (*types.MsgCancelJobResponse, error) {
	last, err := s.k.CancelJob(sdk.UnwrapSDKContext(ctx), msg.Owner, msg.Job)
	if err != nil {
		return nil, err
	}
	return &types.MsgCancelJobResponse{FinalEpoch: last}, nil
}

func (s msgServer) RunJob(ctx context.Context, msg *types.MsgRunJob) (*types.MsgRunJobResponse, error) {
	done, existing, err := s.k.Run(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgRunJobResponse{Executions: done, Existing: existing}, nil
}

func (s msgServer) ClaimShare(ctx context.Context, msg *types.MsgClaimShare) (*types.MsgClaimShareResponse, error) {
	claim, existing, err := s.k.ClaimShare(sdk.UnwrapSDKContext(ctx), msg.Member, msg.Job, msg.Epoch)
	if err != nil {
		return nil, err
	}
	return &types.MsgClaimShareResponse{Claim: claim, Existing: existing}, nil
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
