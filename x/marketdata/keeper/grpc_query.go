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

	"github.com/terra-money/core/v2/x/marketdata/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type queryServer struct{ k *Keeper }

// NewQueryServerImpl returns the query service.
func NewQueryServerImpl(k *Keeper) types.QueryServer { return queryServer{k: k} }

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

func (q queryServer) Asset(ctx context.Context, req *types.QueryAssetRequest) (*types.QueryAssetResponse, error) {
	a, err := get(sdk.UnwrapSDKContext(ctx), q.k.Assets, "asset", types.Ref{Id: req.Id, Version: req.Version})
	if err != nil {
		return nil, answer(err)
	}
	binding, err := a.Bind()
	return &types.QueryAssetResponse{Asset: a, Binding: binding}, err
}

func (q queryServer) AssetByReference(ctx context.Context, req *types.QueryAssetByReferenceRequest) (*types.QueryAssetResponse, error) {
	return q.Asset(ctx, &types.QueryAssetRequest{Id: types.AssetID(req.ChainId, req.Kind, req.Reference)})
}

func (q queryServer) Source(ctx context.Context, req *types.QuerySourceRequest) (*types.QuerySourceResponse, error) {
	s, err := get(sdk.UnwrapSDKContext(ctx), q.k.Sources, "source", types.Ref{Id: req.Id, Version: req.Version})
	return &types.QuerySourceResponse{Source: s}, answer(err)
}

func (q queryServer) Observation(ctx context.Context, req *types.QueryObservationRequest) (*types.QueryObservationResponse, error) {
	o, err := q.k.Observe(sdk.UnwrapSDKContext(ctx), types.Ref{Id: req.Id, Version: req.Version})
	return &types.QueryObservationResponse{Observation: o}, answer(err)
}

func (q queryServer) Quote(ctx context.Context, req *types.QueryQuoteRequest) (*types.QueryQuoteResponse, error) {
	if len(req.AmountIn) > 40 {
		return nil, status.Error(codes.InvalidArgument, "amount_in is too long")
	}
	amount, ok := sdkmath.NewIntFromString(req.AmountIn)
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "amount_in is not a whole number")
	}
	quote, err := q.k.Quote(sdk.UnwrapSDKContext(ctx), types.Ref{Id: req.Id, Version: req.Version}, req.SellBase, amount)
	return &types.QueryQuoteResponse{Quote: quote}, answer(err)
}

func (q queryServer) Calendar(goCtx context.Context, req *types.QueryCalendarRequest) (*types.QueryCalendarResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	c, err := get(ctx, q.k.Calendars, "calendar", types.Ref{Id: req.Id, Version: req.Version})
	if err != nil {
		return nil, answer(err)
	}
	halt, found, err := lookup(ctx, q.k.Halts, c.Id)
	res := &types.QueryCalendarResponse{Calendar: c, Open: c.OpenAt(ctx.BlockTime().Unix()) && !halt.Halted}
	if found {
		res.Halt = &halt
	}
	return res, err
}

// list returns one page of a map. Offsets and totals walk the whole list,
// however long it is, so they are refused.
func list[K, V any](ctx context.Context, k *Keeper, m collections.Map[K, V], p *query.PageRequest) ([]V, *query.PageResponse, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, nil, err
	}
	page := &query.PageRequest{Limit: uint64(params.MaxPageSize)}
	if p != nil {
		if p.Offset != 0 || p.CountTotal {
			return nil, nil, status.Error(codes.InvalidArgument, "page with a key, not with an offset or a total count")
		}
		page.Key, page.Reverse = p.Key, p.Reverse
		if p.Limit != 0 {
			page.Limit = min(p.Limit, page.Limit)
		}
	}
	return query.CollectionPaginate(ctx, m, page, func(_ K, v V) (V, error) { return v, nil })
}

func (q queryServer) Assets(ctx context.Context, req *types.QueryAssetsRequest) (*types.QueryAssetsResponse, error) {
	assets, next, err := list(ctx, q.k, q.k.Assets, req.Pagination)
	return &types.QueryAssetsResponse{Assets: assets, Pagination: next}, err
}

func (q queryServer) Sources(ctx context.Context, req *types.QuerySourcesRequest) (*types.QuerySourcesResponse, error) {
	sources, next, err := list(ctx, q.k, q.k.Sources, req.Pagination)
	return &types.QuerySourcesResponse{Sources: sources, Pagination: next}, err
}

func (q queryServer) Pins(ctx context.Context, req *types.QueryPinsRequest) (*types.QueryPinsResponse, error) {
	pins, next, err := list(ctx, q.k, q.k.Pins, req.Pagination)
	return &types.QueryPinsResponse{Pins: pins, Pagination: next}, err
}
