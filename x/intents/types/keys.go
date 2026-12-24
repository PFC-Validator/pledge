// Package types holds the intents module's state, messages and limits.
package types

import (
	"math/big"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
)

const (
	// ModuleName names the module and its store.
	ModuleName = "intents"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"
)

var (
	ParamsKey  = collections.NewPrefix(1)
	TypesKey   = collections.NewPrefix(2)
	IntentsKey = collections.NewPrefix(3)
	FillsKey   = collections.NewPrefix(4)
	NoncesKey  = collections.NewPrefix(5)
)

// MaxQuantity bounds an intent, so that sums cannot overflow.
var MaxQuantity = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 128))

// Event types and attributes.
const (
	EventTypeRegistered = "IntentTypeRegistered"
	EventTypeDeprecated = "IntentTypeDeprecated"
	EventOpened         = "IntentOpened"
	EventFilled         = "IntentFilled"
	EventClosed         = "IntentClosed"

	AttributeModuleVersion = "module_version"
	AttributeObjectID      = "object_id"
	AttributeOperationID   = "operation_id"
	AttributeType          = "type"
	AttributeTypeVersion   = "type_version"
	AttributePrincipal     = "principal"
	AttributeExecutor      = "executor"
	AttributeDenom         = "denom"
	AttributeQuantity      = "quantity"
	AttributeRemaining     = "remaining"
	AttributeState         = "state"
)
