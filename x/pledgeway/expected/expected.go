// Package expected holds the interfaces through which one Pledgeway module
// calls another. Every method takes an sdk.Context that may be a cached one,
// writes only through it, and leaves nothing behind when it returns an error.
package expected

import (
	"context"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

// Outbound actions a policy can grant, budget and pause.
const (
	ActionConsume  = "collateral.consume"
	ActionWithdraw = "collateral.withdraw"
	ActionReserve  = "collateral.reserve"
)

// Handler names.
const (
	// HandlerIntentFill is the x/topics handler that fills an intent. Its
	// body is an intents.FillCommand.
	HandlerIntentFill = "intents.fill"
	// HandlerTest is the x/topics handler that only counts.
	HandlerTest = "topics.test"
	// HandlerFund is the intent handler that pays a supplier.
	HandlerFund = "obligations.fund"
	// HandlerGuarantee is the intent handler that pays a guarantee claim.
	HandlerGuarantee = "collateral.guarantee"
	// HandlerDrawResult is the x/topics handler that waits for a draw's
	// result. Its body is a randomness.DeliverDraw.
	HandlerDrawResult = "randomness.result"
)

// Bank is the part of the bank keeper the modules use. The application passes
// its own bank keeper, with its send hooks and restrictions.
type Bank interface {
	SpendableCoin(ctx context.Context, addr sdk.AccAddress, denom string) sdk.Coin
	GetBalance(ctx context.Context, addr sdk.AccAddress, denom string) sdk.Coin
	HasSupply(ctx context.Context, denom string) bool
	BlockedAddr(addr sdk.AccAddress) bool
	IsSendEnabledCoins(ctx context.Context, coins ...sdk.Coin) error
	SendCoins(ctx context.Context, from, to sdk.AccAddress, amt sdk.Coins) error
	SendCoinsFromAccountToModule(ctx context.Context, from sdk.AccAddress, module string, amt sdk.Coins) error
	SendCoinsFromModuleToAccount(ctx context.Context, module string, to sdk.AccAddress, amt sdk.Coins) error
}

// Policy is x/policy.
type Policy interface {
	// NamespaceOwner returns the owner, or pledgeway.ErrNotFound.
	NamespaceOwner(ctx sdk.Context, namespace string) (sdk.AccAddress, error)
	// ClaimScope records the owner of a new object, "namespace/name". The
	// module that creates the object calls it, once, in the same transaction.
	// Only that owner may write the object's first rules, whoever owns the
	// namespace, and an object nobody claimed cannot have rules.
	ClaimScope(ctx sdk.Context, scope string, owner sdk.AccAddress) error
	// Evaluate answers without changing anything.
	Evaluate(ctx sdk.Context, action policy.Action) (policy.Decision, error)
	// Authorize charges the budgets when the action is allowed. A hold is
	// pledgeway.ErrHeld and a denial is pledgeway.ErrDenied, both with the
	// reasons. Neither is Terminal: rules can change while work is queued.
	Authorize(ctx sdk.Context, action policy.Action) (policy.Decision, error)
	// ReserveBudget, CommitBudget and ReleaseBudget split the charge for an
	// effect that finishes later. Each works once for an operation.
	ReserveBudget(ctx sdk.Context, action policy.Action) (policy.Decision, error)
	CommitBudget(ctx sdk.Context, operation string) error
	ReleaseBudget(ctx sdk.Context, operation string) error
}

// Attestation is x/attestation.
type Attestation interface {
	GetIssuer(ctx sdk.Context, id string) (attestation.Issuer, error)
	// Verify reads the record and whether it may be relied on now.
	Verify(ctx sdk.Context, id string) (attestation.Attestation, attestation.Verification, error)
}

// AttestationHooks are told, in the same transaction, when a record stops
// being reliable. They must not fail for a record they do not use.
type AttestationHooks interface {
	AttestationInvalidated(ctx sdk.Context, record attestation.Attestation, reason string) error
}

// Collateral is x/collateral, for the code that performs a settlement.
type Collateral interface {
	GetVault(ctx sdk.Context, id string) (collateral.Vault, error)
	GetReservation(ctx sdk.Context, id string) (collateral.Reservation, error)
	// Consume pays the reservation's beneficiary from the reservation. It
	// checks the handler, vault, amount, expiry and policy, then sends the
	// funds and lowers both ledgers. operation is unique for the
	// reservation: the same request again returns the first receipt.
	Consume(ctx sdk.Context, req ConsumeRequest) (collateral.ConsumeReceipt, error)
}

// ConsumeRequest asks for one payment out of a reservation.
type ConsumeRequest struct {
	Handler     string
	Reservation string
	Operation   string
	Vault       string
	Beneficiary string
	Denom       string
	Amount      sdkmath.Int
	// Principal is whose authority pays. Signer is the account that sent the
	// transaction, such as a queue executor.
	Principal string
	Signer    string
}

// ReleaseGuard lets the module a reservation is for refuse its release.
type ReleaseGuard interface {
	// CanRelease returns an error while a valid claim is pending. It is asked
	// only about reservations for its own handler.
	CanRelease(ctx sdk.Context, reservation collateral.Reservation) error
}

// IntentHandler judges and performs fills of the types that name it.
type IntentHandler interface {
	// Open checks the payload before the intent is accepted.
	Open(ctx sdk.Context, intent intents.Intent) error
	// Fill performs the outcome and returns what it did. x/intents has
	// already checked the signature, state, deadline, executor and quantity,
	// and discards every write when Fill fails.
	Fill(ctx sdk.Context, intent intents.Intent, req FillRequest) ([]pledgeway.EffectRef, error)
	// Closed is called once when nothing more of the intent can be filled:
	// filled, cancelled or expired. Its error stops the transaction.
	Closed(ctx sdk.Context, intent intents.Intent) error
}

// FillRequest is one attempted fill.
type FillRequest struct {
	FillID   string
	Executor string
	Quantity sdkmath.Int
}

// CommandHandler runs x/topics commands. x/topics calls it in a cached
// context and keeps the writes only when it succeeds.
type CommandHandler interface {
	// Validate checks a body before it is queued.
	Validate(ctx sdk.Context, version uint32, body []byte) error
	// Handle performs the command for the executor.
	Handle(ctx sdk.Context, req CommandRequest) ([]pledgeway.EffectRef, error)
}

// CommandRequest is one execution of a queued command.
type CommandRequest struct {
	Topic     string
	CommandID string
	Publisher string
	Executor  string
	Version   uint32
	Body      []byte
}
