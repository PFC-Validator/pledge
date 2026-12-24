package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/randomness/beacon"
	"github.com/terra-money/core/v2/x/randomness/types"
)

type queryServer struct{ k *Keeper }

// NewQueryServerImpl returns the query service.
func NewQueryServerImpl(k *Keeper) types.QueryServer { return queryServer{k: k} }

func queryError(err error) error {
	if errors.Is(err, pledgeway.ErrNotFound) {
		return status.Error(codes.NotFound, err.Error())
	}
	return err
}

// page limits a request to the parameter's page size.
func (q queryServer) page(ctx context.Context, in *query.PageRequest) (*query.PageRequest, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	page := query.PageRequest{Limit: uint64(params.MaxPageSize)}
	if in != nil {
		if in.Offset != 0 || in.CountTotal {
			// Both walk the whole list, however long it is.
			return nil, status.Error(codes.InvalidArgument, "page with a key, not with an offset or a total count")
		}
		page.Key, page.Reverse = in.Key, in.Reverse
		if in.Limit != 0 {
			page.Limit = min(in.Limit, page.Limit)
		}
	}
	return &page, nil
}

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	return &types.QueryParamsResponse{Params: params}, err
}

func (q queryServer) Epochs(ctx context.Context, req *types.QueryEpochsRequest) (*types.QueryEpochsResponse, error) {
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	epochs, next, err := query.CollectionPaginate(ctx, q.k.Epochs, page,
		func(_ uint64, e types.Epoch) (types.Epoch, error) { return e, nil })
	return &types.QueryEpochsResponse{Epochs: epochs, Pagination: next}, err
}

func (q queryServer) GetRound(goCtx context.Context, req *types.QueryGetRoundRequest) (*types.QueryGetRoundResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	e, err := q.k.epoch(ctx, req.Epoch)
	if err != nil {
		return nil, queryError(err)
	}
	res := &types.QueryGetRoundResponse{Threshold: e.Key.Threshold, Simulated: e.Key.Simulated}
	res.Round, err = q.k.round(ctx, req.Epoch, req.Round)
	if errors.Is(err, pledgeway.ErrNotFound) {
		cutoff, ok := e.Cutoff(req.Round)
		if ok {
			// The next epoch may have ended this one before that round.
			next, err := q.k.Epochs.Get(ctx, req.Epoch+1)
			if err != nil && !errors.Is(err, collections.ErrNotFound) {
				return nil, err
			}
			ok = err != nil || cutoff <= next.ActivationHeight
		}
		if !ok {
			return nil, status.Errorf(codes.NotFound, "epoch %d has no round %d", req.Epoch, req.Round)
		}
		res.Round = types.Round{Epoch: req.Epoch, Number: req.Round, KeyId: e.KeyId, CutoffHeight: cutoff, Status: types.RoundStatus_ROUND_STATUS_SCHEDULED}
		return res, nil
	}
	if err != nil {
		return nil, err
	}
	res.Received, err = q.k.received(ctx, res.Round)
	return res, err
}

func (q queryServer) PendingRounds(ctx context.Context, req *types.QueryPendingRoundsRequest) (*types.QueryPendingRoundsResponse, error) {
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	rounds, next, err := query.CollectionPaginate(ctx, q.k.Pending, page,
		func(id roundID, _ collections.NoValue) (types.Round, error) { return q.k.Rounds.Get(ctx, id) })
	return &types.QueryPendingRoundsResponse{Rounds: rounds, Pagination: next}, err
}

// result reads a draw with everything that follows from its round. The seed
// and the sample are computed and never stored, so they cannot disagree with
// the proof.
func (q queryServer) result(ctx sdk.Context, id string) (types.Draw, types.Round, types.Epoch, types.DrawProof, error) {
	var (
		p types.DrawProof
		r types.Round
		e types.Epoch
	)
	d, err := q.k.draw(ctx, id)
	if err != nil {
		return d, r, e, p, queryError(err)
	}
	if r, err = q.k.round(ctx, d.Request.Epoch, d.Request.Round); err != nil {
		return d, r, e, p, err
	}
	if e, err = q.k.epoch(ctx, d.Request.Epoch); err != nil {
		return d, r, e, p, err
	}
	population, err := q.k.Audits.Get(ctx, id)
	switch {
	case err == nil:
		p.Population = &population
	case !errors.Is(err, collections.ErrNotFound):
		return d, r, e, p, err
	}
	p.Request, p.Key = d.Request, e.Key
	if r.Status != types.RoundStatus_ROUND_STATUS_READY {
		return d, r, e, p, nil
	}
	p.Signature, p.Output = r.Signature, r.Output
	p.Seed = beacon.Seed(r.Output, d.Request.Commitment())
	if p.Population == nil {
		return d, r, e, p, nil
	}
	p.Sample, err = population.Sample(p.Seed)
	return d, r, e, p, err
}

func (q queryServer) GetDraw(ctx context.Context, req *types.QueryGetDrawRequest) (*types.QueryGetDrawResponse, error) {
	d, r, e, p, err := q.result(sdk.UnwrapSDKContext(ctx), req.Draw)
	if err != nil {
		return nil, err
	}
	return &types.QueryGetDrawResponse{
		Draw: d, Status: r.Status, Reason: r.Reason, Seed: p.Seed, Population: p.Population, Sample: p.Sample, Simulated: e.Key.Simulated,
	}, nil
}

func (q queryServer) Proof(ctx context.Context, req *types.QueryProofRequest) (*types.QueryProofResponse, error) {
	_, r, _, p, err := q.result(sdk.UnwrapSDKContext(ctx), req.Draw)
	if err != nil {
		return nil, err
	}
	if r.Status != types.RoundStatus_ROUND_STATUS_READY {
		return nil, status.Errorf(codes.FailedPrecondition, "the round of draw %s is %s", req.Draw, r.Status)
	}
	return &types.QueryProofResponse{Proof: p}, nil
}
