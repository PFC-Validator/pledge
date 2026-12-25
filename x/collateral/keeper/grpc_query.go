package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/collateral/types"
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

// page bounds a page request. A count or an offset would read every entry.
func (q queryServer) page(ctx context.Context, req *query.PageRequest) (*query.PageRequest, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	limit := uint64(params.MaxPageSize)
	if req == nil {
		return &query.PageRequest{Limit: limit}, nil
	}
	if req.Offset > 0 || req.CountTotal {
		return nil, status.Error(codes.InvalidArgument, "page by key, without an offset or a count")
	}
	if req.Limit > 0 && req.Limit < limit {
		limit = req.Limit
	}
	return &query.PageRequest{Key: req.Key, Limit: limit, Reverse: req.Reverse}, nil
}

// pageOf reads one page of the entries under a first key.
func pageOf[V, T any, C query.Collection[pairKey, V]](q queryServer, ctx context.Context, coll C, first string, req *query.PageRequest, read func(pairKey, V) (T, error)) ([]T, *query.PageResponse, error) {
	req, err := q.page(ctx, req)
	if err != nil {
		return nil, nil, err
	}
	return query.CollectionPaginate(ctx, coll, req, read, query.WithCollectionPaginationPairPrefix[string, string](first))
}

func value[V any](_ pairKey, v V) (V, error) { return v, nil }

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	return &types.QueryParamsResponse{Params: params}, nil
}

func (q queryServer) Vault(goCtx context.Context, req *types.QueryVaultRequest) (*types.QueryVaultResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	vault, err := q.k.GetVault(ctx, req.Id)
	if err != nil {
		return nil, asStatus(err)
	}
	res := &types.QueryVaultResponse{Vault: vault}
	for _, denom := range vault.Denoms {
		ledger, err := q.k.ledger(ctx, vault.Id, denom)
		if err != nil {
			return nil, err
		}
		res.Ledgers = append(res.Ledgers, ledger)
	}
	return res, nil
}

// Available fails when custody no longer covers the vault's credit, rather
// than report funds that are not there.
func (q queryServer) Available(goCtx context.Context, req *types.QueryAvailableRequest) (*types.QueryAvailableResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if err := sdk.ValidateDenom(req.Denom); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	vault, err := q.k.GetVault(ctx, req.Vault)
	if err != nil {
		return nil, asStatus(err)
	}
	ledger, err := q.k.ledger(ctx, vault.Id, req.Denom)
	if err != nil {
		return nil, err
	}
	available, err := q.k.custody.available(ctx, vault, ledger)
	if err != nil {
		return nil, err
	}
	return &types.QueryAvailableResponse{Available: available, Credited: ledger.Credited, Reserved: ledger.Reserved}, nil
}

func (q queryServer) Reservation(ctx context.Context, req *types.QueryReservationRequest) (*types.QueryReservationResponse, error) {
	r, err := q.k.GetReservation(sdk.UnwrapSDKContext(ctx), req.Id)
	if err != nil {
		return nil, asStatus(err)
	}
	claims, err := q.Claims(ctx, &types.QueryClaimsRequest{Reservation: r.Id})
	if err != nil {
		return nil, err
	}
	receipts, err := q.Receipts(ctx, &types.QueryReceiptsRequest{Reservation: r.Id})
	if err != nil {
		return nil, err
	}
	return &types.QueryReservationResponse{Reservation: r, Claims: claims.Claims, Receipts: receipts.Receipts}, nil
}

func (q queryServer) Reservations(ctx context.Context, req *types.QueryReservationsRequest) (*types.QueryReservationsResponse, error) {
	if _, err := q.k.GetVault(sdk.UnwrapSDKContext(ctx), req.Vault); err != nil {
		return nil, asStatus(err)
	}
	reservations, page, err := pageOf(q, ctx, q.k.VaultReservations, req.Vault, req.Pagination,
		func(key pairKey, _ collections.NoValue) (types.Reservation, error) {
			return q.k.Reservations.Get(ctx, key.K2())
		})
	if err != nil {
		return nil, err
	}
	return &types.QueryReservationsResponse{Reservations: reservations, Pagination: page}, nil
}

func (q queryServer) Claims(ctx context.Context, req *types.QueryClaimsRequest) (*types.QueryClaimsResponse, error) {
	if _, err := q.k.GetReservation(sdk.UnwrapSDKContext(ctx), req.Reservation); err != nil {
		return nil, asStatus(err)
	}
	claims, page, err := pageOf(q, ctx, q.k.Claims, req.Reservation, req.Pagination, value[types.Claim])
	if err != nil {
		return nil, err
	}
	return &types.QueryClaimsResponse{Claims: claims, Pagination: page}, nil
}

func (q queryServer) Receipts(ctx context.Context, req *types.QueryReceiptsRequest) (*types.QueryReceiptsResponse, error) {
	if _, err := q.k.GetReservation(sdk.UnwrapSDKContext(ctx), req.Reservation); err != nil {
		return nil, asStatus(err)
	}
	receipts, page, err := pageOf(q, ctx, q.k.Receipts, req.Reservation, req.Pagination, value[types.ConsumeReceipt])
	if err != nil {
		return nil, err
	}
	return &types.QueryReceiptsResponse{Receipts: receipts, Pagination: page}, nil
}

func (q queryServer) Unmatched(ctx context.Context, req *types.QueryUnmatchedRequest) (*types.QueryUnmatchedResponse, error) {
	if err := sdk.ValidateDenom(req.Denom); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	unmatched, err := q.k.escrow.unmatched(sdk.UnwrapSDKContext(ctx), req.Denom)
	if err != nil {
		return nil, err
	}
	return &types.QueryUnmatchedResponse{Unmatched: unmatched}, nil
}
