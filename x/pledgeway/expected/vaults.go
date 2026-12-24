package expected

import (
	"context"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

// Actions of x/vaults. The scope is the pool or the issuer.
const (
	ActionVaultDeposit = "vaults.deposit"
	ActionVaultRedeem  = "vaults.redeem"
	ActionVaultDraw    = "vaults.draw"
	ActionVaultTrade   = "vaults.trade"
	ActionVaultIssue   = "vaults.issue"
)

// PoolCustody is x/collateral, for the module that owns the vaults of pooled
// funds. The owner of a vault can withdraw what it holds, so nobody else may
// act as that owner.
type PoolCustody interface {
	CreateVault(ctx sdk.Context, msg *collateral.MsgCreateVault) error
	Deposit(ctx sdk.Context, msg *collateral.MsgDeposit) (*collateral.MsgDepositResponse, error)
	Withdraw(ctx sdk.Context, msg *collateral.MsgWithdraw) (*collateral.MsgWithdrawResponse, error)
	// Credited is what the vault's ledger says it holds.
	Credited(ctx sdk.Context, vault, denom string) (sdkmath.Int, error)
}

// Namespaces is the part of x/policy's Msg server that opens a namespace.
type Namespaces interface {
	CreateNamespace(ctx context.Context, msg *policy.MsgCreateNamespace) (*policy.MsgCreateNamespaceResponse, error)
}

// ReferencePrices gives the committed price of one bank denom in another. The
// caller decides how old an observation may be.
type ReferencePrices interface {
	// ReferencePrice returns pledgeway.ErrNotFound for a pair without a price,
	// and pledgeway.ErrHeld while its source says not to use it.
	ReferencePrice(ctx sdk.Context, base, quote string) (ReferencePrice, error)
}

// ReferencePrice is a price between base units: an amount a of the base is
// worth a times Mantissa / 10^Scale base units of the quote. An adapter takes
// the decimals of both assets into account.
type ReferencePrice struct {
	Mantissa sdkmath.Int
	Scale    uint32
	// ObservedUnixTime is when the source saw the price. Repeating or
	// committing it again must not make it younger.
	ObservedUnixTime int64
}

// DenomIssuance is the part of the bank keeper that changes a supply. module
// is an account with the minter and burner permissions.
type DenomIssuance interface {
	GetSupply(ctx context.Context, denom string) sdk.Coin
	MintCoins(ctx context.Context, module string, amounts sdk.Coins) error
	BurnCoins(ctx context.Context, module string, amounts sdk.Coins) error
}
