package keeper

import (
	"context"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/types/query"

	"github.com/terra-money/core/v2/x/attestation/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type queryServer struct{ k *Keeper }

// NewQueryServerImpl returns the query service.
func NewQueryServerImpl(k *Keeper) types.QueryServer { return queryServer{k: k} }

var _ types.QueryServer = queryServer{}

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	return &types.QueryParamsResponse{Params: params}, nil
}

// page bounds a page request. It refuses an offset and a total, which would
// read every entry however small the page is.
func (q queryServer) page(ctx context.Context, req *query.PageRequest) (*query.PageRequest, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	max := uint64(params.MaxPageSize)
	if req == nil {
		return &query.PageRequest{Limit: max}, nil
	}
	if req.Offset != 0 || req.CountTotal {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "page by key: offset and count_total are not supported")
	}
	if req.Limit == 0 || req.Limit > max {
		return &query.PageRequest{Key: req.Key, Limit: max, Reverse: req.Reverse}, nil
	}
	return req, nil
}

func (q queryServer) Issuer(goCtx context.Context, req *types.QueryIssuerRequest) (*types.QueryIssuerResponse, error) {
	issuer, err := q.k.GetIssuer(sdk.UnwrapSDKContext(goCtx), req.Id)
	if err != nil {
		return nil, err
	}
	page, err := q.page(goCtx, req.Pagination)
	if err != nil {
		return nil, err
	}
	keys, next, err := query.CollectionPaginate(goCtx, q.k.Keys, page,
		func(_ keyRef, key types.IssuerKey) (types.IssuerKey, error) { return key, nil },
		query.WithCollectionPaginationPairPrefix[string, string](req.Id))
	if err != nil {
		return nil, err
	}
	return &types.QueryIssuerResponse{Issuer: issuer, Keys: keys, Pagination: next}, nil
}

func (q queryServer) Attestation(goCtx context.Context, req *types.QueryAttestationRequest) (*types.QueryAttestationResponse, error) {
	a, err := q.k.GetAttestation(sdk.UnwrapSDKContext(goCtx), req.Id)
	if err != nil {
		return nil, err
	}
	return &types.QueryAttestationResponse{Attestation: a}, nil
}

// AttestationBySource returns the newest record for the source, after any
// corrections.
func (q queryServer) AttestationBySource(goCtx context.Context, req *types.QueryAttestationBySourceRequest) (*types.QueryAttestationBySourceResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	id, err := find(ctx, q.k.Sources, collections.Join3(req.Issuer, req.Family, req.SourceRecordId), "source record", req.SourceRecordId)
	if err != nil {
		return nil, err
	}
	a, err := q.k.GetAttestation(ctx, id)
	if err != nil {
		return nil, err
	}
	return &types.QueryAttestationBySourceResponse{Attestation: a}, nil
}

func (q queryServer) VerifyAt(goCtx context.Context, req *types.QueryVerifyAtRequest) (*types.QueryVerifyAtResponse, error) {
	a, v, err := q.k.VerifyAt(sdk.UnwrapSDKContext(goCtx), req.Id, req.Height)
	if err != nil {
		return nil, err
	}
	return &types.QueryVerifyAtResponse{Attestation: a, Verification: v}, nil
}

// AttestationsBySubject lists records in the order they were accepted.
func (q queryServer) AttestationsBySubject(goCtx context.Context, req *types.QueryAttestationsBySubjectRequest) (*types.QueryAttestationsBySubjectResponse, error) {
	page, err := q.page(goCtx, req.Pagination)
	if err != nil {
		return nil, err
	}
	ctx := sdk.UnwrapSDKContext(goCtx)
	records, next, err := query.CollectionPaginate(goCtx, q.k.Subjects, page,
		func(entry collections.Pair[collections.Pair[string, string], position], _ collections.NoValue) (types.Attestation, error) {
			return q.k.GetAttestation(ctx, entry.K2().K2())
		},
		query.WithCollectionPaginationPairPrefix[collections.Pair[string, string], position](collections.Join(req.Audience, req.Subject)))
	if err != nil {
		return nil, err
	}
	return &types.QueryAttestationsBySubjectResponse{Attestations: records, Pagination: next}, nil
}

func (q queryServer) SigningBytes(goCtx context.Context, req *types.QuerySigningBytesRequest) (*types.QuerySigningBytesResponse, error) {
	params, err := q.k.Params.Get(goCtx)
	if err != nil {
		return nil, err
	}
	if len(req.Statement.Claims) > int(params.MaxClaimsBytes) {
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "claims are %d bytes and the limit is %d", len(req.Statement.Claims), params.MaxClaimsBytes)
	}
	b, err := req.Statement.SigningBytes()
	if err != nil {
		return nil, err
	}
	id, err := req.Statement.AttestationID()
	if err != nil {
		return nil, err
	}
	return &types.QuerySigningBytesResponse{SigningBytes: b, Id: id}, nil
}
