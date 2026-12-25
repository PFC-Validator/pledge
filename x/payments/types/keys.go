// Package types holds the payments module's state, messages and limits.
package types

import (
	"math/big"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
)

const (
	// ModuleName names the module and its store.
	ModuleName = "payments"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"

	// SchemeExact is the only x402 scheme supported.
	SchemeExact = "exact"
	// FillID is the one fill of every settlement.
	FillID = "settle"
	// ResourceHashSize is the length of a resource commitment.
	ResourceHashSize = 32

	// IntentSchema is what a namespace publishes when it registers an intent
	// type for handler "payments.settle", with the exact fill rule.
	IntentSchema = "pledge.payments.v1.SettlePayload"
)

// MaxAmount bounds an amount, as in x/collateral.
var MaxAmount = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 128))

var (
	ParamsKey            = collections.NewPrefix(1)
	OfferKeysKey         = collections.NewPrefix(2)
	PaymentsKey          = collections.NewPrefix(3)
	AuthorizationsKey    = collections.NewPrefix(4)
	RefundedKey          = collections.NewPrefix(5)
	OpenKey              = collections.NewPrefix(6)
	OpenByChargeKey      = collections.NewPrefix(7)
	OpenByReservationKey = collections.NewPrefix(8)
)

// ChargeKeyCodec encodes a payee and a charge ID.
var ChargeKeyCodec = collections.PairKeyCodec(collections.StringKey, collections.StringKey)

// PaymentStoreKey is where the store keeps a payment, for a proof of it.
func PaymentStoreKey(payee, chargeID string) ([]byte, error) {
	return collections.EncodeKeyWithPrefix(PaymentsKey, ChargeKeyCodec, collections.Join(payee, chargeID))
}

// Event types and attributes.
const (
	EventAuthorized  = "PaymentAuthorized"
	EventSettled     = "PaymentSettled"
	EventOfferKeySet = "OfferKeySet"

	AttributeModuleVersion = "module_version"
	AttributeObjectID      = "object_id"
	AttributeOperationID   = "operation_id"
	AttributePayer         = "payer"
	AttributePayee         = "payee"
	AttributeCharge        = "charge_id"
	AttributeDenom         = "denom"
	AttributeAmount        = "amount"
	AttributeResource      = "resource_hash"
	AttributeRefundOf      = "refund_of"
	AttributeEffect        = "effect_id"
	AttributePublicKey     = "public_key"
)
