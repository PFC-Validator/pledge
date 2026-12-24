package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/dispatch/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type queryServer struct{ k *Keeper }

// NewQueryServerImpl returns the query service.
func NewQueryServerImpl(k *Keeper) types.QueryServer { return queryServer{k} }

var _ types.QueryServer = queryServer{}

func answer(err error) error {
	if errors.Is(err, pledgeway.ErrNotFound) {
		return status.Error(codes.NotFound, err.Error())
	}
	return err
}

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	return &types.QueryParamsResponse{Params: params}, err
}

func (q queryServer) Runtimes(context.Context, *types.QueryRuntimesRequest) (*types.QueryRuntimesResponse, error) {
	res := &types.QueryRuntimesResponse{}
	for _, r := range []types.Runtime{types.Runtime_RUNTIME_NATIVE, types.Runtime_RUNTIME_WASM, types.Runtime_RUNTIME_EVM} {
		res.Runtimes = append(res.Runtimes, q.k.runtimes[r].Info())
	}
	return res, nil
}

func (q queryServer) Binding(ctx context.Context, req *types.QueryBindingRequest) (*types.QueryBindingResponse, error) {
	b, err := q.k.binding(ctx, req.Id)
	if err != nil {
		return nil, answer(err)
	}
	res := &types.QueryBindingResponse{Binding: b}
	if b.State == types.BindingState_BINDING_STATE_ACTIVE {
		if _, _, err := q.k.usable(sdk.UnwrapSDKContext(ctx), b.Id); err != nil {
			res.Held = err.Error()
		}
	}
	return res, nil
}

// page applies max_page_size and refuses to count the whole table.
func (q queryServer) page(ctx context.Context, asked *query.PageRequest) (*query.PageRequest, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	var p query.PageRequest
	if asked != nil {
		p = *asked
	}
	if limit := uint64(params.MaxPageSize); p.Limit == 0 || p.Limit > limit {
		p.Limit = limit
	}
	p.CountTotal = false
	return &p, nil
}

func (q queryServer) Bindings(ctx context.Context, req *types.QueryBindingsRequest) (*types.QueryBindingsResponse, error) {
	p, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	bindings, next, err := query.CollectionPaginate(ctx, q.k.Bindings, p,
		func(_ string, b types.Binding) (types.Binding, error) { return b, nil })
	return &types.QueryBindingsResponse{Bindings: bindings, Pagination: next}, err
}

func (q queryServer) Call(ctx context.Context, req *types.QueryCallRequest) (*types.QueryCallResponse, error) {
	if err := types.ValidateCallID(req.Id); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	c, err := q.k.call(ctx, req.Id)
	if err != nil {
		return nil, answer(err)
	}
	res := &types.QueryCallResponse{Call: c}
	if c.Receipt != nil {
		if res.ReceiptHash, err = c.Receipt.Hash(); err != nil {
			return nil, err
		}
	}
	if c.ReplyState == types.ReplyState_REPLY_STATE_PENDING {
		params, err := q.k.Params.Get(ctx)
		if err != nil {
			return nil, err
		}
		res.AwaitingConfirmation = sdk.UnwrapSDKContext(ctx).BlockHeight()-c.Receipt.Height >= int64(params.StallBlocks)
	}
	return res, nil
}

func (q queryServer) Calls(ctx context.Context, req *types.QueryCallsRequest) (*types.QueryCallsResponse, error) {
	if _, err := q.k.binding(ctx, req.Origin); err != nil {
		return nil, answer(err)
	}
	p, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	calls, next, err := query.CollectionPaginate(ctx, q.k.ByOrigin, p,
		func(key collections.Pair[string, string], _ collections.NoValue) (types.Call, error) {
			return q.k.call(ctx, key.K2())
		},
		query.WithCollectionPaginationPairPrefix[string, string](req.Origin))
	return &types.QueryCallsResponse{Calls: calls, Pagination: next}, err
}

func (q queryServer) Caller(_ context.Context, req *types.QueryCallerRequest) (*types.QueryCallerResponse, error) {
	if _, err := pledgeway.Address("address", req.Address); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if rt, err := q.k.runtime(req.Runtime); err != nil || !rt.Info().Available {
		return nil, status.Error(codes.InvalidArgument, "this chain does not have that runtime")
	}
	return &types.QueryCallerResponse{Caller: types.Caller(req.Runtime, req.Address).String(), Replier: types.Replier().String()}, nil
}
