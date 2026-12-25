package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/obligations/types"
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

func (q queryServer) Obligation(goCtx context.Context, req *types.QueryObligationRequest) (*types.QueryObligationResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	ctx := sdk.UnwrapSDKContext(goCtx)
	o, err := q.k.GetObligation(ctx, req.Id)
	if err != nil {
		return nil, queryError(err)
	}
	paid, err := q.k.paid(ctx, o)
	if err != nil {
		return nil, err
	}
	pending, err := q.k.unreported(ctx, o)
	if err != nil {
		return nil, err
	}
	o.OpenExceptions += uint32(len(pending))
	res := &types.QueryObligationResponse{Obligation: o}
	for i, due := range types.Due(o.Terms.Waterfall, o.Collected) {
		res.Tiers = append(res.Tiers, types.TierBalance{Tier: uint32(i), Recipient: o.Terms.Waterfall[i].Recipient, Due: due, Paid: paid[i]})
	}
	return res, nil
}

func (q queryServer) Obligations(goCtx context.Context, req *types.QueryObligationsRequest) (*types.QueryObligationsResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	page, err := q.page(goCtx, req.Pagination)
	if err != nil {
		return nil, err
	}
	var within []func(*query.CollectionsPaginateOptions[pairKey])
	if req.Namespace != "" {
		within = append(within, query.WithCollectionPaginationPairPrefix[string, string](req.Namespace))
	}
	found, next, err := query.CollectionPaginate(goCtx, q.k.Obligations, page, func(_ pairKey, o types.Obligation) (types.Obligation, error) {
		terms, err := q.k.Terms.Get(goCtx, o.Id)
		if err != nil {
			return o, err
		}
		pending, err := q.k.unreported(sdk.UnwrapSDKContext(goCtx), o)
		o.Terms, o.OpenExceptions = terms, o.OpenExceptions+uint32(len(pending))
		return o, err
	}, within...)
	if err != nil {
		return nil, queryError(err)
	}
	return &types.QueryObligationsResponse{Obligations: found, Pagination: next}, nil
}

func (q queryServer) Journal(goCtx context.Context, req *types.QueryJournalRequest) (*types.QueryJournalResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	page, err := q.page(goCtx, req.Pagination)
	if err != nil {
		return nil, err
	}
	if _, err := q.k.GetObligation(sdk.UnwrapSDKContext(goCtx), req.Obligation); err != nil {
		return nil, queryError(err)
	}
	found, next, err := query.CollectionPaginate(goCtx, q.k.Entries, page,
		func(_ collections.Pair[string, uint64], e types.JournalEntry) (types.JournalEntry, error) {
			return e, nil
		},
		query.WithCollectionPaginationPairPrefix[string, uint64](req.Obligation))
	if err != nil {
		return nil, queryError(err)
	}
	return &types.QueryJournalResponse{Entries: found, Pagination: next}, nil
}

func (q queryServer) Unallocated(goCtx context.Context, req *types.QueryUnallocatedRequest) (*types.QueryUnallocatedResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	page, err := q.page(goCtx, req.Pagination)
	if err != nil {
		return nil, err
	}
	use, left, err := q.k.residual(sdk.UnwrapSDKContext(goCtx), req.Source)
	if err != nil {
		return nil, queryError(err)
	}
	found, next, err := query.CollectionPaginate(goCtx, q.k.Allocations, page,
		func(_ allocationKey, a types.Allocation) (types.Allocation, error) { return a, nil },
		func(o *query.CollectionsPaginateOptions[allocationKey]) {
			prefix := collections.TriplePrefix[string, string, uint64](req.Source)
			o.Prefix = &prefix
		})
	if err != nil {
		return nil, queryError(err)
	}
	use.Allocations = found
	return &types.QueryUnallocatedResponse{Use: use, Unallocated: left, Pagination: next}, nil
}

func (q queryServer) Transfer(goCtx context.Context, req *types.QueryTransferRequest) (*types.QueryTransferResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	t, err := q.k.Transfers.Get(goCtx, req.Id)
	if err != nil {
		return nil, queryError(notFound(err, "transfer", req.Id))
	}
	return &types.QueryTransferResponse{Transfer: t}, nil
}

func (q queryServer) Exceptions(goCtx context.Context, req *types.QueryExceptionsRequest) (*types.QueryExceptionsResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	page, err := q.page(goCtx, req.Pagination)
	if err != nil {
		return nil, err
	}
	o, err := q.k.GetObligation(sdk.UnwrapSDKContext(goCtx), req.Obligation)
	if err != nil {
		return nil, queryError(err)
	}
	found, next, err := query.CollectionPaginate(goCtx, q.k.ExceptionsByObligation, page,
		func(key collections.Pair[string, uint64], _ collections.NoValue) (types.Exception, error) {
			return q.k.Exceptions.Get(goCtx, key.K2())
		}, query.WithCollectionPaginationPairPrefix[string, uint64](req.Obligation))
	if err != nil {
		return nil, queryError(err)
	}
	pending, err := q.k.unreported(sdk.UnwrapSDKContext(goCtx), o)
	if err != nil {
		return nil, err
	}
	res := &types.QueryExceptionsResponse{Exceptions: found, Pagination: next}
	for _, e := range pending {
		res.PendingSources = append(res.PendingSources, e.Reference)
	}
	return res, nil
}

func (q queryServer) Commitment(goCtx context.Context, req *types.QueryCommitmentRequest) (*types.QueryCommitmentResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	if _, _, err := pledgeway.ParseRef(req.Id, types.Ceilings().MaxIdLength); err != nil {
		return nil, err
	}
	commitment, err := req.Terms.Commitment(sdk.UnwrapSDKContext(goCtx).ChainID(), req.Id)
	if err != nil {
		return nil, err
	}
	return &types.QueryCommitmentResponse{Commitment: commitment}, nil
}
