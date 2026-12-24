package types

import (
	sdk "github.com/cosmos/cosmos-sdk/types"

	obligations "github.com/terra-money/core/v2/x/obligations/types"
)

// Policy is the part of x/policy that this module uses.
type Policy interface {
	// NamespaceOwner returns the owner, or pledgeway.ErrNotFound.
	NamespaceOwner(ctx sdk.Context, namespace string) (sdk.AccAddress, error)
}

// Obligations is the part of x/obligations that this module uses.
type Obligations interface {
	// GetObligation returns an obligation, or pledgeway.ErrNotFound.
	GetObligation(ctx sdk.Context, id string) (obligations.Obligation, error)
}
