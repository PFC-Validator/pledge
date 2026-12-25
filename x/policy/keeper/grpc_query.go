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
	"github.com/terra-money/core/v2/x/policy/types"
)

type queryServer struct{ k *Keeper }

// NewQueryServerImpl returns the query service.
func NewQueryServerImpl(k *Keeper) types.QueryServer { return queryServer{k: k} }

var _ types.QueryServer = queryServer{}

// queryError gives a missing entry its gRPC code.
func queryError(err error) error {
	if errors.Is(err, pledgeway.ErrNotFound) {
		return status.Error(codes.NotFound, err.Error())
	}
	return err
}

func badRequest(err error) error { return status.Error(codes.InvalidArgument, err.Error()) }

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	return &types.QueryParamsResponse{Params: params}, err
}

func (q queryServer) Namespace(ctx context.Context, req *types.QueryNamespaceRequest) (*types.QueryNamespaceResponse, error) {
	n, err := q.k.namespace(sdk.UnwrapSDKContext(ctx), req.Name)
	return &types.QueryNamespaceResponse{Namespace: n}, queryError(err)
}

func (q queryServer) Rules(ctx context.Context, req *types.QueryRulesRequest) (*types.QueryRulesResponse, error) {
	rules, err := q.k.rules(sdk.UnwrapSDKContext(ctx), req.Scope)
	return &types.QueryRulesResponse{Rules: rules}, queryError(err)
}

func (q queryServer) Decision(ctx context.Context, req *types.QueryDecisionRequest) (*types.QueryDecisionResponse, error) {
	if err := req.Action.Validate(); err != nil {
		return nil, badRequest(err)
	}
	d, err := q.k.Evaluate(sdk.UnwrapSDKContext(ctx), req.Action)
	return &types.QueryDecisionResponse{Decision: d}, err
}

// Budget answers with the capacity refilled to the committed height.
func (q queryServer) Budget(goCtx context.Context, req *types.QueryBudgetRequest) (*types.QueryBudgetResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	rules, err := q.k.rules(ctx, req.Scope)
	if err != nil {
		return nil, queryError(err)
	}
	budget, ok := rules.Budget(req.Denom)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "%s has no budget for %.80q", req.Scope, req.Denom)
	}
	state, err := q.k.bucket(ctx, req.Scope, budget)
	return &types.QueryBudgetResponse{Budget: state}, err
}

func (q queryServer) Pauses(goCtx context.Context, req *types.QueryPausesRequest) (*types.QueryPausesResponse, error) {
	if err := types.ValidateScope(req.Scope); err != nil {
		return nil, badRequest(err)
	}
	pauses, err := q.k.pauses(sdk.UnwrapSDKContext(goCtx), req.Scope)
	return &types.QueryPausesResponse{Pauses: pauses}, err
}

func (q queryServer) BlockedWallets(ctx context.Context, req *types.QueryBlockedWalletsRequest) (*types.QueryBlockedWalletsResponse, error) {
	if err := types.ValidateScope(req.Scope); err != nil {
		return nil, badRequest(err)
	}
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	page := query.PageRequest{Limit: uint64(params.MaxPageSize)}
	if p := req.Pagination; p != nil {
		if p.Offset != 0 || p.CountTotal {
			// Both walk the whole list, however long it is.
			return nil, status.Error(codes.InvalidArgument, "page with a key, not with an offset or a total count")
		}
		page.Key, page.Reverse = p.Key, p.Reverse
		if p.Limit != 0 {
			page.Limit = min(p.Limit, page.Limit)
		}
	}
	wallets, next, err := query.CollectionPaginate(ctx, q.k.BlockedWallets, &page,
		func(_ blockedWalletKey, w types.BlockedWallet) (types.BlockedWallet, error) { return w, nil },
		func(o *query.CollectionsPaginateOptions[blockedWalletKey]) {
			prefix := collections.TriplePrefix[string, string, int32](req.Scope)
			o.Prefix = &prefix
		})
	return &types.QueryBlockedWalletsResponse{Wallets: wallets, Pagination: next}, err
}

func (q queryServer) Beneficiary(ctx context.Context, req *types.QueryBeneficiaryRequest) (*types.QueryBeneficiaryResponse, error) {
	b, err := q.k.beneficiary(sdk.UnwrapSDKContext(ctx), req.Scope, req.Address)
	return &types.QueryBeneficiaryResponse{Beneficiary: b}, queryError(err)
}

func (q queryServer) PendingChange(ctx context.Context, req *types.QueryPendingChangeRequest) (*types.QueryPendingChangeResponse, error) {
	c, err := q.k.Changes.Get(ctx, req.Id)
	return &types.QueryPendingChangeResponse{Change: c}, queryError(notFound(err, "change %d", req.Id))
}

func (q queryServer) Feed(ctx context.Context, req *types.QueryFeedRequest) (*types.QueryFeedResponse, error) {
	f, err := q.k.Feeds.Get(ctx, req.Id)
	return &types.QueryFeedResponse{Feed: f}, queryError(notFound(err, "feed %.80q", req.Id))
}

func (q queryServer) FeedEntry(ctx context.Context, req *types.QueryFeedEntryRequest) (*types.QueryFeedEntryResponse, error) {
	e, err := q.k.FeedEntries.Get(ctx, collections.Join(req.Feed, req.Address))
	return &types.QueryFeedEntryResponse{Entry: e}, queryError(notFound(err, "entry %.90q of feed %.80q", req.Address, req.Feed))
}
