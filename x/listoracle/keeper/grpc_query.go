package keeper

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/listoracle/types"
	"github.com/terra-money/core/v2/x/pledgeway"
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

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	return &types.QueryParamsResponse{Params: params}, err
}

func (q queryServer) Sources(ctx context.Context, _ *types.QuerySourcesRequest) (*types.QuerySourcesResponse, error) {
	sources, err := q.k.sources(sdk.UnwrapSDKContext(ctx))
	return &types.QuerySourcesResponse{Sources: sources}, err
}

func (q queryServer) LookupWallet(goCtx context.Context, req *types.QueryLookupWalletRequest) (*types.QueryLookupWalletResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	address, err := hex.DecodeString(strings.TrimPrefix(strings.ToLower(req.Address), "0x"))
	if err != nil && req.Network == params.LocalNetwork {
		address, err = sdk.AccAddressFromBech32(req.Address)
	}
	if err != nil || len(address) == 0 || req.Network == "" {
		return nil, status.Error(codes.InvalidArgument, "the lookup needs a network and an address in hex, or in this chain's bech32 for the local network")
	}
	height := req.Height
	if height == 0 {
		height = ctx.BlockHeight()
	}
	if height < 0 || height > ctx.BlockHeight() {
		return nil, status.Errorf(codes.InvalidArgument, "height must be from 0 to %d", ctx.BlockHeight())
	}
	sources, err := q.k.sources(ctx)
	if err != nil {
		return nil, err
	}
	res := &types.QueryLookupWalletResponse{Height: height}
	for _, s := range sources {
		matches, err := q.k.matches(ctx, s.Id, req.Network, address, height)
		if err != nil {
			return nil, err
		}
		coverage, err := q.k.coverage(ctx, s, req.Network, height)
		if err != nil {
			return nil, err
		}
		res.Matches = append(res.Matches, matches...)
		res.Sources = append(res.Sources, types.SourceCoverage{Source: s.Id, Coverage: coverage, Simulated: s.Simulated, Shadow: s.Shadow})
	}
	return res, nil
}

func (q queryServer) GetSourceStatus(goCtx context.Context, req *types.QueryGetSourceStatusRequest) (*types.QueryGetSourceStatusResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	source, err := q.k.source(ctx, req.Source)
	if err != nil {
		return nil, queryError(err)
	}
	res := &types.QueryGetSourceStatusResponse{Source: source}
	// Coverage does not differ between the networks a source covers.
	if res.Coverage, err = q.k.coverage(ctx, source, source.Networks[0], ctx.BlockHeight()); err != nil {
		return nil, err
	}
	if res.Stored, err = q.k.index(ctx, source.Id); err != nil {
		return nil, err
	}
	last, err := q.k.checkpoint(ctx, source.Id, ctx.BlockHeight())
	if last.AppliedHeight > 0 {
		res.LastComplete = &last
	}
	if err != nil {
		return nil, err
	}
	load, ok, err := q.k.load(ctx, source.Id)
	if ok {
		res.Load = &load
	}
	return res, err
}

func (q queryServer) Memberships(goCtx context.Context, req *types.QueryMembershipsRequest) (*types.QueryMembershipsResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if _, err := q.k.source(ctx, req.Source); err != nil {
		return nil, queryError(err)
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
	memberships, next, err := query.CollectionPaginate(ctx, q.k.Memberships, &page,
		func(_ membershipKey, m types.Membership) (types.Membership, error) { return m, nil },
		func(o *query.CollectionsPaginateOptions[membershipKey]) {
			prefix := collections.QuadPrefix[string, string, string, int64](req.Source)
			o.Prefix = &prefix
		})
	return &types.QueryMembershipsResponse{Memberships: memberships, Pagination: next}, err
}
