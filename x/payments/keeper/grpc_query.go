package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/payments/types"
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

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, queryError(err)
	}
	return &types.QueryParamsResponse{Params: params}, nil
}

func (q queryServer) Payment(c context.Context, req *types.QueryPaymentRequest) (*types.QueryPaymentResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	ctx := sdk.UnwrapSDKContext(c)
	res := &types.QueryPaymentResponse{Refunded: sdkmath.ZeroInt(), Height: ctx.BlockHeight()}
	payment, err := q.k.GetPayment(ctx, req.Payee, req.ChargeId)
	if err == nil {
		res.Status, res.Payment = types.PaymentStatus_PAYMENT_STATUS_SETTLED, &payment
		res.Refunded, err = q.k.refunded(ctx, req.Payee, req.ChargeId)
		return res, err
	}
	if !errors.Is(err, pledgeway.ErrNotFound) {
		return nil, err
	}
	it, err := q.k.OpenByCharge.Iterate(ctx, collections.NewSuperPrefixedTripleRange[string, string, string](req.Payee, req.ChargeId))
	if err != nil {
		return nil, err
	}
	defer it.Close()
	if it.Valid() {
		res.Status = types.PaymentStatus_PAYMENT_STATUS_PENDING
	}
	return res, nil
}

func (q queryServer) PaymentByAuthorization(ctx context.Context, req *types.QueryPaymentByAuthorizationRequest) (*types.QueryPaymentByAuthorizationResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	key, err := q.k.Authorizations.Get(ctx, req.Authorization)
	if err != nil {
		return nil, queryError(err)
	}
	payment, err := q.k.Payments.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	return &types.QueryPaymentByAuthorizationResponse{Payment: payment}, nil
}

func (q queryServer) Payments(ctx context.Context, req *types.QueryPaymentsRequest) (*types.QueryPaymentsResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, queryError(err)
	}
	page := query.PageRequest{}
	if req.Pagination != nil {
		page = *req.Pagination
	}
	// A total would read every record whatever the limit.
	page.CountTotal = false
	if max := uint64(params.MaxPageSize); page.Limit == 0 || page.Limit > max {
		page.Limit = max
	}
	list, next, err := query.CollectionPaginate(ctx, q.k.Payments, &page,
		func(_ pairKey, p types.Payment) (types.Payment, error) { return p, nil },
		query.WithCollectionPaginationPairPrefix[string, string](req.Payee))
	if err != nil {
		return nil, err
	}
	return &types.QueryPaymentsResponse{Payments: list, Pagination: next}, nil
}

// VerifyPayment settles in a cached context that is thrown away, so that it
// makes exactly the checks of a settlement.
func (q queryServer) VerifyPayment(c context.Context, req *types.QueryVerifyPaymentRequest) (*types.QueryVerifyPaymentResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	ctx, _ := sdk.UnwrapSDKContext(c).CacheContext()
	_, existing, err := q.k.Settle(ctx, &req.Settlement)
	if err != nil {
		codespace, code, _ := errorsmod.ABCIInfo(err, false)
		return &types.QueryVerifyPaymentResponse{Codespace: codespace, Code: code, Message: err.Error()}, nil
	}
	return &types.QueryVerifyPaymentResponse{Valid: true, Existing: existing}, nil
}

func (q queryServer) OfferKey(ctx context.Context, req *types.QueryOfferKeyRequest) (*types.QueryOfferKeyResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	key, err := q.k.OfferKeys.Get(ctx, req.Payee)
	if err != nil {
		return nil, queryError(err)
	}
	return &types.QueryOfferKeyResponse{OfferKey: key}, nil
}

func (q queryServer) SigningBytes(_ context.Context, req *types.QuerySigningBytesRequest) (*types.QuerySigningBytesResponse, error) {
	if req == nil {
		return nil, errEmptyRequest
	}
	b, err := req.Charge.SigningBytes()
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &types.QuerySigningBytesResponse{SigningBytes: b}, nil
}
