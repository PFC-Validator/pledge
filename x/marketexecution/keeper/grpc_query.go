package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type queryServer struct{ k *Keeper }

// NewQueryServerImpl returns the query service.
func NewQueryServerImpl(k *Keeper) types.QueryServer { return queryServer{k: k} }

var _ types.QueryServer = queryServer{}

var errEmptyRequest = status.Error(codes.InvalidArgument, "empty request")

func queryError(err error) error {
	if errors.Is(err, pledgeway.ErrNotFound) || errors.Is(err, collections.ErrNotFound) {
		return status.Error(codes.NotFound, err.Error())
	}
	return err
}

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	return answer(&types.QueryParamsResponse{Params: params}, queryError(err))
}

func (q queryServer) page(ctx context.Context, req *query.PageRequest) (*query.PageRequest, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, queryError(err)
	}
	page := query.PageRequest{}
	if req != nil {
		page = *req
	}
	// A total would read every record whatever the limit.
	page.CountTotal = false
	if most := uint64(params.MaxPageSize); page.Limit == 0 || page.Limit > most {
		page.Limit = most
	}
	return &page, nil
}

func (q queryServer) Market(ctx context.Context, req *types.QueryMarketRequest) (*types.QueryMarketResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	m, err := q.k.market(sdk.UnwrapSDKContext(ctx), req.Id)
	return answer(&types.QueryMarketResponse{Market: m}, queryError(err))
}

func (q queryServer) Markets(ctx context.Context, req *types.QueryMarketsRequest) (*types.QueryMarketsResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.Markets, page, func(_ string, m types.Market) (types.Market, error) { return m, nil })
	return answer(&types.QueryMarketsResponse{Markets: list, Pagination: next}, err)
}

func (q queryServer) Order(ctx context.Context, req *types.QueryOrderRequest) (*types.QueryOrderResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	o, err := q.k.order(sdk.UnwrapSDKContext(ctx), req.Id)
	return answer(&types.QueryOrderResponse{Order: o}, queryError(err))
}

func (q queryServer) Orders(ctx context.Context, req *types.QueryOrdersRequest) (*types.QueryOrdersResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.OrdersByAccount, page,
		func(key pairKey, _ collections.NoValue) (types.Order, error) { return q.k.Orders.Get(ctx, key.K2()) },
		query.WithCollectionPaginationPairPrefix[string, string](req.Principal))
	return answer(&types.QueryOrdersResponse{Orders: list, Pagination: next}, err)
}

// Book adds up the open orders at each price, as many of each side as can take
// part in one batch.
// The number of the last batch and the height tell where to go on from.
func (q queryServer) Book(c context.Context, req *types.QueryBookRequest) (*types.QueryBookResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	ctx := sdk.UnwrapSDKContext(c)
	m, err := q.k.market(ctx, req.Market)
	if err != nil {
		return nil, queryError(err)
	}
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	res := &types.QueryBookResponse{LastBatch: m.LastBatch, Height: ctx.BlockHeight()}
	for _, side := range []struct {
		side   types.Side
		levels *[]types.Level
	}{{types.Side_SIDE_BUY, &res.Bids}, {types.Side_SIDE_SELL, &res.Asks}} {
		read := uint32(0)
		if err := q.k.Book.Walk(ctx, collections.NewSuperPrefixedQuadRange[string, int32, uint64, uint64](m.Id, int32(side.side)), func(_ bookKey, id string) (bool, error) {
			o, err := q.k.order(ctx, id)
			if err != nil {
				return true, err
			}
			levels := *side.levels
			if last := len(levels) - 1; last >= 0 && levels[last].Price == o.Terms.Price {
				levels[last].Lots, levels[last].Orders = levels[last].Lots+o.Left(), levels[last].Orders+1
			} else {
				*side.levels = append(levels, types.Level{Price: o.Terms.Price, Lots: o.Left(), Orders: 1})
			}
			read++
			return read >= params.MaxBatchOrders, nil
		}); err != nil {
			return nil, err
		}
	}
	return res, nil
}

