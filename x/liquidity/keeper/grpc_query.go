package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/liquidity/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type queryServer struct{ k *Keeper }

var _ types.QueryServer = queryServer{}

// NewQueryServerImpl returns the module's query service.
func NewQueryServerImpl(k *Keeper) types.QueryServer { return queryServer{k: k} }

// asStatus gives a client the gRPC code for a missing object.
func asStatus(err error) error {
	if errors.Is(err, pledgeway.ErrNotFound) {
		return status.Error(codes.NotFound, err.Error())
	}
	return err
}

// paged reads one page. A count or an offset would read every entry.
func paged[K, V any](q queryServer, ctx context.Context, table collections.Map[K, V], req *query.PageRequest, opts ...func(*query.CollectionsPaginateOptions[K])) ([]V, *query.PageResponse, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, nil, err
	}
	bounded := &query.PageRequest{Limit: uint64(params.MaxPageSize)}
	if req != nil {
		if req.Offset > 0 || req.CountTotal {
			return nil, nil, status.Error(codes.InvalidArgument, "page by key, without an offset or a count")
		}
		if req.Limit > 0 && req.Limit < bounded.Limit {
			bounded.Limit = req.Limit
		}
		bounded.Key, bounded.Reverse = req.Key, req.Reverse
	}
	return query.CollectionPaginate(ctx, table, bounded, func(_ K, v V) (V, error) { return v, nil }, opts...)
}

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	return &types.QueryParamsResponse{Params: params}, err
}

func (q queryServer) Mandate(ctx context.Context, req *types.QueryMandateRequest) (*types.QueryMandateResponse, error) {
	m, err := q.k.GetMandate(sdk.UnwrapSDKContext(ctx), req.Id)
	return &types.QueryMandateResponse{Mandate: m}, asStatus(err)
}

func (q queryServer) Mandates(ctx context.Context, req *types.QueryMandatesRequest) (*types.QueryMandatesResponse, error) {
	mandates, page, err := paged(q, ctx, q.k.Mandates, req.Pagination)
	return &types.QueryMandatesResponse{Mandates: mandates, Pagination: page}, err
}

// Valuation is what the next step would work with.
func (q queryServer) Valuation(ctx context.Context, req *types.QueryValuationRequest) (*types.QueryValuationResponse, error) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	m, err := q.k.GetMandate(sdkCtx, req.Mandate)
	if err != nil {
		return nil, asStatus(err)
	}
	p, err := q.k.valuation(sdkCtx, m)
	if err != nil {
		return nil, err
	}
	res := &types.QueryValuationResponse{Value: p.total, Idle: p.idleValue, Simulated: p.simulated}
	for i, h := range p.positions {
		res.Positions = append(res.Positions, types.PositionValue{
			Venue: m.Config.Positions[i].Venue, Value: h.value, DivergenceBps: p.divergence(h.pool),
		})
	}
	return res, nil
}

func (q queryServer) Receipts(ctx context.Context, req *types.QueryReceiptsRequest) (*types.QueryReceiptsResponse, error) {
	if _, err := q.k.GetMandate(sdk.UnwrapSDKContext(ctx), req.Mandate); err != nil {
		return nil, asStatus(err)
	}
	receipts, page, err := paged(q, ctx, q.k.Receipts, req.Pagination, query.WithCollectionPaginationPairPrefix[string, uint64](req.Mandate))
	return &types.QueryReceiptsResponse{Receipts: receipts, Pagination: page}, err
}
