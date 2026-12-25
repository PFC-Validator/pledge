package keeper

import (
	"context"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	operationalrisk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/exact"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	"github.com/terra-money/core/v2/x/poolguard/types"
)

type queryServer struct{ k *Keeper }

// NewQueryServerImpl returns the query service.
func NewQueryServerImpl(k *Keeper) types.QueryServer { return queryServer{k: k} }

var _ types.QueryServer = queryServer{}

// live returns a pool as the next message will find it. It works on a copy,
// because a question changes nothing.
func (q queryServer) live(c context.Context, id string) (sdk.Context, types.Pool, error) {
	ctx, _ := sdk.UnwrapSDKContext(c).CacheContext()
	p, err := q.k.load(ctx, id)
	return ctx, p, err
}

func (q queryServer) page(ctx context.Context, asked *query.PageRequest) (*query.PageRequest, error) {
	p, err := q.k.Params.Get(ctx)
	return market.Page(asked, p.MaxPageSize), err
}

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	p, err := q.k.Params.Get(ctx)
	return market.Answer(&types.QueryParamsResponse{Params: p}, err)
}

func (q queryServer) Pool(c context.Context, req *types.QueryPoolRequest) (*types.QueryPoolResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	ctx, p, err := q.live(c, req.Id)
	if err != nil {
		return market.Answer[types.QueryPoolResponse](nil, err)
	}
	res := &types.QueryPoolResponse{Pool: p}
	if price, err := p.Price(); err == nil {
		res.Price = price.String()
	}
	for i, d := range p.Denoms {
		res.Custody.Owed = append(res.Custody.Owed, p.Coin(i, p.Owed(i)))
		res.Custody.Held = append(res.Custody.Held, p.Coin(i, q.k.escrow.Held(ctx, p.Id, d)))
	}
	pending, found, err := market.Lookup(ctx, q.k.Pending, p.Id)
	if err != nil {
		return nil, err
	}
	if found {
		res.Pending = &pending
	}
	for _, action := range types.Actions {
		s := types.ActionStatus{Action: action}
		d, err := q.k.risk.Check(ctx, operationalrisk.Request{Scope: scope(p.Id), Action: action, Operation: "query"})
		switch {
		case err != nil:
			s.Reasons = []string{"risk_scope_refuses"}
		case !d.Registered && action != types.ActionExit && action != types.ActionClaimFees:
			s.Reasons = []string{market.ReasonScopeMissing}
		case !d.Allowed:
			s.Reasons = pledgeway.Reasons(operationalrisk.Held(d.Reasons))
		}
		s.Allowed = len(s.Reasons) == 0
		res.Actions = append(res.Actions, s)
	}
	return res, nil
}

func (q queryServer) Pools(ctx context.Context, req *types.QueryPoolsRequest) (*types.QueryPoolsResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.Pools, page, market.All[string, types.Pool])
	return market.Answer(&types.QueryPoolsResponse{Pools: list, Pagination: next}, err)
}

func (q queryServer) Share(c context.Context, req *types.QueryShareRequest) (*types.QueryShareResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	ctx, p, err := q.live(c, req.Pool)
	if err != nil {
		return market.Answer[types.QueryShareResponse](nil, err)
	}
	s, err := q.k.Shares.Get(ctx, collections.Join(p.Id, req.Owner))
	if err != nil {
		return market.Answer[types.QueryShareResponse](nil, market.NotFound(err, "shares of", req.Owner))
	}
	return &types.QueryShareResponse{Share: s, Fees: positiveCoins(p, s.Earned(p))}, nil
}

// Quote works out a swap against the committed state and checks it against the
// guard. The scope's budgets and every policy are asked only by the swap.
func (q queryServer) Quote(c context.Context, req *types.QueryQuoteRequest) (*types.QueryQuoteResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	amount, ok := sdkmath.NewIntFromString(req.Amount)
	if !ok || !exact.Positive(amount) {
		return nil, status.Error(codes.InvalidArgument, "amount must be a positive number")
	}
	ctx, p, err := q.live(c, req.Pool)
	if err != nil {
		return market.Answer[types.QueryQuoteResponse](nil, err)
	}
	if err := trading(p); err != nil {
		return nil, err
	}
	in, err := p.Index(req.Denom)
	if err != nil {
		return nil, err
	}
	r := newReceipt(p, types.ActionSwap, "", "")
	r.GuardVersion, r.Curve, r.Height = p.Guard.Version, p.Guard.Curve.Kind, ctx.BlockHeight()
	after, err := swapped(p, in, amount, &r)
	if err != nil {
		return nil, err
	}
	_, err = q.k.check(ctx, p, after, &r)
	return market.Answer(&types.QueryQuoteResponse{Receipt: r, Height: ctx.BlockHeight()}, err)
}

func (q queryServer) Receipt(c context.Context, req *types.QueryReceiptRequest) (*types.QueryReceiptResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	r, err := q.k.receipt(sdk.UnwrapSDKContext(c), req.Pool, req.Id)
	return market.Answer(&types.QueryReceiptResponse{Receipt: r}, err)
}

func (q queryServer) Guards(ctx context.Context, req *types.QueryGuardsRequest) (*types.QueryGuardsResponse, error) {
	if req == nil {
		return nil, market.ErrEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.Guards, page, func(_ numberKey, r types.GuardRecord) (types.Guard, error) { return r.Guard, nil },
		query.WithCollectionPaginationPairPrefix[string, uint64](req.Pool))
	return market.Answer(&types.QueryGuardsResponse{Guards: list, Pagination: next}, err)
}
