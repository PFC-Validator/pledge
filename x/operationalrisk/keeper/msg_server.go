package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the transaction service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

var _ types.MsgServer = msgServer{}

func (s msgServer) RegisterScope(ctx context.Context, msg *types.MsgRegisterScope) (*types.MsgRegisterScopeResponse, error) {
	return &types.MsgRegisterScopeResponse{}, s.k.RegisterScope(sdk.UnwrapSDKContext(ctx), msg)
}

func (s msgServer) UpdateScopeVersion(ctx context.Context, msg *types.MsgUpdateScopeVersion) (*types.MsgUpdateScopeVersionResponse, error) {
	return s.k.UpdateScopeVersion(sdk.UnwrapSDKContext(ctx), msg)
}

func (s msgServer) ApproveScopeVersion(ctx context.Context, msg *types.MsgApproveScopeVersion) (*types.MsgApproveScopeVersionResponse, error) {
	return &types.MsgApproveScopeVersionResponse{}, s.k.ApproveScopeVersion(sdk.UnwrapSDKContext(ctx), msg)
}

func (s msgServer) CancelScopeVersion(ctx context.Context, msg *types.MsgCancelScopeVersion) (*types.MsgCancelScopeVersionResponse, error) {
	return &types.MsgCancelScopeVersionResponse{}, s.k.CancelScopeVersion(sdk.UnwrapSDKContext(ctx), msg)
}

func (s msgServer) SubmitSignal(ctx context.Context, msg *types.MsgSubmitSignal) (*types.MsgSubmitSignalResponse, error) {
	outcome, incidents, err := s.k.observe(sdk.UnwrapSDKContext(ctx), msg.Producer, msg.Scope, msg.Observation)
	return &types.MsgSubmitSignalResponse{Outcome: outcome, Incidents: incidents}, err
}

func (s msgServer) Trip(ctx context.Context, msg *types.MsgTrip) (*types.MsgTripResponse, error) {
	id, recorded, err := s.k.Trip(sdk.UnwrapSDKContext(ctx), msg)
	return &types.MsgTripResponse{Incident: id, Recorded: recorded}, err
}

func (s msgServer) AuthorizeAndConsume(goCtx context.Context, msg *types.MsgAuthorizeAndConsume) (*types.MsgAuthorizeAndConsumeResponse, error) {
	op, replayed, err := s.charge(goCtx, msg.Handler, msg.Request, consume)
	return &types.MsgAuthorizeAndConsumeResponse{Operation: op, Replayed: replayed}, err
}

func (s msgServer) ReserveRisk(goCtx context.Context, msg *types.MsgReserveRisk) (*types.MsgReserveRiskResponse, error) {
	op, replayed, err := s.charge(goCtx, msg.Handler, msg.Request, reserve)
	return &types.MsgReserveRiskResponse{Operation: op, Replayed: replayed}, err
}

func (s msgServer) charge(goCtx context.Context, handler string, req types.Request, how charging) (types.Operation, bool, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	caller, err := s.k.caller(ctx, handler)
	if err != nil {
		return types.Operation{}, false, err
	}
	return s.k.charge(ctx, caller, req, how)
}

func (s msgServer) CommitRisk(goCtx context.Context, msg *types.MsgCommitRisk) (*types.MsgCommitRiskResponse, error) {
	op, replayed, err := s.settle(goCtx, msg.Handler, msg.Settlement, false)
	return &types.MsgCommitRiskResponse{Operation: op, Replayed: replayed}, err
}

func (s msgServer) ReleaseRisk(goCtx context.Context, msg *types.MsgReleaseRisk) (*types.MsgReleaseRiskResponse, error) {
	op, replayed, err := s.settle(goCtx, msg.Handler, msg.Settlement, true)
	return &types.MsgReleaseRiskResponse{Operation: op, Replayed: replayed}, err
}

func (s msgServer) settle(goCtx context.Context, handler string, settlement types.Settlement, release bool) (types.Operation, bool, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	caller, err := s.k.caller(ctx, handler)
	if err != nil {
		return types.Operation{}, false, err
	}
	return s.k.settle(ctx, caller, settlement, release)
}

func (s msgServer) Reconcile(ctx context.Context, msg *types.MsgReconcile) (*types.MsgReconcileResponse, error) {
	return &types.MsgReconcileResponse{}, s.k.reconcile(sdk.UnwrapSDKContext(ctx), msg.Reconciler, msg.Scope, msg.Commitment, msg.SnapshotHeight, msg.OpenReservations)
}

func (s msgServer) RequestRecovery(ctx context.Context, msg *types.MsgRequestRecovery) (*types.MsgRequestRecoveryResponse, error) {
	r, err := s.k.RequestRecovery(sdk.UnwrapSDKContext(ctx), msg)
	return &types.MsgRequestRecoveryResponse{RecoveryId: r.Id, EarliestHeight: r.EarliestHeight, ExpiryHeight: r.ExpiryHeight}, err
}

func (s msgServer) ApproveRecovery(ctx context.Context, msg *types.MsgApproveRecovery) (*types.MsgApproveRecoveryResponse, error) {
	n, err := s.k.ApproveRecovery(sdk.UnwrapSDKContext(ctx), msg)
	return &types.MsgApproveRecoveryResponse{Approvals: n}, err
}

func (s msgServer) FinalizeRecovery(ctx context.Context, msg *types.MsgFinalizeRecovery) (*types.MsgFinalizeRecoveryResponse, error) {
	return &types.MsgFinalizeRecoveryResponse{}, s.k.FinalizeRecovery(sdk.UnwrapSDKContext(ctx), msg.RecoveryId)
}

func (s msgServer) CancelRecovery(ctx context.Context, msg *types.MsgCancelRecovery) (*types.MsgCancelRecoveryResponse, error) {
	return &types.MsgCancelRecoveryResponse{}, s.k.CancelRecovery(sdk.UnwrapSDKContext(ctx), msg)
}

func (s msgServer) UpdateParams(ctx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	if msg.Authority != s.k.authority {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s can change the parameters", s.k.authority)
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	return &types.MsgUpdateParamsResponse{}, s.k.Params.Set(ctx, msg.Params)
}
