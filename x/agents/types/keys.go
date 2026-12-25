// Package types holds the agents module's state, messages and limits.
package types

import "cosmossdk.io/collections"

const (
	// ModuleName names the module and its store.
	ModuleName = "agents"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"
)

var (
	ParamsKey         = collections.NewPrefix(1)
	AdministratorsKey = collections.NewPrefix(2)
	MandatesKey       = collections.NewPrefix(3)
	VersionsKey       = collections.NewPrefix(4)
	UsagesKey         = collections.NewPrefix(5)
	DelegationsKey    = collections.NewPrefix(6)
	RemotePaymentsKey = collections.NewPrefix(7)
	ByPrincipalKey    = collections.NewPrefix(8)
	ByDelegateKey     = collections.NewPrefix(9)
)

// Event types and attributes.
const (
	EventAdministratorSet = "AdministratorSet"
	EventMandateGranted   = "MandateGranted"
	EventMandateReduced   = "MandateReduced"
	EventMandateRevoked   = "MandateRevoked"
	// EventMandateReserved is emitted when an intent sets allowance aside.
	EventMandateReserved = "MandateReserved"
	// EventMandateUsed is emitted for every payment.
	EventMandateUsed = "MandateUsed"
	// EventMandateReturned is emitted when allowance comes back.
	EventMandateReturned = "MandateReturned"

	AttributeModuleVersion = "module_version"
	AttributeObjectID      = "object_id"
	AttributeOperationID   = "operation_id"
	AttributePrincipal     = "principal"
	AttributeAdministrator = "administrator"
	AttributeDelegate      = "delegate"
	AttributeSigner        = "signer"
	AttributeVersion       = "version"
	AttributeReason        = "reason"
	AttributeIntent        = "intent_id"
	AttributeVault         = "vault"
	AttributeRecipient     = "recipient"
	AttributeDenom         = "denom"
	AttributeAmount        = "amount"
	AttributeSpent         = "spent"
	AttributeReserved      = "reserved"
)
