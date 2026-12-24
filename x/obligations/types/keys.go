// Package types holds the obligations module's state, messages and limits,
// and the arithmetic of its waterfall and journal.
package types

import (
	"math/big"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
)

const (
	// ModuleName names the module and its store. It has no account.
	ModuleName = "obligations"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"

	// BasisPoints is the denominator of every bps value.
	BasisPoints = 10_000
	// MaxCurrencyLength and MaxLabelLength bound text in the terms.
	MaxCurrencyLength = 32
	MaxLabelLength    = 64
)

var (
	ParamsKey                 = collections.NewPrefix(1)
	ObligationsKey            = collections.NewPrefix(2)
	TermsKey                  = collections.NewPrefix(3)
	PaidKey                   = collections.NewPrefix(4)
	EntriesKey                = collections.NewPrefix(5)
	SourceUsesKey             = collections.NewPrefix(6)
	TransfersKey              = collections.NewPrefix(7)
	ExceptionsKey             = collections.NewPrefix(8)
	ExceptionsByObligationKey = collections.NewPrefix(9)
	ExceptionsByCauseKey      = collections.NewPrefix(10)
	NextExceptionKey          = collections.NewPrefix(11)
	OperationsKey             = collections.NewPrefix(12)
	OpenFundingsKey           = collections.NewPrefix(13)
)

// MaxAmount bounds every amount, so that sums and shares cannot overflow.
var MaxAmount = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 128))

// Schemas of the attestations the module relies on.
const (
	SchemaBuyerApproval  = "pledge.buyer_approval/1"
	SchemaClearedReceipt = "pledge.cleared_receipt/1"
	SchemaConversion     = "pledge.conversion/1"
)

// Kinds of exception.
const (
	KindApprovalRevoked     = "approval_revoked"
	KindReceiptRevoked      = "receipt_revoked"
	KindReceiptCorrected    = "receipt_corrected"
	KindConversionRevoked   = "conversion_revoked"
	KindConversionCorrected = "conversion_corrected"
	KindDispute             = "dispute"
	KindOverpaid            = "overpaid"
)

// Kinds of adjustment.
const (
	AdjustCreditNote = "credit_note"
	AdjustCharge     = "charge"
	AdjustWriteOff   = "write_off"
)

// Event types and attributes.
const (
	EventOpened              = "ObligationOpened"
	EventApproved            = "ObligationApproved"
	EventApprovalWithdrawn   = "ObligationApprovalWithdrawn"
	EventFunded              = "ObligationFunded"
	EventCancelled           = "ObligationCancelled"
	EventCollectionAllocated = "CollectionAllocated"
	EventCollectionReversed  = "CollectionReversed"
	EventTransferred         = "TransferRecorded"
	EventProceedsRemitted    = "ProceedsRemitted"
	EventExceptionOpened     = "ExceptionOpened"
	EventExceptionResolved   = "ExceptionResolved"
	EventAdjusted            = "ObligationAdjusted"
	EventClosed              = "ObligationClosed"
	EventReopened            = "ObligationReopened"

	AttributeModuleVersion = "module_version"
	AttributeObjectID      = "object_id"
	AttributeOperationID   = "operation_id"
	AttributeAmount        = "amount"
	AttributeUnit          = "unit"
	AttributeRecipient     = "recipient"
	AttributeSource        = "source"
	AttributeTier          = "tier"
	AttributeKind          = "kind"
	AttributeException     = "exception_id"
	AttributeReason        = "reason"
)
