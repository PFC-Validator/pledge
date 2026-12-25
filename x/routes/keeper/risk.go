package keeper

import (
	"errors"
	"slices"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	risktypes "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/routes/types"
)

func routeScope(id string) string   { return risktypes.TypeRoute + "/" + id }
func accountScope(id string) string { return risktypes.TypeIntermediateAccount + "/" + id }

// riskRequest describes one spending of a request to x/operationalrisk.
func riskRequest(scope, action string, r types.Request, amount sdk.Coin) risktypes.Request {
	return risktypes.Request{
		Scope: scope, Action: action, Operation: operation(action, r),
		Amounts: []risktypes.Amount{{Measure: amount.Denom, Amount: amount.Amount}}, Terms: r.Commitment,
	}
}

// operation is a request's operation ID in x/policy and x/operationalrisk.
func operation(action string, r types.Request) string { return action + "/" + r.Terms.Request }

// reserveRisk sets capacity aside for a packet, in the scope of its route and
// in that of the account it draws on.
func (k *Keeper) reserveRisk(ctx sdk.Context, r *types.Request, amount sdk.Coin) error {
	for _, scope := range []string{routeScope(r.Terms.Route), accountScope(r.Account)} {
		req := riskRequest(scope, types.ActionSend, *r, amount)
		req.Leg, req.EvidenceRule = r.Terms.Request, types.EvidenceRule
		op, replayed, err := k.risk.ReserveRisk(ctx, req)
		if err != nil {
			return err
		}
		if replayed {
			return errorsmod.Wrapf(pledgeway.ErrConflict, "scope %s has operation %s already", scope, req.Operation)
		}
		if op.Operation == "" {
			continue
		}
		r.RiskScopes = append(r.RiskScopes, scope)
		if err := k.countRisk(ctx, scope, 1); err != nil {
			return err
		}
	}
	return nil
}

func (k *Keeper) countRisk(ctx sdk.Context, scope string, change int64) error {
	n, err := k.RiskOpen.Get(ctx, scope)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if n = uint64(int64(n) + change); n == 0 {
		return k.RiskOpen.Remove(ctx, scope)
	}
	return k.RiskOpen.Set(ctx, scope, n)
}

// settle ends the charges of a packet whose outcome is proven. The money has
// already moved, so a refusal here is reported and does not undo the outcome.
func (k *Keeper) settle(ctx sdk.Context, r types.Request, refunded bool, evidence string) error {
	budget := k.policy.CommitBudget
	if refunded {
		budget = k.policy.ReleaseBudget
	}
	k.attempt(ctx, r.Terms.Request, "policy", func(ctx sdk.Context) error { return budget(ctx, operation(types.ActionSend, r)) })
	for _, scope := range r.RiskScopes {
		s := risktypes.Settlement{
			Scope: scope, Action: types.ActionSend, Operation: operation(types.ActionSend, r), EvidenceRule: types.EvidenceRule,
			Evidence: pledgeway.Hash([]byte(evidence)),
		}
		end := k.risk.CommitRisk
		if refunded {
			s.Cause, end = risktypes.ReleaseCause_RELEASE_CAUSE_REFUNDED, k.risk.ReleaseRisk
		}
		k.attempt(ctx, r.Terms.Request, scope, func(ctx sdk.Context) error { _, _, err := end(ctx, s); return err })
		if err := k.countRisk(ctx, scope, -1); err != nil {
			return err
		}
	}
	return nil
}

// attempt runs a step whose failure must not stop the caller.
func (k *Keeper) attempt(ctx sdk.Context, object, step string, do func(sdk.Context) error) {
	if err := atomic(ctx, do); err != nil {
		emit(ctx, types.EventSettlementSkipped, object,
			sdk.NewAttribute(types.AttributeState, step), sdk.NewAttribute(types.AttributeReason, err.Error()))
	}
}

// riskScopes are the scopes a shortfall of the account concerns.
func (k *Keeper) riskScopes(ctx sdk.Context, account string) ([]string, error) {
	it, err := k.AccountRoutes.Iterate(ctx, collections.NewPrefixedPairRange[string, string](account))
	if err != nil {
		return nil, err
	}
	keys, err := it.Keys()
	if err != nil {
		return nil, err
	}
	scopes := []string{accountScope(account)}
	for _, key := range keys {
		scopes = append(scopes, routeScope(key.K2()))
	}
	return scopes, nil
}

// report tells x/operationalrisk how much is missing. A scope that has no
// such signal, or that nobody registered, is not affected.
func (k *Keeper) report(ctx sdk.Context, l *types.Ledger, s types.Sample) error {
	account, err := k.GetAccount(ctx, l.Account)
	if err != nil {
		return err
	}
	scopes, err := k.riskScopes(ctx, l.Account)
	if err != nil {
		return err
	}
	commitment, err := sampleHash(s)
	if err != nil {
		return err
	}
	l.Reports++
	o := risktypes.Observation{
		Signal:        types.SignalShortfall + strconv.Itoa(slices.Index(account.Denoms, l.Denom)),
		SchemaVersion: 1, Unit: l.Denom, Revision: l.Reports, ObservedUnixTime: ctx.BlockTime().Unix(),
		Value: s.Missing(), Commitment: commitment,
	}
	for _, scope := range scopes {
		k.attempt(ctx, l.Account, scope, func(ctx sdk.Context) error { _, err := k.risk.Observe(ctx, scope, o); return err })
	}
	return nil
}

// reconcileRisk supplies the snapshot that a recovery in x/operationalrisk
// needs. It cannot end a trip.
func (k *Keeper) reconcileRisk(ctx sdk.Context, s types.Sample) error {
	scopes, err := k.riskScopes(ctx, s.Account)
	if err != nil {
		return err
	}
	commitment, err := sampleHash(s)
	if err != nil {
		return err
	}
	for _, scope := range scopes {
		open, err := k.RiskOpen.Get(ctx, scope)
		if err != nil && !errors.Is(err, collections.ErrNotFound) {
			return err
		}
		k.attempt(ctx, s.Account, scope, func(ctx sdk.Context) error {
			return k.risk.Reconcile(ctx, scope, commitment, s.Height, open)
		})
	}
	return nil
}

func sampleHash(s types.Sample) ([]byte, error) {
	b, err := s.Marshal()
	return pledgeway.Hash(b), err
}

// RouteSubjects makes a route's owner the owner of its risk scope.
func (k *Keeper) RouteSubjects() risktypes.Subjects { return routeSubjects{k} }

// AccountSubjects does the same for an intermediate account.
func (k *Keeper) AccountSubjects() risktypes.Subjects { return accountSubjects{k} }

type (
	routeSubjects   struct{ k *Keeper }
	accountSubjects struct{ k *Keeper }
)

func (s routeSubjects) SubjectOwner(ctx sdk.Context, ref string) (sdk.AccAddress, error) {
	r, err := s.k.GetRoute(ctx, ref)
	if err != nil {
		return nil, err
	}
	return sdk.AccAddressFromBech32(r.Owner)
}

func (s accountSubjects) SubjectOwner(ctx sdk.Context, ref string) (sdk.AccAddress, error) {
	a, err := s.k.GetAccount(ctx, ref)
	if err != nil {
		return nil, err
	}
	return sdk.AccAddressFromBech32(a.Owner)
}
