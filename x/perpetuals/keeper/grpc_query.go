package keeper

import (
	"context"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"

	"github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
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

// view reads a market as a transaction would find it now, and keeps nothing.
func (q queryServer) view(c context.Context, id string) (sdk.Context, types.Market, error) {
	ctx, _ := sdk.UnwrapSDKContext(c).CacheContext()
	m, err := q.k.load(ctx, id)
	return ctx, m, err
}

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	p, err := q.k.Params.Get(ctx)
	return market.Answer(&types.QueryParamsResponse{Params: p}, err)
}

func (q queryServer) Market(c context.Context, req *types.QueryMarketRequest) (*types.QueryMarketResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	ctx, m, err := q.view(c, req.Id)
	if err != nil {
		return market.Answer[types.QueryMarketResponse](nil, err)
	}
	res := &types.QueryMarketResponse{Market: m, Prices: types.Prices{Last: m.LastPrice}, Owed: m.Owed(), Held: q.k.escrow.Held(ctx, m.Id, m.Terms.QuoteDenom)}
	if p, err := q.k.price(ctx, m); err != nil {
		res.Prices.Problems = pledgeway.Reasons(err)
	} else {
		res.Prices.Index, res.Prices.Mark = p.index, p.mark
		if !p.reliable {
			res.Prices.Problems = append(res.Prices.Problems, types.ReasonMarkUnreliable)
		}
	}
	if ctx.BlockTime().Unix() >= m.PremiumUnixTime+m.Config.PremiumMaxAgeSeconds {
		res.Prices.Problems = append(res.Prices.Problems, types.ReasonNoRecentTrade)
	}
	if p, found, err := market.Lookup(ctx, q.k.Pending, m.Id); err != nil {
		return nil, err
	} else if found {
		res.Pending = &p
	}
	if res.Commitment, err = types.Commitment(ctx.ChainID(), m.Id, m.Terms, m.Config); err != nil {
		return nil, err
	}
	res.Fee.Revision, res.Fee.Bps, err = q.k.fees.TradeFee(ctx, m.Id)
	return market.Answer(res, err)
}

func (q queryServer) Markets(ctx context.Context, req *types.QueryMarketsRequest) (*types.QueryMarketsResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	markets, next, err := query.CollectionPaginate(ctx, q.k.Markets, page, market.All[string, types.Market])
	return market.Answer(&types.QueryMarketsResponse{Markets: markets, Pagination: next}, err)
}

func (q queryServer) Position(c context.Context, req *types.QueryPositionRequest) (*types.QueryPositionResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	ctx, m, err := q.view(c, req.Market)
	if err != nil {
		return market.Answer[types.QueryPositionResponse](nil, err)
	}
	p, err := q.k.Positions.Get(ctx, collections.Join(m.Id, req.Trader))
	if err != nil {
		return market.Answer[types.QueryPositionResponse](nil, market.NotFound(err, "position", req.Trader))
	}
	zero := sdkmath.ZeroInt()
	res := &types.QueryPositionResponse{
		OutstandingFunding: p.OutstandingFunding(m), Value: zero, Unrealized: zero, Equity: zero, InitialMargin: zero, MaintenanceMargin: zero, Withdrawable: zero,
	}
	p.SettleFunding(m)
	if now, err := q.k.price(ctx, m); err == nil {
		r := p.Risk(m.Terms, now.mark)
		res.Priced, res.Mark, res.Value, res.Unrealized, res.Equity = true, now.mark, r.Value, r.Unrealized, r.Equity
		res.InitialMargin, res.MaintenanceMargin = r.Required(m.Config.InitialMarginBps), r.Required(m.Config.MaintenanceMarginBps)
		res.Liquidatable = m.Lifecycle == types.Lifecycle_LIFECYCLE_ACTIVE && p.Lots != 0 && r.Equity.LT(res.MaintenanceMargin)
	}
	res.Position = p
	if free, err := q.k.free(ctx, &m, &p); err == nil {
		res.Withdrawable = free
	}
	return res, nil
}

func (q queryServer) Positions(ctx context.Context, req *types.QueryPositionsRequest) (*types.QueryPositionsResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	positions, next, err := query.CollectionPaginate(ctx, q.k.Positions, page, market.All[pairKey, types.Position],
		query.WithCollectionPaginationPairPrefix[string, string](req.Market))
	return market.Answer(&types.QueryPositionsResponse{Positions: positions, Pagination: next}, err)
}

func (q queryServer) Order(ctx context.Context, req *types.QueryOrderRequest) (*types.QueryOrderResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	o, err := q.k.Orders.Get(ctx, req.Id)
	return market.Answer(&types.QueryOrderResponse{Order: o}, market.NotFound(err, "order", req.Id))
}

func (q queryServer) Fill(ctx context.Context, req *types.QueryFillRequest) (*types.QueryFillResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	f, err := q.k.Fills.Get(ctx, collections.Join(req.Market, req.Id))
	return market.Answer(&types.QueryFillResponse{Fill: f}, market.NotFound(err, "fill", req.Id))
}

func (q queryServer) FundingEpochs(ctx context.Context, req *types.QueryFundingEpochsRequest) (*types.QueryFundingEpochsResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	epochs, next, err := query.CollectionPaginate(ctx, q.k.Epochs, page, market.All[numberKey, types.FundingEpoch],
		query.WithCollectionPaginationPairPrefix[string, uint64](req.Market))
	return market.Answer(&types.QueryFundingEpochsResponse{Epochs: epochs, Pagination: next}, err)
}

func (q queryServer) Liquidations(ctx context.Context, req *types.QueryLiquidationsRequest) (*types.QueryLiquidationsResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	liquidations, next, err := query.CollectionPaginate(ctx, q.k.Liquidations, page, market.All[numberKey, types.Liquidation],
		query.WithCollectionPaginationPairPrefix[string, uint64](req.Market))
	return market.Answer(&types.QueryLiquidationsResponse{Liquidations: liquidations, Pagination: next}, err)
}
