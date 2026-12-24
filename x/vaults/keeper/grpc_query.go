package keeper

import (
	"context"
	"errors"
	"math"
	"strings"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/vaults/types"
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
	if err != nil {
		return nil, queryError(err)
	}
	return &types.QueryParamsResponse{Params: params}, nil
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

// Pool answers with the pool at the block's time, interest included.
func (q queryServer) Pool(c context.Context, req *types.QueryPoolRequest) (*types.QueryPoolResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	ctx := sdk.UnwrapSDKContext(c)
	p, err := q.k.pool(ctx, req.Id)
	if err != nil {
		return nil, queryError(err)
	}
	res := &types.QueryPoolResponse{
		Pool: p,
		Valuation: types.Valuation{
			AssetsLow: zero(), AssetsHigh: zero(), Liabilities: p.Liabilities(), UnixTime: ctx.BlockTime().Unix(),
		},
		Limits: types.Limits{MaxDeposit: zero(), MinDeposit: p.Terms.MinDeposit, Liquid: p.Cash, Borrowable: p.Borrowable()},
		Rates:  rates(p),
	}
	v, _, err := q.k.value(ctx, p)
	if err != nil {
		res.Valuation.Reason = strings.Join(pledgeway.Reasons(err), ",")
		if res.Valuation.Reason == "" {
			return nil, err
		}
		return res, nil
	}
	res.Valuation.Priced, res.Valuation.AssetsLow, res.Valuation.AssetsHigh = true, v.Low, v.High
	if solvent := p.TotalShares.IsZero() || v.Low.IsPositive(); solvent && !p.DepositsClosed {
		res.Limits.MaxDeposit = sdkmath.MaxInt(p.Terms.MaxAssets.Sub(v.High), zero())
	}
	for _, queue := range []struct {
		kind      types.RequestKind
		notice    int64
		immediate *bool
	}{
		{types.RequestKind_REQUEST_KIND_DEPOSIT, 0, &res.Limits.ImmediateDeposits},
		{types.RequestKind_REQUEST_KIND_EXIT, p.Terms.ExitDelaySeconds, &res.Limits.ImmediateExits},
	} {
		_, waiting, err := q.k.head(ctx, p.Id, queue.kind)
		if err != nil {
			return nil, err
		}
		*queue.immediate = !waiting && queue.notice == 0 && !p.IsPriced()
	}
	return res, nil
}

func rates(p types.Pool) types.Rates {
	r := types.Rates{TargetSubsidyBps: p.Terms.SubsidyBps}
	book := p.Book()
	if !book.IsPositive() {
		return r
	}
	r.UnsubsidizedBps = uint32(p.Principal.MulRaw(int64(p.Terms.RateBps)).Quo(book).Uint64())
	if !p.Reserve.IsPositive() || p.Terms.SubsidyBps == 0 || p.TotalShares.IsZero() {
		return r
	}
	r.FundedSubsidyBps, r.FundedSeconds = p.Terms.SubsidyBps, math.MaxInt64
	if s := p.Reserve.MulRaw(types.BasisPoints * types.SecondsPerYear).Quo(book.MulRaw(int64(p.Terms.SubsidyBps))); s.IsInt64() {
		r.FundedSeconds = s.Int64()
	}
	return r
}

func (q queryServer) Pools(ctx context.Context, req *types.QueryPoolsRequest) (*types.QueryPoolsResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.Pools, page, func(_ string, p types.Pool) (types.Pool, error) { return p, nil })
	return answer(&types.QueryPoolsResponse{Pools: list, Pagination: next}, err)
}

func (q queryServer) Shares(c context.Context, req *types.QuerySharesRequest) (*types.QuerySharesResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	ctx := sdk.UnwrapSDKContext(c)
	p, err := q.k.pool(ctx, req.Pool)
	if err != nil {
		return nil, queryError(err)
	}
	s, err := q.k.shares(ctx, p.Id, req.Owner)
	if err != nil {
		return nil, err
	}
	res := &types.QuerySharesResponse{Shares: s, Value: zero()}
	v, _, err := q.k.value(ctx, p)
	if errors.Is(err, pledgeway.ErrHeld) {
		return res, nil
	}
	if err != nil {
		return nil, err
	}
	res.Value, err = p.AmountFor(s.Amount, v)
	return answer(res, err)
}

func (q queryServer) Request(c context.Context, req *types.QueryRequestRequest) (*types.QueryRequestResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	r, err := q.k.request(sdk.UnwrapSDKContext(c), req.Pool, req.Id)
	return answer(&types.QueryRequestResponse{Request: r}, queryError(err))
}

// Requests lists the open requests of an owner, or all of a pool's requests
// when no owner is given.
func (q queryServer) Requests(ctx context.Context, req *types.QueryRequestsRequest) (*types.QueryRequestsResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	if req.Owner == "" {
		list, next, err := query.CollectionPaginate(ctx, q.k.Requests, page,
			func(_ requestKey, r types.Request) (types.Request, error) { return r, nil },
			query.WithCollectionPaginationPairPrefix[string, uint64](req.Pool))
		return answer(&types.QueryRequestsResponse{Requests: list, Pagination: next}, err)
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.OpenByOwner, page,
		func(key ownerKey, _ collections.NoValue) (types.Request, error) {
			return q.k.Requests.Get(ctx, collections.Join(key.K1(), key.K3()))
		},
		func(o *query.CollectionsPaginateOptions[ownerKey]) {
			prefix := collections.TripleSuperPrefix[string, string, uint64](req.Pool, req.Owner)
			o.Prefix = &prefix
		})
	return answer(&types.QueryRequestsResponse{Requests: list, Pagination: next}, err)
}

// Lines answers with interest up to the block's time.
func (q queryServer) Lines(c context.Context, req *types.QueryLinesRequest) (*types.QueryLinesResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	ctx := sdk.UnwrapSDKContext(c)
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	p, err := q.k.pool(ctx, req.Pool)
	if err != nil {
		return nil, queryError(err)
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.Lines, page, func(_ pairKey, l types.Line) (types.Line, error) {
		l.Accrue(p)
		return l, nil
	}, query.WithCollectionPaginationPairPrefix[string, string](p.Id))
	return answer(&types.QueryLinesResponse{Lines: list, Pagination: next}, err)
}

func (q queryServer) Issuer(c context.Context, req *types.QueryIssuerRequest) (*types.QueryIssuerResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	i, err := q.k.issuer(sdk.UnwrapSDKContext(c), req.Id)
	return answer(&types.QueryIssuerResponse{Issuer: i}, queryError(err))
}

func (q queryServer) Minters(ctx context.Context, req *types.QueryMintersRequest) (*types.QueryMintersResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.Minters, page,
		func(_ pairKey, m types.Minter) (types.Minter, error) { return m, nil },
		query.WithCollectionPaginationPairPrefix[string, string](req.Issuer))
	return answer(&types.QueryMintersResponse{Minters: list, Pagination: next}, err)
}
