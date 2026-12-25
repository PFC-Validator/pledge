package keeper

import (
	"context"
	"errors"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/ticker/types"
)

type queryServer struct{ k *Keeper }

// NewQueryServerImpl returns the query service.
func NewQueryServerImpl(k *Keeper) types.QueryServer { return queryServer{k: k} }

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	return &types.QueryParamsResponse{Params: params}, err
}

func (q queryServer) Targets(goCtx context.Context, _ *types.QueryTargetsRequest) (*types.QueryTargetsResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	targets, err := q.k.targets(ctx)
	if err != nil {
		return nil, err
	}
	capacity, err := q.k.CheckCapacity(ctx)
	return &types.QueryTargetsResponse{Targets: targets, Capacity: capacity}, err
}

func (q queryServer) Target(ctx context.Context, req *types.QueryTargetRequest) (*types.QueryTargetResponse, error) {
	t, err := q.k.target(sdk.UnwrapSDKContext(ctx), req.Id)
	if errors.Is(err, pledgeway.ErrNotFound) {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	return &types.QueryTargetResponse{Target: t}, err
}
