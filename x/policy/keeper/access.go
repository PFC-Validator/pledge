package keeper

import (
	"slices"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/policy/types"
)

// administers reports whether who may restrict the scope at once. The guardian
// may be empty, and a signer never is.
func administers(rules types.Rules, who string) bool {
	return who == rules.Admin || who == rules.Guardian
}

func isRecovery(rules types.Rules, who string) bool { return slices.Contains(rules.Recovery, who) }

// guarded returns a scope's rules to its admin or guardian.
func (k *Keeper) guarded(ctx sdk.Context, scope, signer string) (types.Rules, types.Params, error) {
	rules, err := k.rules(ctx, scope)
	if err != nil {
		return rules, types.Params{}, err
	}
	if signer == "" || !administers(rules, signer) {
		return rules, types.Params{}, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only the admin or guardian of %s can restrict it", scope)
	}
	params, err := k.Params.Get(ctx)
	return rules, params, err
}

// checkReplace keeps the admin from taking over what the guardian imposed.
// The record would then no longer show that the guardian stands behind it.
func checkReplace(rules types.Rules, signer, imposedBy string) error {
	if imposedBy == rules.Guardian && signer != rules.Guardian {
		return errorsmod.Wrapf(pledgeway.ErrState, "the guardian of %s has already done this", rules.Scope)
	}
	return nil
}

// ownedNamespace returns a namespace to its owner.
func (k *Keeper) ownedNamespace(ctx sdk.Context, name, signer string) (types.Namespace, error) {
	n, err := k.namespace(ctx, name)
	if err == nil && n.Owner != signer {
		err = errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only the owner of namespace %s can do this", name)
	}
	return n, err
}

// beneficiary returns one that was not removed.
func (k *Keeper) beneficiary(ctx sdk.Context, scope, address string) (types.Beneficiary, error) {
	b, err := k.Beneficiaries.Get(ctx, collections.Join(scope, address))
	if err == nil && b.Removed {
		err = collections.ErrNotFound
	}
	return b, notFound(err, "beneficiary %.90q of %.80q", address, scope)
}

// pauses lists a scope's pauses, of which there are at most the list limit
// and one more.
func (k *Keeper) pauses(ctx sdk.Context, scope string) ([]types.Pause, error) {
	it, err := k.Pauses.Iterate(ctx, collections.NewPrefixedPairRange[string, string](scope))
	if err != nil {
		return nil, err
	}
	return it.Values()
}
