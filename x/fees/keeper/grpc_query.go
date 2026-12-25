package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/fees/types"
)

type queryServer struct{ k *Keeper }

// NewQueryServerImpl returns the query service.
func NewQueryServerImpl(k *Keeper) types.QueryServer { return queryServer{k: k} }

func missing(err error, what string) error {
	if errors.Is(err, collections.ErrNotFound) {
		return status.Errorf(codes.NotFound, "no such %s", what)
	}
	return err
}

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	return &types.QueryParamsResponse{Params: params}, err
}

func (q queryServer) Schedule(ctx context.Context, _ *types.QueryScheduleRequest) (*types.QueryScheduleResponse, error) {
	active, pending, err := q.k.schedules(sdk.UnwrapSDKContext(ctx))
	return &types.QueryScheduleResponse{Active: active, Pending: pending}, err
}

func (q queryServer) ScheduleRevision(ctx context.Context, req *types.QueryScheduleRevisionRequest) (*types.QueryScheduleRevisionResponse, error) {
	s, err := q.k.Schedules.Get(ctx, req.Revision)
	return &types.QueryScheduleRevisionResponse{Schedule: s}, missing(err, "revision")
}

func (q queryServer) Preview(goCtx context.Context, req *types.QueryPreviewRequest) (*types.QueryPreviewResponse, error) {
	basis := sdk.Coin{Denom: req.BasisDenom, Amount: sdkmath.ZeroInt()}
	if req.BasisAmount != "" {
		if len(req.BasisAmount) > 40 {
			return nil, status.Error(codes.InvalidArgument, "basis_amount is too long")
		}
		v, ok := sdkmath.NewIntFromString(req.BasisAmount)
		if !ok {
			return nil, status.Error(codes.InvalidArgument, "basis_amount is not a whole number")
		}
		basis.Amount = v
	}
	active, pending, err := q.k.schedules(sdk.UnwrapSDKContext(goCtx))
	if err != nil {
		return nil, err
	}
	now, err := quote(active, req.Module, req.Action, req.Instance, basis, req.FeeDenom)
	if err != nil {
		return nil, err
	}
	res := &types.QueryPreviewResponse{Active: now}
	if pending != nil {
		res.PendingHeight = pending.EffectiveHeight
		if next, err := quote(*pending, req.Module, req.Action, req.Instance, basis, req.FeeDenom); err == nil {
			res.Pending = &next
		}
	}
	return res, nil
}

func (q queryServer) Coverage(ctx context.Context, _ *types.QueryCoverageRequest) (*types.QueryCoverageResponse, error) {
	active, _, err := q.k.schedules(sdk.UnwrapSDKContext(ctx))
	if err != nil {
		return nil, err
	}
	res := &types.QueryCoverageResponse{Revision: active.Revision}
	for _, a := range types.Catalogue() {
		c := types.ActionCoverage{Module: a.Module, Action: a.Name, Class: a.Class}
		c.Collects = a.Class == types.Class_CLASS_BILLABLE && q.k.collectors[a.Module]
		for _, r := range active.Rules {
			if r.Module == a.Module && r.Action == a.Name {
				c.Rules = append(c.Rules, r)
			}
		}
		res.Actions = append(res.Actions, c)
	}
	return res, nil
}

func (q queryServer) Receipt(ctx context.Context, req *types.QueryReceiptRequest) (*types.QueryReceiptResponse, error) {
	r, err := q.k.Receipts.Get(ctx, collections.Join3(req.Module, req.Operation, req.Fill))
	return &types.QueryReceiptResponse{Receipt: r}, missing(err, "receipt")
}

// page limits a request to the parameters. Offsets and totals walk the whole
// list, however long it is, so they are refused.
func (q queryServer) page(ctx context.Context, p *query.PageRequest) (*query.PageRequest, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	out := &query.PageRequest{Limit: uint64(params.MaxPageSize)}
	if p != nil {
		if p.Offset != 0 || p.CountTotal {
			return nil, status.Error(codes.InvalidArgument, "page with a key, not with an offset or a total count")
		}
		out.Key, out.Reverse = p.Key, p.Reverse
		if p.Limit != 0 {
			out.Limit = min(p.Limit, out.Limit)
		}
	}
	return out, nil
}

// list returns one page of a map.
func list[K, V any](ctx context.Context, q queryServer, m collections.Map[K, V], p *query.PageRequest, opts ...func(*query.CollectionsPaginateOptions[K])) ([]V, *query.PageResponse, error) {
	page, err := q.page(ctx, p)
	if err != nil {
		return nil, nil, err
	}
	return query.CollectionPaginate(ctx, m, page, func(_ K, v V) (V, error) { return v, nil }, opts...)
}

func (q queryServer) Receipts(ctx context.Context, req *types.QueryReceiptsRequest) (*types.QueryReceiptsResponse, error) {
	receipts, next, err := list(ctx, q, q.k.Receipts, req.Pagination, func(o *query.CollectionsPaginateOptions[tripleKey]) {
		prefix := collections.TriplePrefix[string, string, string](req.Module)
		o.Prefix = &prefix
	})
	return &types.QueryReceiptsResponse{Receipts: receipts, Pagination: next}, err
}

func (q queryServer) Reservations(ctx context.Context, req *types.QueryReservationsRequest) (*types.QueryReservationsResponse, error) {
	reservations, next, err := list(ctx, q, q.k.Reservations, req.Pagination, query.WithCollectionPaginationPairPrefix[string, string](req.Module))
	return &types.QueryReservationsResponse{Reservations: reservations, Pagination: next}, err
}

func (q queryServer) Allocation(goCtx context.Context, _ *types.QueryAllocationRequest) (*types.QueryAllocationResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	calendar, active, pending, err := q.k.policies(ctx)
	if err != nil {
		return nil, err
	}
	paused, err := q.k.pausedAt(ctx, ctx.BlockHeight())
	if err != nil {
		return nil, err
	}
	next, _, err := q.k.nextPeriod(ctx)
	return &types.QueryAllocationResponse{Active: active, Pending: pending, Calendar: calendar, Paused: paused, NextPeriod: next, PreviewOnly: true}, err
}

func (q queryServer) Close(ctx context.Context, req *types.QueryCloseRequest) (*types.QueryCloseResponse, error) {
	c, err := q.k.Closes.Get(ctx, req.Period)
	return &types.QueryCloseResponse{Close: c}, missing(err, "close")
}

func (q queryServer) Awards(ctx context.Context, req *types.QueryAwardsRequest) (*types.QueryAwardsResponse, error) {
	awards, next, err := list(ctx, q, q.k.Awards, req.Pagination)
	return &types.QueryAwardsResponse{Awards: awards, Pagination: next}, err
}

func (q queryServer) Drifts(ctx context.Context, req *types.QueryDriftsRequest) (*types.QueryDriftsResponse, error) {
	drifts, next, err := list(ctx, q, q.k.Drifts, req.Pagination)
	return &types.QueryDriftsResponse{Drifts: drifts, Pagination: next}, err
}
