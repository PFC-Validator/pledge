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

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/routes/types"
)

// controller is the same for every account: the address has no key.
const controller = "x/routes: only a request's own packet and its recovery can spend"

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

// page bounds a page request. A count or an offset would read every entry.
func (q queryServer) page(ctx context.Context, req *query.PageRequest) (*query.PageRequest, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	limit := uint64(params.MaxPageSize)
	if req == nil {
		return &query.PageRequest{Limit: limit}, nil
	}
	if req.Offset > 0 || req.CountTotal {
		return nil, status.Error(codes.InvalidArgument, "page by key, without an offset or a count")
	}
	if req.Limit > 0 && req.Limit < limit {
		limit = req.Limit
	}
	return &query.PageRequest{Key: req.Key, Limit: limit, Reverse: req.Reverse}, nil
}

// entries reads one page of a table that is kept by account and denom.
func entries[V any](q queryServer, ctx context.Context, table collections.Map[entryKey, V], account, denom string, req *query.PageRequest) ([]V, *query.PageResponse, error) {
	if _, err := q.k.getLedger(sdk.UnwrapSDKContext(ctx), account, denom); err != nil {
		return nil, nil, asStatus(err)
	}
	req, err := q.page(ctx, req)
	if err != nil {
		return nil, nil, err
	}
	return query.CollectionPaginate(ctx, table, req, func(_ entryKey, v V) (V, error) { return v, nil },
		func(o *query.CollectionsPaginateOptions[entryKey]) {
			prefix := collections.TripleSuperPrefix[string, string, uint64](account, denom)
			o.Prefix = &prefix
		})
}

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	return &types.QueryParamsResponse{Params: params}, nil
}

func (q queryServer) Adapter(context.Context, *types.QueryAdapterRequest) (*types.QueryAdapterResponse, error) {
	a, err := q.k.adapter(types.SimulatedAdapter)
	if err != nil {
		return &types.QueryAdapterResponse{Description: "no CCTP adapter is enabled on this network"}, nil
	}
	return &types.QueryAdapterResponse{Name: a.Name(), Simulated: a.Simulated(), Description: a.Description(), Supply: types.SimulatedSupply().String()}, nil
}

func (q queryServer) Account(goCtx context.Context, req *types.QueryAccountRequest) (*types.QueryAccountResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	a, err := q.k.GetAccount(ctx, req.Id)
	if err != nil {
		return nil, asStatus(err)
	}
	res := &types.QueryAccountResponse{Account: a, Controller: controller}
	for _, denom := range a.Denoms {
		l, err := q.k.getLedger(ctx, a.Id, denom)
		if err != nil {
			return nil, err
		}
		now, err := q.k.measure(ctx, l)
		if err != nil {
			return nil, err
		}
		res.Positions = append(res.Positions, types.Position{
			Ledger: l, Now: now, Missing: now.Missing(), Unexplained: now.Unexplained(), Paused: l.Incident != 0 || now.Missing().IsPositive(),
		})
	}
	return res, nil
}

func (q queryServer) Route(goCtx context.Context, req *types.QueryRouteRequest) (*types.QueryRouteResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	r, err := q.k.GetRoute(ctx, req.Id)
	if err != nil {
		return nil, asStatus(err)
	}
	res := &types.QueryRouteResponse{Route: r}
	if r.ActiveVersion != 0 {
		v, err := q.k.getVersion(ctx, r.Id, r.ActiveVersion)
		if err != nil {
			return nil, err
		}
		res.Active = &v
	}
	return res, nil
}

func (q queryServer) RouteVersion(ctx context.Context, req *types.QueryRouteVersionRequest) (*types.QueryRouteVersionResponse, error) {
	v, err := q.k.getVersion(sdk.UnwrapSDKContext(ctx), req.Route, req.Version)
	if err != nil {
		return nil, asStatus(err)
	}
	return &types.QueryRouteVersionResponse{Version: v}, nil
}

