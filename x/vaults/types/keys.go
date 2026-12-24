// Package types holds the vaults module's state, messages and limits, and the
// arithmetic of its shares.
package types

import (
	"math/big"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/types/address"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

const (
	// ModuleName names the module, its store and the account that mints and
	// burns for issuers.
	ModuleName = "vaults"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"

	// Namespace holds the x/collateral vaults of the pools. The custody
	// account owns it.
	Namespace = "vaults"
	// IssuedPrefix begins every denom an issuer mints.
	IssuedPrefix = "issued/"
)

const (
	// BasisPoints is one whole.
	BasisPoints = 10_000
	// SecondsPerYear is what yearly rates are divided by.
	SecondsPerYear = 31_536_000
	// SecondsPerDay is the window of the trade limit.
	SecondsPerDay = 86_400
	// MaxPeriodSeconds bounds every period in a pool's terms.
	MaxPeriodSeconds = 366 * SecondsPerDay
	// MaxRateBps bounds the yearly rates.
	MaxRateBps = 10 * BasisPoints
	// MaxPriceScale bounds the decimals of a reference price.
	MaxPriceScale = 36
)

var (
	// MaxAmount bounds an amount of coins, as in x/collateral.
	MaxAmount = power(128)
	// MaxShares bounds the shares of a pool. A pool that lost nearly all its
	// assets reaches it when someone deposits again.
	MaxShares = power(160)
)

func power(bits uint) sdkmath.Int {
	return sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), bits))
}

// CustodyAddress owns the pools' vaults in x/collateral. No key can sign for
// it, and coins only pass through it.
func CustodyAddress() sdk.AccAddress { return address.Module(ModuleName, []byte("custody")) }

var (
	ParamsKey       = collections.NewPrefix(1)
	PoolsKey        = collections.NewPrefix(2)
	SharesKey       = collections.NewPrefix(3)
	RequestsKey     = collections.NewPrefix(4)
	QueueKey        = collections.NewPrefix(5)
	OpenByOwnerKey  = collections.NewPrefix(6)
	WaitingPoolsKey = collections.NewPrefix(7)
	NextPoolKey     = collections.NewPrefix(8)
	LinesKey        = collections.NewPrefix(9)
	IssuersKey      = collections.NewPrefix(10)
	MintersKey      = collections.NewPrefix(11)
	OperationsKey   = collections.NewPrefix(12)
)

// Event types and attributes.
const (
	EventPoolCreated      = "PoolCreated"
	EventDepositRequested = "DepositRequested"
	EventExitRequested    = "ExitRequested"
	EventRequestSettled   = "RequestSettled"
	EventRequestClosed    = "RequestClosed"
	EventClaimPaid        = "ClaimPaid"
	EventPaymentDeferred  = "PaymentDeferred"
	EventRedeemedInKind   = "RedeemedInKind"
	EventLineSet          = "LineSet"
	EventDrawn            = "Drawn"
	EventRepaid           = "Repaid"
	EventLossRecognized   = "LossRecognized"
	EventReserveFunded    = "ReserveFunded"
	EventReserveDrawn     = "ReserveDrawn"
	EventTraded           = "Traded"
	EventDepositsClosed   = "DepositsClosed"
	EventIssuerCreated    = "IssuerCreated"
	EventMinterSet        = "MinterSet"
	EventMinted           = "Minted"
	EventBurned           = "Burned"

	AttributeModuleVersion = "module_version"
	AttributeObjectID      = "object_id"
	AttributeOperationID   = "operation_id"
	AttributeRequest       = "request"
	AttributeKind          = "kind"
	AttributeOwner         = "owner"
	AttributeManager       = "manager"
	AttributeAccount       = "account"
	AttributeShares        = "shares"
	AttributeAmount        = "amount"
	AttributeReceived      = "received"
	AttributeDue           = "due_unix_time"
	AttributeState         = "state"
	AttributeRemaining     = "remaining"
	AttributeReason        = "reason"
)
