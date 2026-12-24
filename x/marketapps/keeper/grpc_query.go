package keeper

import (
	"context"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"

	"github.com/terra-money/core/v2/x/marketapps/types"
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

func (q queryServer) App(ctx context.Context, req *types.QueryAppRequest) (*types.QueryAppResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	a, err := q.k.Apps.Get(ctx, req.Id)
	return market.Answer(&types.QueryAppResponse{App: a}, market.NotFound(err, "app", req.Id))
}

func (q queryServer) Apps(ctx context.Context, req *types.QueryAppsRequest) (*types.QueryAppsResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	apps, next, err := query.CollectionPaginate(ctx, q.k.Apps, page, market.All[string, types.App])
	return market.Answer(&types.QueryAppsResponse{Apps: apps, Pagination: next}, err)
}

func (q queryServer) Version(ctx context.Context, req *types.QueryVersionRequest) (*types.QueryVersionResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	v, err := q.k.version(ctx, req.App, req.Number)
	if err != nil {
		return market.Answer[types.QueryVersionResponse](nil, err)
	}
	reasons, err := q.k.stopped(sdk.UnwrapSDKContext(ctx), v)
	return market.Answer(&types.QueryVersionResponse{Version: v, StoppedBy: reasons}, err)
}

func (q queryServer) Versions(ctx context.Context, req *types.QueryVersionsRequest) (*types.QueryVersionsResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	versions, next, err := query.CollectionPaginate(ctx, q.k.Versions, page, market.All[versionKey, types.Version],
		query.WithCollectionPaginationPairPrefix[string, uint32](req.App))
	return market.Answer(&types.QueryVersionsResponse{Versions: versions, Pagination: next}, err)
}

func (q queryServer) Binding(ctx context.Context, req *types.QueryBindingRequest) (*types.QueryBindingResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	b, err := q.k.Bindings.Get(ctx, collections.Join(req.Type, req.Version))
	return market.Answer(&types.QueryBindingResponse{Binding: b}, market.NotFound(err, "binding of", req.Type))
}

func (q queryServer) OpenIntent(ctx context.Context, req *types.QueryOpenIntentRequest) (*types.QueryOpenIntentResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	o, err := q.k.OpenIntents.Get(ctx, req.IntentId)
	return market.Answer(&types.QueryOpenIntentResponse{OpenIntent: o}, market.NotFound(err, "open intent", req.IntentId))
}