func (q queryServer) Request(goCtx context.Context, req *types.QueryRequestRequest) (*types.QueryRequestResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	r, err := q.k.GetRequest(ctx, req.Id)
	if err != nil {
		return nil, asStatus(err)
	}
	res := &types.QueryRequestResponse{Request: r}
	if res.Legs, err = q.k.legs(ctx, r.Terms.Request); err != nil {
		return nil, err
	}
	if r.Ended() {
		receipt, err := q.k.Receipts.Get(ctx, r.Terms.Request)
		if err != nil {
			return nil, err
		}
		res.Receipt = &receipt
	}
	if res.Recoverable, err = recoverable(r); err != nil {
		res.Blocked = err.Error()
		return res, nil
	}
	if _, err := q.k.spendable(ctx, r.Account, r.Denom); err != nil {
		res.Recoverable, res.Blocked = sdkmath.ZeroInt(), err.Error()
	}
	return res, nil
}

// Leg names the account that has the money where one is known. A packet's
// money has left the intermediate account and is no one's until it is
// settled.
func (q queryServer) Leg(goCtx context.Context, req *types.QueryLegRequest) (*types.QueryLegResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	r, err := q.k.GetRequest(ctx, req.Request)
	if err != nil {
		return nil, asStatus(err)
	}
	l, err := q.k.Legs.Get(ctx, collections.Join(req.Request, uint64(req.Index)))
	if err != nil {
		return nil, asStatus(found(err, "leg", req.Index))
	}
	res := &types.QueryLegResponse{Leg: l}
	switch l.Holder {
	case types.Holder_HOLDER_INTERMEDIATE:
		res.HolderAddress = types.AccountAddress(r.Account).String()
	case types.Holder_HOLDER_BENEFICIARY:
		res.HolderAddress = r.Terms.Beneficiary
	case types.Holder_HOLDER_RECOVERY:
		res.HolderAddress = r.Recovery
	}
	return res, nil
}

func (q queryServer) Requests(ctx context.Context, req *types.QueryRequestsRequest) (*types.QueryRequestsResponse, error) {
	if _, err := q.k.GetRoute(sdk.UnwrapSDKContext(ctx), req.Route); err != nil {
		return nil, asStatus(err)
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	requests, next, err := query.CollectionPaginate(ctx, q.k.RouteRequests, page, func(key pairKey, _ collections.NoValue) (types.Request, error) {
		return q.k.Requests.Get(ctx, key.K2())
	}, query.WithCollectionPaginationPairPrefix[string, string](req.Route))
	if err != nil {
		return nil, err
	}
	return &types.QueryRequestsResponse{Requests: requests, Pagination: next}, nil
}

func (q queryServer) Movements(ctx context.Context, req *types.QueryMovementsRequest) (*types.QueryMovementsResponse, error) {
	movements, page, err := entries(q, ctx, q.k.Movements, req.Account, req.Denom, req.Pagination)
	if err != nil {
		return nil, err
	}
	return &types.QueryMovementsResponse{Movements: movements, Pagination: page}, nil
}

func (q queryServer) Samples(ctx context.Context, req *types.QuerySamplesRequest) (*types.QuerySamplesResponse, error) {
	samples, page, err := entries(q, ctx, q.k.Samples, req.Account, req.Denom, req.Pagination)
	if err != nil {
		return nil, err
	}
	return &types.QuerySamplesResponse{Samples: samples, Pagination: page}, nil
}

func (q queryServer) Incident(ctx context.Context, req *types.QueryIncidentRequest) (*types.QueryIncidentResponse, error) {
	i, err := q.k.Incidents.Get(ctx, req.Id)
	if err != nil {
		return nil, asStatus(found(err, "incident", req.Id))
	}
	return &types.QueryIncidentResponse{Incident: i}, nil
}

func (q queryServer) Incidents(ctx context.Context, req *types.QueryIncidentsRequest) (*types.QueryIncidentsResponse, error) {
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	incidents, next, err := query.CollectionPaginate(ctx, q.k.Incidents, page, func(_ uint64, i types.Incident) (types.Incident, error) { return i, nil })
	if err != nil {
		return nil, err
	}
	return &types.QueryIncidentsResponse{Incidents: incidents, Pagination: next}, nil
}

func (q queryServer) SimulatedMint(ctx context.Context, req *types.QuerySimulatedMintRequest) (*types.QuerySimulatedMintResponse, error) {
	m, err := q.k.SimulatedMints.Get(ctx, req.Id)
	if err != nil {
		return nil, asStatus(found(err, "mint", req.Id))
	}
	return &types.QuerySimulatedMintResponse{Mint: m}, nil
}
