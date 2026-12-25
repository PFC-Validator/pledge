// Package types holds the collateral module's state, messages and limits.
package types

import (
	"math/big"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
)

const (
	// ModuleName names the module, its store and its escrow account.
	ModuleName = "collateral"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"

	// GuaranteeHandler is the handler of guarantee reservations.
	GuaranteeHandler = "collateral.guarantee"
	// EffectPayment is the kind of effect a consumption leaves.
	EffectPayment = "payment"

	// MaxOperationLength bounds the operation of a consumption. It has room
	// for an intent ID and a fill ID.
	MaxOperationLength = 160
	// MaxReasonLength bounds the reason for closing a claim.
	MaxReasonLength = 256
)

// MaxAmount bounds one amount, so that sums cannot overflow.
var MaxAmount = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 128))

var (
	ParamsKey            = collections.NewPrefix(1)
	VaultsKey            = collections.NewPrefix(2)
	LedgersKey           = collections.NewPrefix(3)
	ReservationsKey      = collections.NewPrefix(4)
	VaultReservationsKey = collections.NewPrefix(5)
	ClaimsKey            = collections.NewPrefix(6)
	OpenClaimsKey        = collections.NewPrefix(7)
	ReceiptsKey          = collections.NewPrefix(8)
	OperationsKey        = collections.NewPrefix(9)
	EscrowTotalsKey      = collections.NewPrefix(10)
	HoldsKey             = collections.NewPrefix(11)
)

// Event types and attributes.
const (
	EventVaultCreated        = "VaultCreated"
	EventDepositCredited     = "DepositCredited"
	EventAvailableWithdrawn  = "AvailableWithdrawn"
	EventFundsReserved       = "FundsReserved"
	EventReservationConsumed = "ReservationConsumed"
	EventReservationReleased = "ReservationReleased"
	EventReservationReplaced = "ReservationReplaced"
	EventClaimOpened         = "ClaimOpened"
	EventClaimClosed         = "ClaimClosed"

	AttributeModuleVersion = "module_version"
	AttributeObjectID      = "object_id"
	AttributeOperationID   = "operation_id"
	AttributeOwner         = "owner"
	AttributeVault         = "vault"
	AttributeDenom         = "denom"
	AttributeAmount        = "amount"
	AttributeRemaining     = "remaining"
	AttributeDepositor     = "depositor"
	AttributeRecipient     = "recipient"
	AttributeBeneficiary   = "beneficiary"
	AttributePrincipal     = "principal"
	AttributeHandler       = "handler"
	AttributePurpose       = "purpose"
	AttributeState         = "state"
	AttributeReplacedBy    = "replaced_by"
	AttributeClaimID       = "claim_id"
)
