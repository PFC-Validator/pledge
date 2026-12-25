package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"

	"github.com/terra-money/core/v2/x/marketrisk/types"
	operationalrisk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

type queryServer struct{ k *Keeper }

// NewQueryServerImpl returns the query service.
func NewQueryServerImpl(k *Keeper) types.QueryServer { return queryServer{k: k} }

var _ types.QueryServer = queryServer{}

// live returns a market as the next message will find it. It works on a copy,
// because a question changes nothing.
func (q queryServer) live(c context.Context, id string) (sdk.Context, types.Market, error) {
	ctx, _ := sdk.UnwrapSDKContext(c).CacheContext()
	m, err := q.k.load(ctx, id)
	return ctx, m, err
}

func (q queryServer) page(ctx context.Context, asked *query.PageRequest) (*query.PageRequest, error) {
	p, err := q.k.Params.Get(ctx)
	return market.Page(asked, p.MaxPageSize), err
}

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	p, err := q.k.Params.Get(ctx)
	return market.Answer(&types.QueryParamsResponse{Params: p}, err)
}

func (q queryServer) Market(c context.Context, req *types.QueryMarketRequest) (*types.QueryMarketResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	ctx, m, err := q.live(c, req.Id)
	if err != nil {
		return market.Answer[types.QueryMarketResponse](nil, err)
	}
	res := &types.QueryMarketResponse{Market: m, Custody: types.Custody{
		CollateralOwed: m.CollateralOwed(), CollateralHeld: q.k.escrow.Held(ctx, m.Id, m.Terms.CollateralDenom),
		DebtOwed: m.DebtOwed(), DebtHeld: q.k.escrow.Held(ctx, m.Id, m.Terms.DebtDenom),
	}}
	pending, found, err := market.Lookup(ctx, q.k.Pending, m.Id)
	if err != nil {
		return nil, err
	}
	if found {
		res.Pending = &pending
	}
	res.Restrictions, err = q.k.restrictions(ctx, m)
	return market.Answer(res, err)
}

// restrictions lists why actions are not possible now, whatever their amount.
func (k *Keeper) restrictions(ctx sdk.Context, m types.Market) ([]types.Restriction, error) {
	var common []string
	if err := active(m); err != nil {
		common = pledgeway.Reasons(err)
	}
	if _, err := k.price(ctx, m); errors.Is(err, pledgeway.ErrHeld) {
		common = append(common, pledgeway.Reasons(err)...)
	} else if err != nil {
		return nil, err
	}
	var out []types.Restriction
	for _, action := range []string{types.ActionBorrow, types.ActionWithdrawMargin, types.ActionLiquidate, types.ActionExit, types.ActionRedeem, types.ActionSettle} {
		r := types.Restriction{Action: action}
		addsRisk := action == types.ActionBorrow || action == types.ActionWithdrawMargin
		if addsRisk || action == types.ActionLiquidate {
			r.Reasons = append(r.Reasons, common...)
		}
		if action == types.ActionBorrow && m.Deficit.IsPositive() {
			r.Reasons = append(r.Reasons, types.ReasonDeficit)
		}
		if action == types.ActionBorrow && m.Impaired.IsPositive() {
			r.Reasons = append(r.Reasons, types.ReasonImpaired)
		}
		if action == types.ActionSettle && m.Lifecycle != types.Lifecycle_LIFECYCLE_SETTLED {
			r.Reasons = append(r.Reasons, types.ReasonLifecycle)
		}
		d, err := k.risk.Check(ctx, operationalrisk.Request{Scope: scope(m.Id), Action: action, Operation: "query"})
		if err != nil {
			r.Reasons = append(r.Reasons, "risk_scope_refuses")
		} else if !d.Registered && addsRisk {
			r.Reasons = append(r.Reasons, market.ReasonScopeMissing)
		} else if !d.Allowed {
			r.Reasons = append(r.Reasons, pledgeway.Reasons(operationalrisk.Held(d.Reasons))...)
		}
		if len(r.Reasons) > 0 {
			out = append(out, r)
		}
	}
	return out, nil
}

func (q queryServer) Markets(ctx context.Context, req *types.QueryMarketsRequest) (*types.QueryMarketsResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.Markets, page, market.All[string, types.Market])
	return market.Answer(&types.QueryMarketsResponse{Markets: list, Pagination: next}, err)
}

func (q queryServer) Position(c context.Context, req *types.QueryPositionRequest) (*types.QueryPositionResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	ctx, m, err := q.live(c, req.Market)
	if err != nil {
		return market.Answer[types.QueryPositionResponse](nil, err)
	}
	p, err := q.k.Positions.Get(ctx, collections.Join(m.Id, req.Borrower))
	if err != nil {
		return market.Answer[types.QueryPositionResponse](nil, market.NotFound(err, "position", req.Borrower))
	}
	res := &types.QueryPositionResponse{Position: p, Health: types.Health{CollateralValue: sdkmath.ZeroInt()}}
	price, err := q.k.price(ctx, m)
	if errors.Is(err, pledgeway.ErrHeld) {
		res.Health.Problem = pledgeway.Reasons(err)[0]
		return res, nil
	} else if err != nil {
		return nil, err
	}
	value := m.Rate(price).Value(p.Collateral)
	res.Health.CollateralValue, res.Health.LtvBps = value, types.LtvBps(p.Debt, value)
	res.Health.Liquidatable = m.Lifecycle == types.Lifecycle_LIFECYCLE_ACTIVE && !types.Within(p.Debt, value, m.Config.LiquidationLtvBps)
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
	list, next, err := query.CollectionPaginate(ctx, q.k.Positions, page, market.All[positionKey, types.Position],
		query.WithCollectionPaginationPairPrefix[string, string](req.Market))
	return market.Answer(&types.QueryPositionsResponse{Positions: list, Pagination: next}, err)
}

func (q queryServer) Liquidations(ctx context.Context, req *types.QueryLiquidationsRequest) (*types.QueryLiquidationsResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.Liquidations, page, market.All[numberKey, types.Liquidation],
		query.WithCollectionPaginationPairPrefix[string, uint64](req.Market))
	return market.Answer(&types.QueryLiquidationsResponse{Liquidations: list, Pagination: next}, err)
}

func (q queryServer) Events(ctx context.Context, req *types.QueryEventsRequest) (*types.QueryEventsResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.Events, page, market.All[numberKey, types.MarketEvent],
		query.WithCollectionPaginationPairPrefix[string, uint64](req.Market))
	return market.Answer(&types.QueryEventsResponse{Events: list, Pagination: next}, err)
}

func (q queryServer) Configs(ctx context.Context, req *types.QueryConfigsRequest) (*types.QueryConfigsResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.Configs, page, func(_ numberKey, c types.ConfigRecord) (types.Config, error) { return c.Config, nil },
		query.WithCollectionPaginationPairPrefix[string, uint64](req.Market))
	return market.Answer(&types.QueryConfigsResponse{Configs: list, Pagination: next}, err)
}
