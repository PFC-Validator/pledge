package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/incentives/types"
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

func (q queryServer) known(ctx context.Context, program string) error {
	_, err := q.k.GetProgram(sdk.UnwrapSDKContext(ctx), program)
	return asStatus(err)
}

// asOf processes the cutoffs that are due in a context that is thrown away.
// It returns the height that the answer is for.
func (q queryServer) asOf(ctx sdk.Context, program string) (sdk.Context, types.Program, int64, uint64, error) {
	ctx, _ = ctx.CacheContext()
	p, err := q.k.advance(ctx, program)
	if err != nil {
		return ctx, p, 0, 0, asStatus(err)
	}
	height, backlog := ctx.BlockHeight(), p.Backlog(ctx.BlockHeight())
	if backlog > 0 {
		height, _ = p.Cutoff()
	}
	return ctx, p, height, backlog, nil
}

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	return &types.QueryParamsResponse{Params: params}, nil
}

func (q queryServer) Program(goCtx context.Context, req *types.QueryProgramRequest) (*types.QueryProgramResponse, error) {
	ctx, p, height, backlog, err := q.asOf(sdk.UnwrapSDKContext(goCtx), req.Id)
	if err != nil {
		return nil, err
	}
	gauges, err := q.k.gauges(ctx, p.Id)
	if err != nil {
		return nil, err
	}
	for _, g := range gauges {
		if err := q.k.accrue(ctx, p, &g, height); err != nil {
			return nil, err
		}
	}
	it, err := q.k.Budgets.Iterate(ctx, collections.NewPrefixedPairRange[string, string](p.Id))
	if err != nil {
		return nil, err
	}
	budgets, err := it.Values()
	if err != nil {
		return nil, err
	}
	return &types.QueryProgramResponse{Program: p, Budgets: budgets, Height: height, Backlog: backlog}, nil
}

func (q queryServer) Programs(ctx context.Context, req *types.QueryProgramsRequest) (*types.QueryProgramsResponse, error) {
	programs, page, err := paged(q, ctx, q.k.Programs, req.Pagination)
	if err != nil {
		return nil, err
	}
	return &types.QueryProgramsResponse{Programs: programs, Pagination: page}, nil
}

func (q queryServer) Gauges(ctx context.Context, req *types.QueryGaugesRequest) (*types.QueryGaugesResponse, error) {
	if err := q.known(ctx, req.Program); err != nil {
		return nil, err
	}
	gauges, err := q.k.gauges(sdk.UnwrapSDKContext(ctx), req.Program)
	if err != nil {
		return nil, err
	}
	return &types.QueryGaugesResponse{Gauges: gauges}, nil
}

func (q queryServer) Position(goCtx context.Context, req *types.QueryPositionRequest) (*types.QueryPositionResponse, error) {
	ctx, p, height, backlog, err := q.asOf(sdk.UnwrapSDKContext(goCtx), req.Program)
	if err != nil {
		return nil, err
	}
	g, err := q.k.gauge(ctx, p.Id, req.Gauge)
	if err != nil {
		return nil, asStatus(err)
	}
	pos, err := q.k.Positions.Get(ctx, collections.Join3(p.Id, g.Id, req.Owner))
	if err != nil {
		return nil, asStatus(notFound(err, "position of", req.Owner))
	}
	if err := q.k.accrue(ctx, p, &g, height); err != nil {
		return nil, err
	}
	res := &types.QueryPositionResponse{Height: height, Backlog: backlog}
	for d, denom := range p.Denoms {
		pos.Credits[d].Settle(pos.Staked, g.Streams[d].Index)
		if whole := pos.Credits[d].Whole(); whole.IsPositive() {
			res.Claimable = append(res.Claimable, sdk.NewCoin(denom, whole))
		}
	}
	res.Position = pos
	return res, nil
}

func (q queryServer) Positions(ctx context.Context, req *types.QueryPositionsRequest) (*types.QueryPositionsResponse, error) {
	if _, err := q.k.gauge(sdk.UnwrapSDKContext(ctx), req.Program, req.Gauge); err != nil {
		return nil, asStatus(err)
	}
	positions, page, err := paged(q, ctx, q.k.Positions, req.Pagination, func(o *query.CollectionsPaginateOptions[positionKey]) {
		prefix := collections.TripleSuperPrefix[string, uint64, string](req.Program, req.Gauge)
		o.Prefix = &prefix
	})
	if err != nil {
		return nil, err
	}
	return &types.QueryPositionsResponse{Positions: positions, Pagination: page}, nil
}

func (q queryServer) Fundings(ctx context.Context, req *types.QueryFundingsRequest) (*types.QueryFundingsResponse, error) {
	if err := q.known(ctx, req.Program); err != nil {
		return nil, err
	}
	fundings, page, err := paged(q, ctx, q.k.Fundings, req.Pagination, query.WithCollectionPaginationPairPrefix[string, string](req.Program))
	if err != nil {
		return nil, err
	}
	return &types.QueryFundingsResponse{Fundings: fundings, Pagination: page}, nil
}

func (q queryServer) Receipts(ctx context.Context, req *types.QueryReceiptsRequest) (*types.QueryReceiptsResponse, error) {
	if err := q.known(ctx, req.Program); err != nil {
		return nil, err
	}
	receipts, page, err := paged(q, ctx, q.k.Receipts, req.Pagination, func(o *query.CollectionsPaginateOptions[receiptKey]) {
		prefix := collections.TriplePrefix[string, uint64, string](req.Program)
		o.Prefix = &prefix
	})
	if err != nil {
		return nil, err
	}
	return &types.QueryReceiptsResponse{Receipts: receipts, Pagination: page}, nil
}
