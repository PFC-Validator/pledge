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

	"github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type queryServer struct{ k *Keeper }

var _ types.QueryServer = queryServer{}

// NewQueryServerImpl returns the module's query service.
func NewQueryServerImpl(k *Keeper) types.QueryServer { return queryServer{k: k} }

// asStatus gives a client the gRPC code for a missing object.
func asStatus(err error) error {
	if errors.Is(err, pledgeway.ErrNotFound) {
		return status.Error(codes.NotFound, err.Error())
	}
	return err
}

// paged reads one page. A count or an offset would read every entry.
func paged[K, V any](q queryServer, ctx context.Context, table collections.Map[K, V], req *query.PageRequest, opts ...func(*query.CollectionsPaginateOptions[K])) ([]V, *query.PageResponse, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, nil, err
	}
	bounded := &query.PageRequest{Limit: uint64(params.MaxPageSize)}
	if req != nil {
		if req.Offset > 0 || req.CountTotal {
			return nil, nil, status.Error(codes.InvalidArgument, "page by key, without an offset or a count")
		}
		if req.Limit > 0 && req.Limit < bounded.Limit {
			bounded.Limit = req.Limit
		}
		bounded.Key, bounded.Reverse = req.Key, req.Reverse
	}
	return query.CollectionPaginate(ctx, table, bounded, func(_ K, v V) (V, error) { return v, nil }, opts...)
}

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	return &types.QueryParamsResponse{Params: params}, nil
}

func (q queryServer) Venue(goCtx context.Context, req *types.QueryVenueRequest) (*types.QueryVenueResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	v, err := q.k.GetVenue(ctx, req.Id)
	if err != nil {
		return nil, asStatus(err)
	}
	p, _, err := q.k.poolOf(ctx, v)
	if err != nil {
		return nil, asStatus(err)
	}
	return &types.QueryVenueResponse{Venue: v, Pool: types.PoolView{
		Simulated: p.Simulated, Reserves: sdk.NewCoins(p.Reserves[:]...), Shares: p.Shares, FeeIndex: p.FeeIndex,
	}}, nil
}

func (q queryServer) Venues(ctx context.Context, req *types.QueryVenuesRequest) (*types.QueryVenuesResponse, error) {
	venues, page, err := paged(q, ctx, q.k.Venues, req.Pagination)
	if err != nil {
		return nil, err
	}
	return &types.QueryVenuesResponse{Venues: venues, Pagination: page}, nil
}

func (q queryServer) Account(goCtx context.Context, req *types.QueryAccountRequest) (*types.QueryAccountResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	a, terms, err := q.k.accountTerms(ctx, req.Id)
	if err != nil {
		return nil, asStatus(err)
	}
	res := &types.QueryAccountResponse{Account: a, Terms: terms}
	if res.Balances, err = q.k.balancesOf(ctx, a.Id); err != nil {
		return nil, err
	}
	positions, err := q.k.positionsOf(ctx, a.Id)
	if err != nil {
		return nil, err
	}
	for _, p := range positions {
		view := types.PositionView{Position: p}
		// A venue that cannot answer must not hide the rest of the book.
		if pool, err := q.k.GetPool(ctx, p.Venue); err == nil {
			view.Underlying, view.Simulated = pool.Part(p.Shares), pool.Simulated
		}
		res.Positions = append(res.Positions, view)
	}
	return res, nil
}

func (k *Keeper) balancesOf(ctx sdk.Context, account string) ([]types.Balance, error) {
	it, err := k.Balances.Iterate(ctx, collections.NewPrefixedPairRange[string, string](account))
	if err != nil {
		return nil, err
	}
	return it.Values()
}

func (q queryServer) Accounts(ctx context.Context, req *types.QueryAccountsRequest) (*types.QueryAccountsResponse, error) {
	accounts, page, err := paged(q, ctx, q.k.Accounts, req.Pagination)
	if err != nil {
		return nil, err
	}
	return &types.QueryAccountsResponse{Accounts: accounts, Pagination: page}, nil
}

func (q queryServer) Terms(ctx context.Context, req *types.QueryTermsRequest) (*types.QueryTermsResponse, error) {
	if _, err := q.k.GetAccount(sdk.UnwrapSDKContext(ctx), req.Account); err != nil {
		return nil, asStatus(err)
	}
	terms, page, err := paged(q, ctx, q.k.Terms, req.Pagination, query.WithCollectionPaginationPairPrefix[string, uint64](req.Account))
	if err != nil {
		return nil, err
	}
	return &types.QueryTermsResponse{Terms: terms, Pagination: page}, nil
}

func (q queryServer) Fundings(ctx context.Context, req *types.QueryFundingsRequest) (*types.QueryFundingsResponse, error) {
	if _, err := q.k.GetAccount(sdk.UnwrapSDKContext(ctx), req.Account); err != nil {
		return nil, asStatus(err)
	}
	fundings, page, err := paged(q, ctx, q.k.Fundings, req.Pagination, query.WithCollectionPaginationPairPrefix[string, string](req.Account))
	if err != nil {
		return nil, err
	}
	return &types.QueryFundingsResponse{Fundings: fundings, Pagination: page}, nil
}

func (q queryServer) Lots(ctx context.Context, req *types.QueryLotsRequest) (*types.QueryLotsResponse, error) {
	if _, err := q.k.GetPosition(sdk.UnwrapSDKContext(ctx), req.Account, req.Venue); err != nil {
		return nil, asStatus(err)
	}
	lots, page, err := paged(q, ctx, q.k.Lots, req.Pagination, func(o *query.CollectionsPaginateOptions[lotKey]) {
		prefix := collections.TripleSuperPrefix[string, string, uint64](req.Account, req.Venue)
		o.Prefix = &prefix
	})
	if err != nil {
		return nil, err
	}
	return &types.QueryLotsResponse{Lots: lots, Pagination: page}, nil
}

func (q queryServer) Harvests(ctx context.Context, req *types.QueryHarvestsRequest) (*types.QueryHarvestsResponse, error) {
	if _, err := q.k.GetAccount(sdk.UnwrapSDKContext(ctx), req.Account); err != nil {
		return nil, asStatus(err)
	}
	harvests, page, err := paged(q, ctx, q.k.Harvests, req.Pagination, query.WithCollectionPaginationPairPrefix[string, uint64](req.Account))
	if err != nil {
		return nil, err
	}
	return &types.QueryHarvestsResponse{Harvests: harvests, Pagination: page}, nil
}

func (q queryServer) Unrecognized(goCtx context.Context, req *types.QueryUnrecognizedRequest) (*types.QueryUnrecognizedResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if err := sdk.ValidateDenom(req.Denom); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if _, err := q.k.GetAccount(ctx, req.Account); err != nil {
		return nil, asStatus(err)
	}
	extra, err := q.k.unrecognized(ctx, req.Account, req.Denom)
	if err != nil {
		return nil, err
	}
	return &types.QueryUnrecognizedResponse{Amount: sdkmath.MaxInt(extra, sdkmath.ZeroInt())}, nil
}

func (q queryServer) SimulatedPool(ctx context.Context, req *types.QuerySimulatedPoolRequest) (*types.QuerySimulatedPoolResponse, error) {
	p, err := q.k.SimulatedPools.Get(ctx, req.Id)
	if err != nil {
		return nil, asStatus(notFound(err, "simulated pool", req.Id))
	}
	return &types.QuerySimulatedPoolResponse{Pool: p}, nil
}
