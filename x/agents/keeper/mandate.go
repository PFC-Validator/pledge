package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/agents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// SetAdministrator replaces or removes a principal's administrator.
func (k *Keeper) SetAdministrator(ctx sdk.Context, principal, administrator string) error {
	if _, err := pledgeway.Address("principal", principal); err != nil {
		return err
	}
	if administrator == "" {
		if err := k.Administrators.Remove(ctx, principal); err != nil {
			return err
		}
	} else {
		if err := (types.Administrator{Principal: principal, Address: administrator}).Validate(); err != nil {
			return err
		}
		if err := k.Administrators.Set(ctx, principal, administrator); err != nil {
			return err
		}
	}
	emit(ctx, types.EventAdministratorSet, principal, sdk.NewAttribute(types.AttributeAdministrator, administrator))
	return nil
}

// administers reports whether who may act for the principal's mandates.
func (k *Keeper) administers(ctx sdk.Context, principal, who string) (bool, error) {
	if who == principal {
		return true, nil
	}
	administrator, err := k.Administrators.Get(ctx, principal)
	if errors.Is(err, collections.ErrNotFound) {
		return false, nil
	}
	return err == nil && administrator == who, err
}

// Grant stores a mandate and returns its ID. Terms that were granted before
// return existing and change nothing: a revoked mandate stays revoked.
func (k *Keeper) Grant(ctx sdk.Context, granter string, terms types.MandateTerms) (id string, existing bool, err error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return "", false, err
	}
	if err := terms.Validate(params); err != nil {
		return "", false, err
	}
	allowed, err := k.administers(ctx, terms.Principal, granter)
	switch {
	case err != nil:
		return "", false, err
	case !allowed:
		return "", false, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s cannot grant the authority of %s", granter, terms.Principal)
	case granter == terms.Delegate:
		return "", false, errorsmod.Wrap(pledgeway.ErrUnauthorized, "an administrator cannot make itself the delegate")
	case terms.ChainId != ctx.ChainID():
		return "", false, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the mandate is for chain %.80q", terms.ChainId)
	}
	if _, id, err = terms.SigningBytes(); err != nil {
		return "", false, err
	}
	if has, err := k.Mandates.Has(ctx, id); err != nil || has {
		return id, has, err
	}
	if terms.Scope.Expires.Reached(ctx) {
		return "", false, errorsmod.Wrap(pledgeway.ErrExpired, "the mandate")
	}
	for _, h := range terms.Scope.Handlers {
		if !k.guarded[h] {
			return "", false, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "handler %s does not check mandates", h)
		}
	}
	m := types.Mandate{
		Id: id, Terms: terms, Scope: terms.Scope, GrantedBy: granter, GrantedHeight: ctx.BlockHeight(),
	}
	if err := atomically(ctx, func(ctx sdk.Context) error {
		if err := k.ByPrincipal.Set(ctx, collections.Join(terms.Principal, id)); err != nil {
			return err
		}
		if err := k.ByDelegate.Set(ctx, collections.Join(terms.Delegate, id)); err != nil {
			return err
		}
		if err := k.setScope(ctx, &m, terms.Scope, granter); err != nil {
			return err
		}
		emit(ctx, types.EventMandateGranted, id,
			sdk.NewAttribute(types.AttributePrincipal, terms.Principal),
			sdk.NewAttribute(types.AttributeDelegate, terms.Delegate),
			sdk.NewAttribute(types.AttributeSigner, granter))
		return nil
	}); err != nil {
		return "", false, err
	}
	return id, false, nil
}

// setScope stores a mandate with its next scope.
func (k *Keeper) setScope(ctx sdk.Context, m *types.Mandate, scope types.Scope, signer string) error {
	m.Scope = scope
	m.Version++
	if err := k.Versions.Set(ctx, collections.Join(m.Id, m.Version), types.MandateVersion{
		MandateId: m.Id, Version: m.Version, Scope: scope, ChangedBy: signer, Height: ctx.BlockHeight(),
	}); err != nil {
		return err
	}
	return k.Mandates.Set(ctx, m.Id, *m)
}

// restrictable returns a mandate to someone who may reduce or revoke it.
func (k *Keeper) restrictable(ctx sdk.Context, id, signer string) (types.Mandate, types.Params, error) {
	m, err := k.GetMandate(ctx, id)
	if err != nil {
		return m, types.Params{}, err
	}
	allowed, err := k.administers(ctx, m.Terms.Principal, signer)
	if err != nil {
		return m, types.Params{}, err
	}
	// The revoker may be empty, and a signer never is.
	if signer == "" || !allowed && signer != m.Terms.Revoker {
		return m, types.Params{}, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s cannot restrict mandate %s", signer, id)
	}
	params, err := k.Params.Get(ctx)
	return m, params, err
}

// Reduce narrows a mandate and returns its version. It applies at once, also
// to intents that are open.
func (k *Keeper) Reduce(ctx sdk.Context, signer, id string, scope types.Scope) (uint64, error) {
	m, params, err := k.restrictable(ctx, id, signer)
	if err != nil {
		return 0, err
	}
	if err := scope.Validate(params); err != nil {
		return 0, err
	}
	if scope.Equals(m.Scope) {
		return m.Version, nil
	}
	if m.IsRevoked() {
		return 0, errorsmod.Wrapf(pledgeway.ErrState, "mandate %s was revoked", id)
	}
	if err := scope.NarrowerThan(m.Scope); err != nil {
		return 0, err
	}
	if err := atomically(ctx, func(ctx sdk.Context) error { return k.setScope(ctx, &m, scope, signer) }); err != nil {
		return 0, err
	}
	emit(ctx, types.EventMandateReduced, id,
		sdk.NewAttribute(types.AttributeVersion, versionString(m.Version)),
		sdk.NewAttribute(types.AttributeSigner, signer))
	return m.Version, nil
}

// Revoke ends a mandate. Intents opened under it can pay nothing from this
// moment on. Revoking again changes nothing.
func (k *Keeper) Revoke(ctx sdk.Context, signer, id, reason string) error {
	m, params, err := k.restrictable(ctx, id, signer)
	if err != nil {
		return err
	}
	if err := params.CheckReason(reason); err != nil {
		return err
	}
	if m.IsRevoked() {
		return nil
	}
	m.RevokedBy, m.RevokedHeight, m.RevokedReason = signer, ctx.BlockHeight(), reason
	if err := k.Mandates.Set(ctx, id, m); err != nil {
		return err
	}
	emit(ctx, types.EventMandateRevoked, id,
		sdk.NewAttribute(types.AttributePrincipal, m.Terms.Principal),
		sdk.NewAttribute(types.AttributeDelegate, m.Terms.Delegate),
		sdk.NewAttribute(types.AttributeSigner, signer),
		sdk.NewAttribute(types.AttributeReason, reason))
	return nil
}
