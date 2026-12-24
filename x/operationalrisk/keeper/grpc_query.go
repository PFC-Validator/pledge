package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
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

// scope returns a scope as the next call would find it. What is due is applied
// to a copy.
func (q queryServer) scope(goCtx context.Context, id string) (sdk.Context, *live, error) {
	ctx, _ := sdk.UnwrapSDKContext(goCtx).CacheContext()
	if _, _, err := types.ParseScope(id); err != nil {
		return ctx, nil, badRequest(err)
	}
	l, err := q.k.load(ctx, id)
	return ctx, l, queryError(err)
}

// page limits a request. An offset or a total would walk the whole list.
func (q queryServer) page(ctx context.Context, p *query.PageRequest) (*query.PageRequest, error) {
	params, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	page := &query.PageRequest{Limit: uint64(params.MaxPageSize)}
	if p == nil {
		return page, nil
	}
	if p.Offset != 0 || p.CountTotal {
		return nil, status.Error(codes.InvalidArgument, "page with a key, not with an offset or a total count")
	}
	page.Key, page.Reverse = p.Key, p.Reverse
	if p.Limit != 0 {
		page.Limit = min(p.Limit, page.Limit)
	}
	return page, nil
}

func (q queryServer) Params(ctx context.Context, _ *types.QueryParamsRequest) (*types.QueryParamsResponse, error) {
	params, err := q.k.Params.Get(ctx)
	return &types.QueryParamsResponse{Params: params}, err
}

func (q queryServer) Scope(ctx context.Context, req *types.QueryScopeRequest) (*types.QueryScopeResponse, error) {
	_, l, err := q.scope(ctx, req.Scope)
	if err != nil {
		return nil, err
	}
	return &types.QueryScopeResponse{Scope: l.Scope, Version: l.v}, nil
}

func (q queryServer) Scopes(ctx context.Context, req *types.QueryScopesRequest) (*types.QueryScopesResponse, error) {
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	scopes, next, err := query.CollectionPaginate(ctx, q.k.Scopes, page, func(_ string, s types.Scope) (types.Scope, error) { return s, nil })
	return &types.QueryScopesResponse{Scopes: scopes, Pagination: next}, err
}

func (q queryServer) ScopeVersion(ctx context.Context, req *types.QueryScopeVersionRequest) (*types.QueryScopeVersionResponse, error) {
	v, err := q.k.Versions.Get(ctx, collections.Join(req.Scope, req.Version))
	return &types.QueryScopeVersionResponse{Version: v}, queryError(notFound(err, "version %d of scope %.80q", req.Version, req.Scope))
}

func (q queryServer) PendingScopeVersion(goCtx context.Context, req *types.QueryPendingScopeVersionRequest) (*types.QueryPendingScopeVersionResponse, error) {
	ctx, l, err := q.scope(goCtx, req.Scope)
	if err != nil {
		return nil, err
	}
	p, err := q.k.Pending.Get(ctx, l.Id)
	return &types.QueryPendingScopeVersionResponse{Pending: p}, queryError(notFound(err, "waiting version of scope %s", l.Id))
}

func (q queryServer) EffectiveState(goCtx context.Context, req *types.QueryEffectiveStateRequest) (*types.QueryEffectiveStateResponse, error) {
	ctx, l, err := q.scope(goCtx, req.Scope)
	if err != nil {
		return nil, err
	}
	state, reasons, err := q.k.assess(ctx, l)
	return &types.QueryEffectiveStateResponse{
		State: state, OwnState: l.State, RecoveryPending: l.PendingRecovery != 0, ScopeVersion: l.Version, Reasons: reasons,
	}, err
}

func (q queryServer) Decision(ctx context.Context, req *types.QueryDecisionRequest) (*types.QueryDecisionResponse, error) {
	if err := req.Request.Validate(); err != nil {
		return nil, badRequest(err)
	}
	d, err := q.k.Check(sdk.UnwrapSDKContext(ctx), req.Request)
	return &types.QueryDecisionResponse{Decision: d}, err
}

func (q queryServer) RiskBudget(goCtx context.Context, req *types.QueryRiskBudgetRequest) (*types.QueryRiskBudgetResponse, error) {
	ctx, l, err := q.scope(goCtx, req.Scope)
	if err != nil {
		return nil, err
	}
	b, ok := l.v.Budget(req.Budget)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "scope %s has no budget %.80q", l.Id, req.Budget)
	}
	u, err := q.k.usage(ctx, l.Id, b)
	if err != nil {
		return nil, err
	}
	now := b.Unit.Now(ctx)
	res := &types.QueryRiskBudgetResponse{
		Budget: b, Used: u.Used(), Reserved: u.Reserved, Remaining: u.Remaining(b.Capacity),
		CoveredFrom: u.First(now) * u.BucketWidth, CoveredTo: now, NextRefill: u.NextRefill(),
	}
	it, err := q.k.Open.Iterate(ctx, collections.NewPrefixedTripleRange[string, uint64, string](openPrefix(l.Id, b.Id)))
	if err != nil {
		return nil, err
	}
	defer it.Close()
	if it.Valid() {
		key, err := it.Key()
		if err != nil {
			return nil, err
		}
		op, err := q.k.opened(ctx, l.Id, key)
		if err != nil {
			return nil, err
		}
		res.OldestReservation = &op
	}
	return res, nil
}

