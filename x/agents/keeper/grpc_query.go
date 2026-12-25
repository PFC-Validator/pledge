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

	"github.com/terra-money/core/v2/x/agents/types"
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

// page limits a request to the parameter's page size. It drops count_total,
// which would read every record whatever the limit.
func (q queryServer) page(ctx context.Context, in *query.PageRequest) (*query.PageRequest, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, queryError(err)
	}
	out := query.PageRequest{}
	if in != nil {
		out = *in
	}
	out.CountTotal = false
	if max := uint64(params.MaxPageSize); out.Limit == 0 || out.Limit > max {
		out.Limit = max
	}
	return &out, nil
}

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, queryError(err)
	}
	return &types.QueryParamsResponse{Params: params}, nil
}

func (q queryServer) Mandate(ctx context.Context, req *types.QueryMandateRequest) (*types.QueryMandateResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	m, err := q.k.GetMandate(sdk.UnwrapSDKContext(ctx), req.Id)
	if err != nil {
		return nil, queryError(err)
	}
	return &types.QueryMandateResponse{Mandate: m}, nil
}

func (q queryServer) Remaining(c context.Context, req *types.QueryRemainingRequest) (*types.QueryRemainingResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	ctx := sdk.UnwrapSDKContext(c)
	m, err := q.k.GetMandate(ctx, req.Id)
	if err != nil {
		return nil, queryError(err)
	}
	res := &types.QueryRemainingResponse{}
	refusal := m.Standing(ctx)
	if refusal != nil {
		res.Refusal = refusal.Error()
	}
	for _, l := range m.Scope.Limits {
		u, err := q.k.usage(ctx, m.Id, l.Denom)
		if err != nil {
			return nil, err
		}
		a := types.Allowance{Limit: l, Spent: u.Spent, Reserved: u.Reserved, Remaining: sdkmath.ZeroInt()}
		if !pledgeway.IsTerminal(refusal) {
			a.Remaining = sdkmath.MaxInt(l.MaxTotal.Sub(u.Spent).Sub(u.Reserved), sdkmath.ZeroInt())
		}
		res.Allowances = append(res.Allowances, a)
	}
	return res, nil
}

func (q queryServer) Mandates(ctx context.Context, req *types.QueryMandatesRequest) (*types.QueryMandatesResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	if (req.Principal == "") == (req.Delegate == "") {
		return nil, status.Error(codes.InvalidArgument, "name either a principal or a delegate")
	}
	index, account := q.k.ByPrincipal, req.Principal
	if account == "" {
		index, account = q.k.ByDelegate, req.Delegate
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	list, next, err := query.CollectionPaginate(ctx, index, page,
		func(key pairKey, _ collections.NoValue) (types.Mandate, error) {
			return q.k.Mandates.Get(ctx, key.K2())
		},
		query.WithCollectionPaginationPairPrefix[string, string](account))
	if err != nil {
		return nil, err
	}
	return &types.QueryMandatesResponse{Mandates: list, Pagination: next}, nil
}

func (q queryServer) Versions(ctx context.Context, req *types.QueryVersionsRequest) (*types.QueryVersionsResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.Versions, page,
		func(_ collections.Pair[string, uint64], v types.MandateVersion) (types.MandateVersion, error) {
			return v, nil
		},
		query.WithCollectionPaginationPairPrefix[string, uint64](req.Id))
	if err != nil {
		return nil, err
	}
	return &types.QueryVersionsResponse{Versions: list, Pagination: next}, nil
}

func (q queryServer) Delegation(ctx context.Context, req *types.QueryDelegationRequest) (*types.QueryDelegationResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	d, err := q.k.Delegations.Get(ctx, req.IntentId)
	if err != nil {
		return nil, queryError(err)
	}
	return &types.QueryDelegationResponse{Delegation: d}, nil
}

func (q queryServer) Administrator(ctx context.Context, req *types.QueryAdministratorRequest) (*types.QueryAdministratorResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	a, err := q.k.Administrators.Get(ctx, req.Principal)
	if err != nil {
		return nil, queryError(err)
	}
	return &types.QueryAdministratorResponse{Administrator: a}, nil
}

func (q queryServer) SigningBytes(_ context.Context, req *types.QuerySigningBytesRequest) (*types.QuerySigningBytesResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	b, err := req.Intent.SigningBytes()
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	_, id, err := req.Intent.Doc.SigningBytes()
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &types.QuerySigningBytesResponse{SigningBytes: b, IntentId: id}, nil
}
