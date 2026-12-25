package keeper

import (
	"context"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"

	"github.com/terra-money/core/v2/x/marketprivacy/types"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

type queryServer struct{ k *Keeper }

// NewQueryServerImpl returns the query service.
func NewQueryServerImpl(k *Keeper) types.QueryServer { return queryServer{k: k} }

var _ types.QueryServer = queryServer{}

func (q queryServer) page(ctx context.Context, asked *query.PageRequest) (*query.PageRequest, error) {
	p, err := q.k.Params.Get(ctx)
	return market.Page(asked, p.MaxPageSize), err
}

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	p, err := q.k.Params.Get(ctx)
	return market.Answer(&types.QueryParamsResponse{Params: p}, err)
}

func (q queryServer) Profiles(context.Context, *types.QueryProfilesRequest) (*types.QueryProfilesResponse, error) {
	return &types.QueryProfilesResponse{Profiles: types.Profiles()}, nil
}

func (q queryServer) Venue(c context.Context, req *types.QueryVenueRequest) (*types.QueryVenueResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	ctx := sdk.UnwrapSDKContext(c)
	v, err := q.k.venue(ctx, req.Market)
	schedule, _ := v.Current(ctx.BlockHeight())
	return market.Answer(&types.QueryVenueResponse{Venue: v, Schedule: schedule}, err)
}

func (q queryServer) Venues(ctx context.Context, req *types.QueryVenuesRequest) (*types.QueryVenuesResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	venues, next, err := query.CollectionPaginate(ctx, q.k.Venues, page, market.All[string, types.Venue])
	return market.Answer(&types.QueryVenuesResponse{Venues: venues, Pagination: next}, err)
}

func (q queryServer) Round(ctx context.Context, req *types.QueryRoundRequest) (*types.QueryRoundResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	_, r, schedule, err := q.k.round(sdk.UnwrapSDKContext(ctx), req.Market, req.Number)
	return market.Answer(&types.QueryRoundResponse{Round: r, Schedule: schedule}, err)
}

func (q queryServer) Commitments(ctx context.Context, req *types.QueryCommitmentsRequest) (*types.QueryCommitmentsResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	entries, next, err := query.CollectionPaginate(ctx, q.k.Commitments, page, market.All[entryKey, types.Commitment],
		query.WithCollectionPaginationPairPrefix[roundKey, uint64](collections.Join(req.Market, req.Round)))
	return market.Answer(&types.QueryCommitmentsResponse{Commitments: entries, Pagination: next}, err)
}

func (q queryServer) Reveals(ctx context.Context, req *types.QueryRevealsRequest) (*types.QueryRevealsResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	reveals, next, err := query.CollectionPaginate(ctx, q.k.Reveals, page, market.All[entryKey, types.Reveal],
		query.WithCollectionPaginationPairPrefix[roundKey, uint64](collections.Join(req.Market, req.Round)))
	return market.Answer(&types.QueryRevealsResponse{Reveals: reveals, Pagination: next}, err)
}
