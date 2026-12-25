package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/priceoracle/types"
)

type queryServer struct{ k *Keeper }

// NewQueryServerImpl returns the query service.
func NewQueryServerImpl(k *Keeper) types.QueryServer { return queryServer{k: k} }

func queryError(err error) error {
	if errors.Is(err, pledgeway.ErrNotFound) {
		return status.Error(codes.NotFound, err.Error())
	}
	return err
}

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	return &types.QueryParamsResponse{Params: params}, err
}

func (q queryServer) Feeds(ctx context.Context, _ *types.QueryFeedsRequest) (*types.QueryFeedsResponse, error) {
	feeds, err := q.k.feeds(sdk.UnwrapSDKContext(ctx))
	return &types.QueryFeedsResponse{Feeds: feeds}, err
}

func (q queryServer) GetPrice(goCtx context.Context, req *types.QueryGetPriceRequest) (*types.QueryGetPriceResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	now, height, blockTime := ctx.BlockHeight(), req.Height, int64(0)
	if height == 0 || height == now {
		height, blockTime = now, ctx.BlockTime().Unix()
	}
	if height < 0 || height > now || height < now-int64(params.HistoryBlocks) {
		return nil, status.Errorf(codes.InvalidArgument, "height must be from %d to %d", max(0, now-int64(params.HistoryBlocks)), now)
	}
	price, state, err := q.k.priceAt(ctx, req.Feed, height, blockTime)
	if err != nil {
		return nil, queryError(err)
	}
	res := &types.QueryGetPriceResponse{State: state, Height: height}
	if state != types.PriceState_PRICE_STATE_UNINITIALIZED {
		res.Price, res.AgeBlocks = &price, height-price.AppliedHeight
		if blockTime != 0 {
			res.AgeSeconds = blockTime - price.ObservedAt
		}
	}
	return res, nil
}

func (q queryServer) History(goCtx context.Context, req *types.QueryHistoryRequest) (*types.QueryHistoryResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if _, err := q.k.feed(ctx, req.Feed); err != nil {
		return nil, queryError(err)
	}
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	page := query.PageRequest{Limit: uint64(params.MaxPageSize)}
	if p := req.Pagination; p != nil {
		if p.Offset != 0 || p.CountTotal {
			// Both walk the whole list, however long it is.
			return nil, status.Error(codes.InvalidArgument, "page with a key, not with an offset or a total count")
		}
		page.Key, page.Reverse = p.Key, p.Reverse
		if p.Limit != 0 {
			page.Limit = min(p.Limit, page.Limit)
		}
	}
	prices, next, err := query.CollectionPaginate(ctx, q.k.Prices, &page,
		func(_ collections.Pair[string, int64], p types.Price) (types.Price, error) { return p, nil },
		query.WithCollectionPaginationPairPrefix[string, int64](req.Feed))
	return &types.QueryHistoryResponse{Prices: prices, Pagination: next}, err
}
