package types

import (
	sdk "github.com/cosmos/cosmos-sdk/types"

	intents "github.com/terra-money/core/v2/x/intents/types"
)

// Intents is the part of x/intents that this module uses.
type Intents interface {
	// Submit accepts a signed intent, or returns existing for one it has.
	Submit(ctx sdk.Context, msg *intents.MsgSubmitIntent) (id string, existing bool, err error)
	// Fill performs an accepted intent through its handler.
	Fill(ctx sdk.Context, executor string, c intents.FillCommand) (fill intents.Fill, existing bool, err error)
	// GetIntent returns one intent, or pledgeway.ErrNotFound.
	GetIntent(ctx sdk.Context, id string) (intents.Intent, error)
}
