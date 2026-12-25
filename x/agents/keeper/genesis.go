package keeper

import (
	"context"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/agents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// InitGenesis restores exported state. x/intents must have been restored
// first, because every delegation is compared with its intent.
func (k *Keeper) InitGenesis(ctx sdk.Context, g types.GenesisState) error {
	if err := g.Validate(); err != nil {
		return err
	}
	if err := k.Params.Set(ctx, g.Params); err != nil {
		return err
	}
	for _, a := range g.Administrators {
		if err := k.Administrators.Set(ctx, a.Principal, a.Address); err != nil {
			return err
		}
	}
	principals := make(map[string]string, len(g.Mandates))
	for _, m := range g.Mandates {
		principals[m.Id] = m.Terms.Principal
		if err := k.Mandates.Set(ctx, m.Id, m); err != nil {
			return err
		}
		if err := k.ByPrincipal.Set(ctx, collections.Join(m.Terms.Principal, m.Id)); err != nil {
			return err
		}
		if err := k.ByDelegate.Set(ctx, collections.Join(m.Terms.Delegate, m.Id)); err != nil {
			return err
		}
	}
	for _, v := range g.Versions {
		if err := k.Versions.Set(ctx, collections.Join(v.MandateId, v.Version), v); err != nil {
			return err
		}
	}
	for _, u := range g.Usages {
		if err := k.Usages.Set(ctx, collections.Join(u.MandateId, u.Denom), u); err != nil {
			return err
		}
	}
	for _, d := range g.Delegations {
		if err := k.checkDelegation(ctx, d, principals[d.MandateId]); err != nil {
			return err
		}
		if err := k.Delegations.Set(ctx, d.IntentId, d); err != nil {
			return err
		}
	}
	for _, r := range g.RemotePayments {
		if err := k.RemotePayments.Set(ctx, r.Operation, r); err != nil {
			return err
		}
	}
	return nil
}

// checkDelegation compares a delegation with its intent: an open one has set
// aside exactly what it can still pay, and a closed one nothing.
func (k *Keeper) checkDelegation(ctx sdk.Context, d types.Delegation, principal string) error {
	if !k.guarded[d.Handler] {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "handler %.80q does not check mandates", d.Handler)
	}
	i, err := k.intents.GetIntent(ctx, d.IntentId)
	if err != nil {
		return err
	}
	reserved := sdkmath.ZeroInt()
	if i.IsOpen() {
		reserved = i.Remaining
	}
	if i.Doc.Principal != principal || i.Doc.Denom != d.Denom || !d.Reserved.Equal(reserved) || d.Spent.GT(i.Doc.Quantity) {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "delegation of intent %s does not match the intent", d.IntentId)
	}
	return nil
}

func values[K, V any](ctx context.Context, m collections.Map[K, V]) ([]V, error) {
	it, err := m.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}

// ExportGenesis returns the whole state in key order.
func (k *Keeper) ExportGenesis(ctx sdk.Context) (*types.GenesisState, error) {
	g := &types.GenesisState{}
	var err error
	if g.Params, err = k.Params.Get(ctx); err != nil {
		return nil, err
	}
	if err = k.Administrators.Walk(ctx, nil, func(principal, address string) (bool, error) {
		g.Administrators = append(g.Administrators, types.Administrator{Principal: principal, Address: address})
		return false, nil
	}); err != nil {
		return nil, err
	}
	if g.Mandates, err = values(ctx, k.Mandates); err != nil {
		return nil, err
	}
	if g.Versions, err = values(ctx, k.Versions); err != nil {
		return nil, err
	}
	if g.Usages, err = values(ctx, k.Usages); err != nil {
		return nil, err
	}
	if g.Delegations, err = values(ctx, k.Delegations); err != nil {
		return nil, err
	}
	g.RemotePayments, err = values(ctx, k.RemotePayments)
	return g, err
}
