// Package types holds the marketapps module's state, messages and limits, and
// the rules that a version puts on its intents.
package types

import (
	"math/big"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
)

const (
	// ModuleName names the module and its store.
	ModuleName = "marketapps"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"

	// ActionOpen and ActionTrade are judged by x/policy in the scope of the
	// app, for a new intent and for each fill. x/operationalrisk judges and
	// counts ActionTrade.
	ActionOpen  = "marketapps.open"
	ActionTrade = "marketapps.trade"

	// BasisPoints is one whole.
	BasisPoints = 10_000
)

// MaxAmount is 2^128, as in x/collateral.
var MaxAmount = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 128))

var (
	ParamsKey      = collections.NewPrefix(1)
	AppsKey        = collections.NewPrefix(2)
	VersionsKey    = collections.NewPrefix(3)
	BindingsKey    = collections.NewPrefix(4)
	OpenIntentsKey = collections.NewPrefix(5)
)

// Event types and attributes.
const (
	EventPublished    = "AppVersionPublished"
	EventRetired      = "AppVersionRetired"
	EventListed       = "AppVersionListingSet"
	EventIntentOpened = "AppIntentOpened"
	EventIntentTraded = "AppIntentTraded"

	AttributeModuleVersion = "module_version"
	AttributeObjectID      = "object_id"
	AttributeOperationID   = "operation_id"
	AttributeVersion       = "version"
	AttributeListed        = "listed"
	AttributeReference     = "reference"
	AttributeIntent        = "intent_id"
	AttributeMarket        = "market"
	AttributeAmount        = "amount"
)

// Reasons for which a version takes no new intents. Clients match on them, so
// they never change.
const (
	ReasonRetired  = "app_version_retired"
	ReasonUnlisted = "app_not_listed"
	ReasonCode     = "app_code_changed"
)
