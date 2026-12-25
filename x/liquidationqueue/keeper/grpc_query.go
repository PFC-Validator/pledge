package keeper

import (
	"context"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/liquidationqueue/types"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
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

func (q queryServer) Queue(c context.Context, req *types.QueryQueueRequest) (*types.QueryQueueResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	ctx := sdk.UnwrapSDKContext(c)
	queue, err := q.k.GetQueue(ctx, req.Id)
	if err != nil {
		return market.Answer[types.QueryQueueResponse](nil, err)
	}
	res := &types.QueryQueueResponse{Queue: queue, Custody: types.Custody{
		SettlementOwed: queue.SettlementOwed(), SettlementHeld: q.k.escrow.Held(ctx, queue.Id, queue.Terms.SettlementDenom),
		CollateralOwed: queue.CollateralOwed(), CollateralHeld: q.k.escrow.Held(ctx, queue.Id, queue.Terms.CollateralDenom),
	}}
	for slot, discount := range queue.Terms.DiscountsBps {
		d := types.Depth{Slot: uint32(slot), DiscountBps: discount, Active: sdkmath.ZeroInt()}
		r, found, err := q.k.current(ctx, queue.Id, d.Slot)
		if err != nil {
			return nil, err
		}
		if found {
			d.Active = r.Funds
		}
		res.Depth = append(res.Depth, d)
	}
	return res, nil
}

func (q queryServer) Queues(ctx context.Context, req *types.QueryQueuesRequest) (*types.QueryQueuesResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	queues, next, err := query.CollectionPaginate(ctx, q.k.Queues, page, market.All[string, types.Queue])
	return market.Answer(&types.QueryQueuesResponse{Queues: queues, Pagination: next}, err)
}

func (q queryServer) Bid(c context.Context, req *types.QueryBidRequest) (*types.QueryBidResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	ctx := sdk.UnwrapSDKContext(c)
	b, err := q.k.getBid(ctx, req.Queue, req.Id)
	if err != nil {
		return market.Answer[types.QueryBidResponse](nil, err)
	}
	res := &types.QueryBidResponse{Bid: b, Unspent: b.Waiting, Claimable: b.Claimable}
	if b.Shares.IsPositive() {
		r, err := q.k.Rounds.Get(ctx, collections.Join3(b.Queue, b.Slot, b.Round))
		if err != nil {
			return nil, err
		}
		res.Unspent, res.Claimable = r.Unspent(b.Shares), b.Claimable.Add(r.Unsettled(b))
	}
	return res, nil
}

// Bids lists a queue's bids. With a bidder it lists only that one's open bids.
func (q queryServer) Bids(ctx context.Context, req *types.QueryBidsRequest) (*types.QueryBidsResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	res := &types.QueryBidsResponse{}
	if req.Bidder == "" {
		res.Bids, res.Pagination, err = query.CollectionPaginate(ctx, q.k.Bids, page, market.All[bidKey, types.Bid],
			query.WithCollectionPaginationPairPrefix[string, uint64](req.Queue))
		return market.Answer(res, err)
	}
	res.Bids, res.Pagination, err = query.CollectionPaginate(ctx, q.k.OpenBids, page, func(key bidKey, _ collections.NoValue) (types.Bid, error) {
		return q.k.Bids.Get(ctx, collections.Join(req.Queue, key.K2()))
	}, query.WithCollectionPaginationPairPrefix[string, uint64](openBids(req.Queue, req.Bidder)))
	return market.Answer(res, err)
}

func (q queryServer) Fill(ctx context.Context, req *types.QueryFillRequest) (*types.QueryFillResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	f, err := q.k.Fills.Get(ctx, collections.Join(req.Queue, req.Liquidation))
	return market.Answer(&types.QueryFillResponse{Fill: f}, market.NotFound(err, "fill", req.Liquidation))
}

// Quote answers what a sale would do at the returned height. Depth can be gone
// when the sale happens.
func (q queryServer) Quote(c context.Context, req *types.QueryQuoteRequest) (*types.QueryQuoteResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	ctx := sdk.UnwrapSDKContext(c)
	queue, err := q.k.GetQueue(ctx, req.Queue)
	if err != nil {
		return market.Answer[types.QueryQuoteResponse](nil, err)
	}
	sale := expected.LiquidationSale{MaxDiscountBps: req.MaxDiscountBps}
	for _, a := range []struct {
		text string
		to   *sdkmath.Int
	}{{req.PriceNum, &sale.PriceNum}, {req.PriceDen, &sale.PriceDen}, {req.MaxCollateral, &sale.MaxCollateral}, {req.Target, &sale.Target}} {
		n, ok := sdkmath.NewIntFromString(a.text)
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "%.80q is not a number", a.text)
		}
		*a.to = n
	}
	f, _, err := q.k.plan(ctx, queue, sale)
	return market.Answer(&types.QueryQuoteResponse{Fill: f, Height: ctx.BlockHeight()}, err)
}
