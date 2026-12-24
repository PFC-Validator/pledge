package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/jobs/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type queryServer struct{ k *Keeper }

// NewQueryServerImpl returns the query service.
func NewQueryServerImpl(k *Keeper) types.QueryServer { return queryServer{k: k} }

var _ types.QueryServer = queryServer{}

var errEmptyRequest = status.Error(codes.InvalidArgument, "empty request")

// answer gives an error the status that a client expects.
func answer[R any](res *R, err error) (*R, error) {
	if errors.Is(err, pledgeway.ErrNotFound) || errors.Is(err, collections.ErrNotFound) {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

// page limits a page and drops the total, which would read every record.
func (q queryServer) page(ctx context.Context, asked *query.PageRequest) (*query.PageRequest, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	p := query.PageRequest{}
	if asked != nil {
		p = *asked
	}
	p.CountTotal = false
	if max := uint64(params.MaxPageSize); p.Limit == 0 || p.Limit > max {
		p.Limit = max
	}
	return &p, nil
}

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	return answer(&types.QueryParamsResponse{Params: params}, err)
}

func (q queryServer) Clock(c context.Context, req *types.QueryClockRequest) (*types.QueryClockResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	ctx := sdk.UnwrapSDKContext(c)
	clock, err := q.k.GetClock(ctx, req.Id)
	if err != nil {
		return answer[types.QueryClockResponse](nil, err)
	}
	position := clock.Position(ctx)
	return &types.QueryClockResponse{Clock: clock, Epoch: clock.Reached(position, 0), Position: position}, nil
}

func (q queryServer) Ledger(c context.Context, req *types.QueryLedgerRequest) (*types.QueryLedgerResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	ctx := sdk.UnwrapSDKContext(c)
	ledger, err := q.k.GetLedger(ctx, req.Id)
	if err != nil {
		return answer[types.QueryLedgerResponse](nil, err)
	}
	total, err := q.k.totalBefore(ctx, ledger.Id, types.MaxPosition)
	return answer(&types.QueryLedgerResponse{Ledger: ledger, Total: total}, err)
}

func (q queryServer) Weights(c context.Context, req *types.QueryWeightsRequest) (*types.QueryWeightsResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	ctx := sdk.UnwrapSDKContext(c)
	res, err := q.weights(ctx, req)
	return answer(res, err)
}

func (q queryServer) weights(ctx sdk.Context, req *types.QueryWeightsRequest) (*types.QueryWeightsResponse, error) {
	ledger, err := q.k.GetLedger(ctx, req.Ledger)
	if err != nil {
		return nil, err
	}
	clock, err := q.k.GetClock(ctx, ledger.Clock)
	if err != nil {
		return nil, err
	}
	res := &types.QueryWeightsResponse{}
	if res.Cutoff, err = clock.Cutoff(req.Epoch); err != nil {
		return nil, err
	}
	res.Final = clock.Position(ctx) >= res.Cutoff
	if res.Total, err = q.k.totalBefore(ctx, ledger.Id, res.Cutoff); err != nil {
		return nil, err
	}
	if req.Member != "" {
		e, err := q.k.weightBefore(ctx, ledger.Id, req.Member, res.Cutoff)
		res.Weights = []types.WeightEntry{e}
		return res, err
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	res.Weights, res.Pagination, err = query.CollectionPaginate(ctx, q.k.Members, page,
		func(key pairKey, _ collections.NoValue) (types.WeightEntry, error) {
			return q.k.weightBefore(ctx, ledger.Id, key.K2(), res.Cutoff)
		}, query.WithCollectionPaginationPairPrefix[string, string](ledger.Id))
	return res, err
}

func (q queryServer) Job(c context.Context, req *types.QueryJobRequest) (*types.QueryJobResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	ctx := sdk.UnwrapSDKContext(c)
	job, err := q.k.GetJob(ctx, req.Id)
	if err != nil {
		return answer[types.QueryJobResponse](nil, err)
	}
	clock, err := q.k.GetClock(ctx, job.Terms.Clock)
	if err != nil {
		return nil, err
	}
	res := &types.QueryJobResponse{Job: job, Position: clock.Position(ctx)}
	if job.Over() {
		return res, nil
	}
	if res.Opens, err = clock.At(job.NextEpoch, job.Terms.OpenAfter); err != nil {
		return nil, err
	}
	res.Closes = res.Opens - job.Terms.OpenAfter + job.Terms.CloseAfter
	res.Runnable = res.Position >= res.Opens
	return res, nil
}

func (q queryServer) Jobs(ctx context.Context, req *types.QueryJobsRequest) (*types.QueryJobsResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	jobs, next, err := query.CollectionPaginate(ctx, q.k.Jobs, page, func(_ string, j types.Job) (types.Job, error) { return j, nil })
	return answer(&types.QueryJobsResponse{Jobs: jobs, Pagination: next}, err)
}

func (q queryServer) Execution(ctx context.Context, req *types.QueryExecutionRequest) (*types.QueryExecutionResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	e, err := q.k.GetExecution(sdk.UnwrapSDKContext(ctx), req.Job, req.Epoch)
	return answer(&types.QueryExecutionResponse{Execution: e}, err)
}

func (q queryServer) Executions(ctx context.Context, req *types.QueryExecutionsRequest) (*types.QueryExecutionsResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.Executions, page,
		func(_ epochKey, e types.Execution) (types.Execution, error) { return e, nil },
		query.WithCollectionPaginationPairPrefix[string, uint64](req.Job))
	return answer(&types.QueryExecutionsResponse{Executions: list, Pagination: next}, err)
}

func (q queryServer) Vote(ctx context.Context, req *types.QueryVoteRequest) (*types.QueryVoteResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	v, err := q.k.Votes.Get(ctx, collections.Join(req.Job, req.Epoch))
	return answer(&types.QueryVoteResponse{Vote: v}, err)
}

func (q queryServer) Pool(ctx context.Context, req *types.QueryPoolRequest) (*types.QueryPoolResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	p, err := q.k.GetPool(sdk.UnwrapSDKContext(ctx), req.Job, req.Epoch)
	return answer(&types.QueryPoolResponse{Pool: p}, err)
}

func (q queryServer) Share(c context.Context, req *types.QueryShareRequest) (*types.QueryShareResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	ctx := sdk.UnwrapSDKContext(c)
	res, err := q.share(ctx, req)
	return answer(res, err)
}

func (q queryServer) share(ctx sdk.Context, req *types.QueryShareRequest) (*types.QueryShareResponse, error) {
	pool, err := q.k.GetPool(ctx, req.Job, req.Epoch)
	if err != nil {
		return nil, err
	}
	job, err := q.k.GetJob(ctx, req.Job)
	if err != nil {
		return nil, err
	}
	clock, err := q.k.GetClock(ctx, job.Terms.Clock)
	if err != nil {
		return nil, err
	}
	res := &types.QueryShareResponse{}
	if res.Weight, res.Amount, err = q.k.share(ctx, clock, pool, req.Member); err != nil {
		return nil, err
	}
	claim, err := q.k.Claims.Get(ctx, collections.Join3(req.Job, req.Epoch, req.Member))
	if err == nil {
		res.Claim = &claim
	} else if !errors.Is(err, collections.ErrNotFound) {
		return nil, err
	}
	return res, nil
}
