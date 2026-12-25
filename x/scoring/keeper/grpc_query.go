package keeper

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/scoring/types"
)

type queryServer struct{ k *Keeper }

// NewQueryServerImpl returns the query service.
func NewQueryServerImpl(k *Keeper) types.QueryServer { return queryServer{k: k} }

// answer turns a missing object into the status that clients know.
func answer(err error) error {
	if errors.Is(err, pledgeway.ErrNotFound) || errors.Is(err, collections.ErrNotFound) {
		return status.Error(codes.NotFound, err.Error())
	}
	return err
}

// ranked puts the highest score first.
func ranked(scores []types.Score) []types.Score {
	slices.SortStableFunc(scores, func(a, b types.Score) int { return cmp.Compare(b.Score, a.Score) })
	return scores
}

func (q queryServer) Status(ctx context.Context, _ *types.QueryStatusRequest) (*types.QueryStatusResponse, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	state, err := q.k.State.Get(ctx)
	return &types.QueryStatusResponse{Params: params, State: state}, err
}

func (q queryServer) Scorecards(ctx context.Context, _ *types.QueryScorecardsRequest) (*types.QueryScorecardsResponse, error) {
	cards, err := q.k.scorecards(sdk.UnwrapSDKContext(ctx))
	return &types.QueryScorecardsResponse{Scorecards: cards}, err
}

func (q queryServer) Scores(goCtx context.Context, req *types.QueryScoresRequest) (*types.QueryScoresResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	period := req.Period
	if period == 0 {
		state, err := q.k.State.Get(ctx)
		if err != nil {
			return nil, err
		}
		period = state.Period - 1
	}
	p, err := q.k.Publications.Get(ctx, collections.Join(req.Scorecard, period))
	if err != nil {
		return nil, answer(notFound(err, "publication", req.Scorecard))
	}
	scores, err := q.k.scores(ctx, req.Scorecard, period)
	return &types.QueryScoresResponse{Publication: p, Scores: ranked(scores)}, err
}

func (q queryServer) Preview(goCtx context.Context, req *types.QueryPreviewRequest) (*types.QueryPreviewResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	c, err := q.k.GetScorecard(ctx, req.Scorecard)
	if err != nil {
		return nil, answer(err)
	}
	if len(req.Weights) > 0 {
		if err := c.CheckWeights(req.Weights); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		c = c.WithWeights(req.Weights)
	}
	state, err := q.k.State.Get(ctx)
	if err != nil {
		return nil, err
	}
	closed, err := q.k.Periods.Get(ctx, state.Period-1)
	if err != nil {
		return nil, answer(notFound(err, "a closed period of", c.Id))
	}
	scores, err := q.k.evaluate(ctx, c, closed)
	return &types.QueryPreviewResponse{Period: closed.Period, Scores: ranked(scores)}, err
}

func (q queryServer) Ratings(ctx context.Context, req *types.QueryRatingsRequest) (*types.QueryRatingsResponse, error) {
	it, err := q.k.Ratings.Iterate(ctx, collections.NewPrefixedPairRange[string, string](req.Scorecard))
	if err != nil {
		return nil, err
	}
	ratings, err := it.Values()
	return &types.QueryRatingsResponse{Ratings: ratings}, err
}

func (q queryServer) Validator(goCtx context.Context, req *types.QueryValidatorRequest) (*types.QueryValidatorResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	r, err := q.k.Validators.Get(ctx, req.Validator)
	if err != nil {
		return nil, answer(notFound(err, "record of validator", req.Validator))
	}
	state, err := q.k.State.Get(ctx)
	if err != nil {
		return nil, err
	}
	q.k.credit(ctx, &r, state.Blocks)
	return &types.QueryValidatorResponse{Record: r}, nil
}

func (q queryServer) Pools(ctx context.Context, _ *types.QueryPoolsRequest) (*types.QueryPoolsResponse, error) {
	set, err := q.k.PoolSet.Get(ctx)
	if err != nil {
		return nil, err
	}
	it, err := q.k.PoolRecords.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	records, err := it.Values()
	return &types.QueryPoolsResponse{Pools: set, Records: records}, err
}

func (q queryServer) AllianceGauge(ctx context.Context, _ *types.QueryAllianceGaugeRequest) (*types.QueryAllianceGaugeResponse, error) {
	g, err := q.k.AllianceGauge.Get(ctx)
	return &types.QueryAllianceGaugeResponse{Gauge: g}, err
}
