// Package types holds the Alliance LP book's state, messages and arithmetic.
package types

import (
	"math/big"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/address"
)

const (
	// ModuleName is not the package's name, because no store key may begin with
	// another one, and x/alliance has "alliance".
	ModuleName = "lpbook"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"

	// SimulatedKind is the venue kind of the built-in test pools, and
	// SimulatedAccount the module account that mints their shares. It needs the
	// minter and burner permissions.
	SimulatedKind    = "simulated"
	SimulatedAccount = "lpbook_simulated"

	// MaxIDLength bounds each half of an ID. An account and a venue together
	// still make one policy scope.
	MaxIDLength = 40
	// BasisPoints is the whole.
	BasisPoints = 10_000
	// MaxTermsVersions bounds an account's history of terms.
	MaxTermsVersions = 1_000

	maxPoolLength = 128
)

// MaxAmount bounds one amount, so that sums cannot overflow.
var MaxAmount = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 128))

var (
	ParamsKey           = collections.NewPrefix(1)
	VenuesKey           = collections.NewPrefix(2)
	AccountsKey         = collections.NewPrefix(3)
	TermsKey            = collections.NewPrefix(4)
	BalancesKey         = collections.NewPrefix(5)
	FundingsKey         = collections.NewPrefix(6)
	PositionsKey        = collections.NewPrefix(7)
	LotsKey             = collections.NewPrefix(8)
	OpenLotsKey         = collections.NewPrefix(9)
	HarvestsKey         = collections.NewPrefix(10)
	OperationsKey       = collections.NewPrefix(11)
	CustodiesKey        = collections.NewPrefix(12)
	SimulatedPoolsKey   = collections.NewPrefix(13)
	SimulatedHoldersKey = collections.NewPrefix(14)
	VenueSharesKey      = collections.NewPrefix(15)
)

// Event types.
const (
	EventVenueRegistered  = "VenueRegistered"
	EventVenueRetired     = "VenueRetired"
	EventAccountOpened    = "LiquidityAccountOpened"
	EventAccountChanged   = "LiquidityAccountChanged"
	EventAccountFunded    = "LiquidityAccountFunded"
	EventProvided         = "LiquidityProvided"
	EventWithdrawn        = "LiquidityWithdrawn"
	EventConverted        = "LiquidityConverted"
	EventCollected        = "LiquidityFeesCollected"
	EventFeesOwed         = "LiquidityFeesNotCollected"
	EventLegSettled       = "HarvestLegSettled"
	EventLegPending       = "HarvestLegPending"
	EventReturned         = "LiquidityReturned"
	EventHoldNotReleased  = "LiquidityLimitNotReleased"
	EventSimulatedTrade   = "SimulatedPoolTraded"
	EventSimulatedChanged = "SimulatedPoolChanged"
)

// CustodyAddress is where an account's funds are. No key and no module
// permission exists for it.
func CustodyAddress(account string) sdk.AccAddress {
	return address.Module(ModuleName, []byte("custody"), []byte(account))
}

// SimulatedPoolAddress holds a test pool's reserves.
func SimulatedPoolAddress(pool string) sdk.AccAddress {
	return address.Module(ModuleName, []byte(SimulatedKind), []byte(pool))
}

// SimulatedShareDenom is the denom of a test pool's shares.
func SimulatedShareDenom(pool string) string { return SimulatedKind + "/" + pool }