// Preview answers with what the rules make of the book as it stands, for a
// solver to compare with its own result.
func (q queryServer) Preview(c context.Context, req *types.QueryPreviewRequest) (*types.QueryPreviewResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	ctx := sdk.UnwrapSDKContext(c)
	m, err := q.k.market(ctx, req.Market)
	if err != nil {
		return nil, queryError(err)
	}
	// The next block can settle what is in this one.
	ctx = ctx.WithBlockHeight(ctx.BlockHeight() + 1)
	res := &types.QueryPreviewResponse{NextHeight: ctx.BlockHeight()}
	for i, newest := range m.Waves(max(ctx.BlockHeight(), m.NextBatch())) {
		b, err := q.k.newBook(ctx, newest)
		if err != nil {
			return nil, err
		}
		if res.Result, err = q.k.propose(ctx, m, b); err != nil {
			return nil, err
		}
		for _, r := range b.removals() {
			res.Unsettleable = append(res.Unsettleable, r.order)
		}
		if i > 0 || m.RunSequence == 0 {
			res.NextHeight = max(res.NextHeight, m.NextBatch())
		}
		if res.Result.Lots > 0 || len(res.Unsettleable) > 0 {
			break
		}
	}
	res.Digest, err = res.Result.Hash()
	return answer(res, err)
}

func (q queryServer) Batch(ctx context.Context, req *types.QueryBatchRequest) (*types.QueryBatchResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	b, err := q.k.Batches.Get(ctx, collections.Join(req.Market, req.Number))
	return answer(&types.QueryBatchResponse{Batch: b}, queryError(err))
}

func (q queryServer) BatchFills(ctx context.Context, req *types.QueryBatchFillsRequest) (*types.QueryBatchFillsResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.Fills, page,
		func(_ fillKey, f types.Fill) (types.Fill, error) { return f, nil },
		func(o *query.CollectionsPaginateOptions[fillKey]) {
			prefix := collections.TripleSuperPrefix[string, uint64, string](req.Market, req.Number)
			o.Prefix = &prefix
		})
	return answer(&types.QueryBatchFillsResponse{Fills: list, Pagination: next}, err)
}

func (q queryServer) OrderFills(c context.Context, req *types.QueryOrderFillsRequest) (*types.QueryOrderFillsResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	ctx := sdk.UnwrapSDKContext(c)
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	o, err := q.k.order(ctx, req.OrderId)
	if err != nil {
		return nil, queryError(err)
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.FillsByOrder, page,
		func(key orderFillKey, _ collections.NoValue) (types.Fill, error) {
			return q.k.Fills.Get(ctx, collections.Join3(o.Terms.Market, key.K2(), o.Id))
		}, query.WithCollectionPaginationPairPrefix[string, uint64](o.Id))
	return answer(&types.QueryOrderFillsResponse{Fills: list, Pagination: next}, err)
}

func (q queryServer) Trade(ctx context.Context, req *types.QueryTradeRequest) (*types.QueryTradeResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	t, err := q.k.Trades.Get(ctx, req.AcceptId)
	return answer(&types.QueryTradeResponse{Trade: t}, queryError(err))
}

// Fee answers with what a new order has to sign. An empty market asks for
// quotes.
func (q queryServer) Fee(ctx context.Context, req *types.QueryFeeRequest) (*types.QueryFeeResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	market := req.Market
	if market == "" {
		market = types.QuoteMarket
	}
	revision, bps, err := q.k.fees.TradeFee(sdk.UnwrapSDKContext(ctx), market)
	return answer(&types.QueryFeeResponse{
		Fee: types.FeeTerms{Revision: revision, Bps: bps}, ClearingAccount: types.ClearingAddress().String(),
	}, err)
}
