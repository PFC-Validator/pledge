// Package types holds the routes module's state, messages and limits.
package types

import (
	"math/big"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/address"
)

const (
	// ModuleName names the module and its store. It has no module account.
	ModuleName = "routes"
	StoreKey   = ModuleName
	// ModuleVersion is written to every event.
	ModuleVersion = "1"

	// ActionSend and ActionRecover are the outbound actions a policy or a risk
	// scope of a route can grant, budget and pause.
	ActionSend    = "routes.send"
	ActionRecover = "routes.recover"
	// HandlerDispatch is the x/topics handler that sends a request's packet.
	// Its body is a DispatchCommand.
	HandlerDispatch = "routes.dispatch"
	// EvidenceRule names, for x/operationalrisk, how an outcome is proved.
	EvidenceRule = "ibc.packet"
	// SignalShortfall starts the name of the signals reported to
	// x/operationalrisk. The position of the denom in the account follows.
	SignalShortfall = "shortfall-"

	// EffectSend, EffectDelivery and EffectRecovery are the kinds of effect.
	EffectSend     = "send"
	EffectDelivery = "delivery"
	EffectRecovery = "recovery"

	// The outcomes of a packet, as they appear in evidence IDs.
	OutcomeSent    = "sent"
	OutcomeSuccess = "ack"
	OutcomeError   = "error"
	OutcomeTimeout = "timeout"

	// SimulatedAdapter is the only CCTP adapter there is.
	SimulatedAdapter = "simulated"

	// MaxTextLength bounds a note, a reference and a source transaction.
	MaxTextLength = 256
	// MaxTraceLength bounds an ICS-20 path.
	MaxTraceLength = 512
	// MaxAddressLength bounds a beneficiary's address.
	MaxAddressLength = 128
	// WordLength is the length of a CCTP token, address or nonce.
	WordLength = 32

	// MinTimeoutSeconds and MaxTimeoutSeconds bound a packet's timeout.
	MinTimeoutSeconds = 60
	MaxTimeoutSeconds = 30 * 24 * 60 * 60
)

// MaxAmount bounds one amount, so that sums cannot overflow.
var MaxAmount = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 128))

var (
	ParamsKey         = collections.NewPrefix(1)
	AccountsKey       = collections.NewPrefix(2)
	LedgersKey        = collections.NewPrefix(3)
	MovementsKey      = collections.NewPrefix(4)
	SamplesKey        = collections.NewPrefix(5)
	IncidentsKey      = collections.NewPrefix(6)
	NextIncidentKey   = collections.NewPrefix(7)
	RoutesKey         = collections.NewPrefix(8)
	VersionsKey       = collections.NewPrefix(9)
	AccountRoutesKey  = collections.NewPrefix(10)
	RequestsKey       = collections.NewPrefix(11)
	RouteRequestsKey  = collections.NewPrefix(12)
	LegsKey           = collections.NewPrefix(13)
	PacketsKey        = collections.NewPrefix(14)
	ReceiptsKey       = collections.NewPrefix(15)
	EvidenceKey       = collections.NewPrefix(16)
	SimulatedMintsKey = collections.NewPrefix(17)
	OperationsKey     = collections.NewPrefix(18)
	CheckedKey        = collections.NewPrefix(19)
	RiskOpenKey       = collections.NewPrefix(20)
	UnconfirmedKey    = collections.NewPrefix(21)
	CommitmentsKey    = collections.NewPrefix(22)
)

// AccountAddress is the keyless address of an intermediate account.
func AccountAddress(id string) sdk.AccAddress {
	return address.Module(ModuleName, []byte("account/"+id))
}

// SimulatedSupply is the keyless address that simulated mints are paid from.
func SimulatedSupply() sdk.AccAddress {
	return address.Module(ModuleName, []byte("simulated-cctp-supply"))
}

// Event types and attributes.
const (
	EventAccountCreated    = "AccountCreated"
	EventRouteVersionSet   = "RouteVersionSet"
	EventRouteActivated    = "RouteActivated"
	EventRequestOpened     = "RequestOpened"
	EventLegSubmitted      = "LegSubmitted"
	EventLegConfirmed      = "LegConfirmed"
	EventRefundConfirmed   = "RefundConfirmed"
	EventRefundMissing     = "RefundMissing"
	EventRouteReconciled   = "RouteReconciled"
	EventChangeReturned    = "ChangeReturned"
	EventSpendingPaused    = "SpendingPaused"
	EventSpendingResumed   = "SpendingResumed"
	EventMintBooked        = "MintBooked"
	EventCorrected         = "MovementCorrected"
	EventSimulatedMint     = "SimulatedMint"
	EventSettlementSkipped = "SettlementSkipped"

	AttributeModuleVersion = "module_version"
	AttributeObjectID      = "object_id"
	AttributeOperationID   = "operation_id"
	AttributeOwner         = "owner"
	AttributeVersion       = "version"
	AttributeRoute         = "route"
	AttributeApplicant     = "applicant"
	AttributeLeg           = "leg"
	AttributeState         = "state"
	AttributeDenom         = "denom"
	AttributeAmount        = "amount"
	AttributeRecipient     = "recipient"
	AttributeEvidence      = "evidence"
	AttributeSimulated     = "simulated"
	AttributeChannel       = "channel"
	AttributeSequence      = "sequence"
	AttributeOutcome       = "outcome"
	AttributeIncident      = "incident"
	AttributeReason        = "reason"
)
