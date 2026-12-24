// Package types holds the attestation module's state, messages and limits.
package types

import "cosmossdk.io/collections"

const (
	// ModuleName names the module and its store.
	ModuleName = "attestation"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"

	// MaxClockSkewSeconds is how far ahead of consensus time a statement may
	// be dated. Consensus time trails real time by about a block, so a
	// statement relayed the moment it is signed needs a little room.
	MaxClockSkewSeconds = 60
	// MaxReasonLength bounds the text of a revocation, in bytes.
	MaxReasonLength = 256

	// SignatureGas is charged for checking one signature.
	SignatureGas = 1_000
	// HookGasLimit bounds what consumers may spend on one record. More than
	// that counts as a failed hook, so it cannot stop a revocation.
	HookGasLimit = 2_000_000

	// A key report tells consumers about its newest records at once, within
	// these limits. Each later block carries on within the block limits.
	SweepTxRecords    = 20
	SweepTxGas        = 3_000_000
	SweepBlockRecords = 100
	SweepBlockGas     = 20_000_000
)

var (
	ParamsKey       = collections.NewPrefix(1)
	IssuersKey      = collections.NewPrefix(2)
	KeysKey         = collections.NewPrefix(3)
	PublicKeysKey   = collections.NewPrefix(4)
	AttestationsKey = collections.NewPrefix(5)
	SourcesKey      = collections.NewPrefix(6)
	SubjectsKey     = collections.NewPrefix(7)
	SignedKey       = collections.NewPrefix(8)
	KeySweepsKey    = collections.NewPrefix(9)
	ExpiriesKey     = collections.NewPrefix(10)
	ExpiryMarksKey  = collections.NewPrefix(11)
)

// Reasons in a Verification. Revoked, corrected and key_compromised are also
// given to the hooks and to EvidenceRevoked events.
const (
	ReasonNotYetAccepted = "not_yet_accepted"
	ReasonRevoked        = "revoked"
	ReasonCorrected      = "corrected"
	ReasonKeyCompromised = "key_compromised"
	ReasonExpired        = "expired"
)

// Event types and attributes.
const (
	EventIssuerChanged    = "IssuerChanged"
	EventEvidenceAccepted = "EvidenceAccepted"
	EventEvidenceRevoked  = "EvidenceRevoked"
	// EventHookFailed says that a record stopped being reliable but a
	// consumer failed to act on it. The operator has to follow it up.
	EventHookFailed = "EvidenceHookFailed"

	AttributeModuleVersion     = "module_version"
	AttributeObjectID          = "object_id"
	AttributeChange            = "change"
	AttributeKeyID             = "key_id"
	AttributeRetiredKeyID      = "retired_key_id"
	AttributeCompromisedHeight = "compromised_height"
	AttributeIssuer            = "issuer"
	AttributeAudience          = "audience"
	AttributeSchema            = "schema"
	AttributeSubject           = "subject"
	AttributeSourceRecordID    = "source_record_id"
	AttributeCorrects          = "corrects"
	AttributeReason            = "reason"
	AttributeDetail            = "detail"
	AttributeError             = "error"

	ChangeRegistered  = "registered"
	ChangeKeyRotated  = "key_rotated"
	ChangeKeyReported = "key_reported"
)
