package types

import (
	"context"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

const (
	ModuleName = "ticker"
	StoreKey   = ModuleName
)

var (
	ParamsKey  = collections.NewPrefix(1)
	TargetsKey = collections.NewPrefix(2)
	NextIDKey  = collections.NewPrefix(3)
)

// TickMessage is what a contract receives at its sudo entry point. Accounts
// and other contracts cannot call sudo, so a tick always comes from the chain.
const TickMessage = `{"tick":{}}`

// Wasm is the part of the x/wasm keeper that this module uses.
type Wasm interface {
	HasContractInfo(ctx context.Context, contract sdk.AccAddress) bool
	Sudo(ctx context.Context, contract sdk.AccAddress, msg []byte) ([]byte, error)
}
