package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/intents/types"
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

func (q queryServer) Type(ctx context.Context, req *types.QueryTypeRequest) (*types.QueryTypeResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	t, err := q.k.GetType(sdk.UnwrapSDKContext(ctx), req.Name, req.Version)
	if err != nil {
		return nil, queryError(err)
	}
	return &types.QueryTypeResponse{Type: t}, nil
}

// Types lists one namespace, or every type when none is named.
func (q queryServer) Types(ctx context.Context, req *types.QueryTypesRequest) (*types.QueryTypesResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	var opts []func(*query.CollectionsPaginateOptions[typeKey])
	if req.Namespace != "" {
		opts = append(opts, query.WithCollectionPaginationPairPrefix[string, collections.Pair[string, uint32]](req.Namespace))
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.Types, page,
		func(_ typeKey, t types.IntentType) (types.IntentType, error) { return t, nil }, opts...)
	if err != nil {
		return nil, err
	}
	return &types.QueryTypesResponse{Types: list, Pagination: next}, nil
}

func (q queryServer) Intent(ctx context.Context, req *types.QueryIntentRequest) (*types.QueryIntentResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	i, err := q.k.GetIntent(sdk.UnwrapSDKContext(ctx), req.Id)
	if err != nil {
		return nil, queryError(err)
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	fills, next, err := query.CollectionPaginate(ctx, q.k.Fills, page,
		func(_ pairKey, f types.Fill) (types.Fill, error) { return f, nil },
		query.WithCollectionPaginationPairPrefix[string, string](i.Id))
	if err != nil {
		return nil, err
	}
	return &types.QueryIntentResponse{Intent: i, Fills: fills, Pagination: next}, nil
}

// IntentsByPrincipal lists a principal's intents in the order of their nonces.
func (q queryServer) IntentsByPrincipal(ctx context.Context, req *types.QueryIntentsByPrincipalRequest) (*types.QueryIntentsByPrincipalResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	if _, err := pledgeway.Address("principal", req.Principal); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.Nonces, page,
		func(_ pairKey, id string) (types.Intent, error) { return q.k.Intents.Get(ctx, id) },
		query.WithCollectionPaginationPairPrefix[string, string](req.Principal))
	if err != nil {
		return nil, err
	}
	return &types.QueryIntentsByPrincipalResponse{Intents: list, Pagination: next}, nil
}

func (q queryServer) Fill(ctx context.Context, req *types.QueryFillRequest) (*types.QueryFillResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	f, err := q.k.Fills.Get(ctx, collections.Join(req.IntentId, req.FillId))
	if err != nil {
		return nil, queryError(err)
	}
	return &types.QueryFillResponse{Fill: f}, nil
}

// SigningBytes encodes any terms, accepted or not, so that a client can
// compare its own encoding.
func (q queryServer) SigningBytes(_ context.Context, req *types.QuerySigningBytesRequest) (*types.QuerySigningBytesResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	b, id, err := req.Doc.SigningBytes()
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &types.QuerySigningBytesResponse{SigningBytes: b, Id: id}, nil
}
