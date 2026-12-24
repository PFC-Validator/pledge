package types

import (
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	intents "github.com/terra-money/core/v2/x/intents/types"
)

// Intents is the part of x/intents that this module uses.
type Intents interface {
	// SubmitAuthorized accepts terms on another proof than the principal's
	// signature. It makes every check of a signed submission and calls
	// authorize in place of the signature check: after the terms and the nonce
	// are found valid, and before the handler's Open. Terms that were already
	// accepted return existing and authorize is not called.
	SubmitAuthorized(ctx sdk.Context, doc intents.IntentDoc, authorize func(ctx sdk.Context, id string) error) (id string, existing bool, err error)
	// Cancel closes what is left of the principal's intent.
	Cancel(ctx sdk.Context, principal, id string) (sdkmath.Int, error)
	// GetIntent returns one intent, or pledgeway.ErrNotFound.
	GetIntent(ctx sdk.Context, id string) (intents.Intent, error)
}
