package types

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

// Accounts is the part of x/auth that this module uses.
type Accounts interface {
	// GetModuleAccount creates the account when there is none.
	GetModuleAccount(ctx context.Context, module string) sdk.ModuleAccountI
}
