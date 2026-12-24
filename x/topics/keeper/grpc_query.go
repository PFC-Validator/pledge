package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/topics/types"
)

type queryServer struct{ k *Keeper }

// NewQueryServerImpl returns the query service.
func NewQueryServerImpl(k *Keeper) types.QueryServer { return queryServer{k: k} }

var _ types.QueryServer = queryServer{}

// queryError keeps the error and gives it the matching gRPC code.
type queryError struct {
	error
	code codes.Code
}

func (e queryError) Unwrap() error              { return e.error }
func (e queryError) GRPCStatus() *status.Status { return status.New(e.code, e.Error()) }

func answer(err error) error {
	switch {
	case errors.Is(err, pledgeway.ErrNotFound):
		return queryError{err, codes.NotFound}
	case errors.Is(err, sdkerrors.ErrInvalidRequest):
		return queryError{err, codes.InvalidArgument}
	}
	return err
}

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	return &types.QueryParamsResponse{Params: params}, err
}

func (q queryServer) Topic(ctx context.Context, req *types.QueryTopicRequest) (*types.QueryTopicResponse, error) {
	t, err := q.k.topic(ctx, req.Id)
	if err != nil {
		return nil, answer(err)
	}
	return &types.QueryTopicResponse{Topic: t}, nil
}

func (q queryServer) Entries(ctx context.Context, req *types.QueryEntriesRequest) (*types.QueryEntriesResponse, error) {
	t, err := q.k.topic(ctx, req.Topic)
	if err != nil {
		return nil, answer(err)
	}
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	res := &types.QueryEntriesResponse{Cursor: req.After, FirstAvailable: t.FirstSequence}
	if req.After < t.FirstSequence-1 {
		// No entries go with a gap, so that a consumer that overlooks it
		// stands still instead of losing history.
		res.Gap, res.Archive = true, t.Archive
		return res, nil
	}
	limit := pageSize(uint64(req.Limit), params)
	err = q.k.Entries.Walk(ctx, collections.NewPrefixedPairRange[string, uint64](t.Id).StartExclusive(req.After),
		func(_ collections.Pair[string, uint64], e types.Entry) (bool, error) {
			res.Entries = append(res.Entries, e)
			res.Cursor = e.Sequence
			return uint64(len(res.Entries)) == limit, nil
		})
	return res, err
}

func pageSize(asked uint64, params types.Params) uint64 {
	if asked == 0 {
		return uint64(params.MaxPageSize)
	}
	return min(asked, uint64(params.MaxPageSize))
}

func (q queryServer) Command(ctx context.Context, req *types.QueryCommandRequest) (*types.QueryCommandResponse, error) {
	if _, err := q.k.topic(ctx, req.Topic); err != nil {
		return nil, answer(err)
	}
	c, err := q.k.command(ctx, req.Topic, req.CommandId)
	if err != nil {
		return nil, answer(err)
	}
	return &types.QueryCommandResponse{Command: c}, nil
}

func (q queryServer) Commands(ctx context.Context, req *types.QueryCommandsRequest) (*types.QueryCommandsResponse, error) {
	if _, err := q.k.topic(ctx, req.Topic); err != nil {
		return nil, answer(err)
	}
	if _, ok := types.CommandState_name[int32(req.State)]; !ok {
		return nil, status.Error(codes.InvalidArgument, "unknown command state")
	}
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	var page query.PageRequest
	if req.Pagination != nil {
		page = *req.Pagination
	}
	page.Limit = pageSize(page.Limit, params)
	res := &types.QueryCommandsResponse{}
	if req.State == types.CommandState_COMMAND_STATE_UNSPECIFIED {
		res.Commands, res.Pagination, err = query.CollectionPaginate(ctx, q.k.Commands, &page,
			func(_ collections.Pair[string, string], c types.Command) (types.Command, error) { return c, nil },
			query.WithCollectionPaginationPairPrefix[string, string](req.Topic))
		return res, err
	}
	res.Commands, res.Pagination, err = query.CollectionPaginate(ctx, q.k.ByState, &page,
		func(key collections.Triple[string, int32, uint64], id string) (types.Command, error) {
			return q.k.Commands.Get(ctx, collections.Join(key.K1(), id))
		},
		func(o *query.CollectionsPaginateOptions[collections.Triple[string, int32, uint64]]) {
			prefix := collections.TripleSuperPrefix[string, int32, uint64](req.Topic, int32(req.State))
			o.Prefix = &prefix
		})
	return res, err
}