func (q queryServer) Signal(goCtx context.Context, req *types.QuerySignalRequest) (*types.QuerySignalResponse, error) {
	ctx, l, err := q.scope(goCtx, req.Scope)
	if err != nil {
		return nil, err
	}
	s, ok := l.v.Signal(req.Signal)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "scope %s has no signal %.80q", l.Id, req.Signal)
	}
	r, found, err := q.k.latest(ctx, l.Id, s)
	if err != nil || !found {
		return &types.QuerySignalResponse{Signal: s}, err
	}
	return &types.QuerySignalResponse{Signal: s, Record: &r, Fresh: len(r.Digests) == 1 && newView(ctx, s, r.Observation).fresh}, nil
}

func (q queryServer) SignalHistory(goCtx context.Context, req *types.QuerySignalHistoryRequest) (*types.QuerySignalHistoryResponse, error) {
	page, err := q.page(goCtx, req.Pagination)
	if err != nil {
		return nil, err
	}
	ctx, l, err := q.scope(goCtx, req.Scope)
	if err != nil {
		return nil, err
	}
	s, ok := l.v.Signal(req.Signal)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "scope %s has no signal %.80q", l.Id, req.Signal)
	}
	records, next, err := query.CollectionPaginate(ctx, q.k.Records, page,
		func(_ recordKey, r types.SignalRecord) (types.SignalRecord, error) { return r, nil },
		func(o *query.CollectionsPaginateOptions[recordKey]) {
			prefix := collections.TripleSuperPrefix[string, string, uint64](l.Id, streamName(s.Name, s.Stream))
			o.Prefix = &prefix
		})
	return &types.QuerySignalHistoryResponse{Records: records, Pagination: next}, err
}

func (q queryServer) Operation(goCtx context.Context, req *types.QueryOperationRequest) (*types.QueryOperationResponse, error) {
	ctx, l, err := q.scope(goCtx, req.Scope)
	if err != nil {
		return nil, err
	}
	op, err := q.k.Operations.Get(ctx, collections.Join3(l.Id, l.v.Canonical(req.Action), req.Operation))
	return &types.QueryOperationResponse{Operation: op}, queryError(notFound(err, "operation %.80q", req.Operation))
}

func (q queryServer) Reservations(ctx context.Context, req *types.QueryReservationsRequest) (*types.QueryReservationsResponse, error) {
	if _, _, err := types.ParseScope(req.Scope); err != nil {
		return nil, badRequest(err)
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	ops, next, err := query.CollectionPaginate(ctx, q.k.Open, page,
		func(key openKey, _ collections.NoValue) (types.Operation, error) {
			return q.k.opened(sdk.UnwrapSDKContext(ctx), req.Scope, key)
		},
		func(o *query.CollectionsPaginateOptions[openKey]) {
			prefix := collections.TriplePrefix[string, uint64, string](openPrefix(req.Scope, ""))
			o.Prefix = &prefix
		})
	return &types.QueryReservationsResponse{Reservations: ops, Pagination: next}, err
}

func (q queryServer) Incident(ctx context.Context, req *types.QueryIncidentRequest) (*types.QueryIncidentResponse, error) {
	i, err := q.k.Incidents.Get(ctx, req.Id)
	return &types.QueryIncidentResponse{Incident: i}, queryError(notFound(err, "incident %d", req.Id))
}

func (q queryServer) Incidents(ctx context.Context, req *types.QueryIncidentsRequest) (*types.QueryIncidentsResponse, error) {
	if _, _, err := types.ParseScope(req.Scope); err != nil {
		return nil, badRequest(err)
	}
	page, err := q.page(ctx, req.Pagination)
	if err != nil {
		return nil, err
	}
	incidents, next, err := query.CollectionPaginate(ctx, q.k.ScopeIncidents, page,
		func(key collections.Pair[string, uint64], _ collections.NoValue) (types.Incident, error) {
			return q.k.Incidents.Get(ctx, key.K2())
		}, query.WithCollectionPaginationPairPrefix[string, uint64](req.Scope))
	return &types.QueryIncidentsResponse{Incidents: incidents, Pagination: next}, err
}

func (q queryServer) Recovery(ctx context.Context, req *types.QueryRecoveryRequest) (*types.QueryRecoveryResponse, error) {
	r, err := q.k.Recoveries.Get(ctx, req.Id)
	return &types.QueryRecoveryResponse{Recovery: r}, queryError(notFound(err, "recovery %d", req.Id))
}

func (q queryServer) PendingRecovery(goCtx context.Context, req *types.QueryPendingRecoveryRequest) (*types.QueryPendingRecoveryResponse, error) {
	ctx, l, err := q.scope(goCtx, req.Scope)
	if err != nil {
		return nil, err
	}
	if l.PendingRecovery == 0 {
		return nil, status.Errorf(codes.NotFound, "scope %s has no open recovery", l.Id)
	}
	r, err := q.k.Recoveries.Get(ctx, l.PendingRecovery)
	return &types.QueryPendingRecoveryResponse{Recovery: r}, err
}

func (q queryServer) Reconciliation(ctx context.Context, req *types.QueryReconciliationRequest) (*types.QueryReconciliationResponse, error) {
	r, err := q.k.Reconciliations.Get(ctx, req.Scope)
	return &types.QueryReconciliationResponse{Reconciliation: r}, queryError(notFound(err, "reconciliation of scope %.80q", req.Scope))
}
