package types

import (
	"slices"
	"strings"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// Reason codes of a decision. Clients match on them, so they never change.
const (
	// These hold an action.
	ReasonPaused              = "paused"
	ReasonFeedStale           = "feed_stale"
	ReasonFeedReview          = "feed_review"
	ReasonBeneficiaryCooldown = "beneficiary_cooldown"
	ReasonBudgetExhausted     = "budget_exhausted"
	// These deny it.
	ReasonSourceFrozen         = "source_frozen"
	ReasonDestinationBlocked   = "destination_blocked"
	ReasonFeedBlocked          = "feed_blocked"
	ReasonBeneficiaryNotListed = "beneficiary_not_listed"
	ReasonMissingGrant         = "missing_grant"
)

// Add records a reason once. A denial outranks a hold.
func (d *Decision) Add(outcome Outcome, reason string) {
	d.Outcome = max(d.Outcome, outcome)
	if !slices.Contains(d.Reasons, reason) {
		d.Reasons = append(d.Reasons, reason)
	}
}

// Err is nil for an allowed action, and otherwise the shared error class with
// the reasons.
func (d Decision) Err() error {
	switch d.Outcome {
	case Outcome_OUTCOME_ALLOW:
		return nil
	case Outcome_OUTCOME_HOLD:
		return pledgeway.WithReasons(errorsmod.Wrap(pledgeway.ErrHeld, strings.Join(d.Reasons, ",")), d.Reasons...)
	default:
		return pledgeway.WithReasons(errorsmod.Wrap(pledgeway.ErrDenied, strings.Join(d.Reasons, ",")), d.Reasons...)
	}
}

// Validate checks an action a keeper asks about. The operation may be empty
// in a question, but not in a charge.
func (a Action) Validate() error {
	if err := ValidateScope(a.Scope); err != nil {
		return err
	}
	if err := ValidateActionName(a.Action); err != nil {
		return err
	}
	for _, f := range []struct{ name, address string }{{"principal", a.Principal}, {"signer", a.Signer}, {"recipient", a.Recipient}} {
		if _, err := pledgeway.Address(f.name, f.address); err != nil {
			return err
		}
	}
	if err := validateAsset(a.Denom, a.Amount); err != nil {
		return err
	}
	if a.Operation != "" {
		return ValidateOperation(a.Operation)
	}
	return nil
}

// Digest binds an operation to its terms. The signer is left out, because
// another executor may retry the same operation.
func (a Action) Digest() ([]byte, error) {
	a.Signer = ""
	b, err := pledgeway.SigningBytes("pledge.policy.v1.Action", &a)
	if err != nil {
		return nil, err
	}
	return pledgeway.Hash(b), nil
}

// ValidateOperation checks an operation ID made by a calling keeper. Such an
// ID joins several names, so it is longer than one name and may hold slashes.
func ValidateOperation(id string) error {
	if id == "" || len(id) > MaxOperationLength {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "operation must be 1 to %d characters", MaxOperationLength)
	}
	for _, c := range []byte(id) {
		if c <= ' ' || c > '~' {
			return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "operation must be printable ASCII without spaces")
		}
	}
	return nil
}

func validateAsset(denom string, amount sdkmath.Int) error {
	if err := validateDenom(denom); err != nil {
		return err
	}
	if !inRange(amount) || !amount.IsPositive() {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "amount must be positive and at most 2^128")
	}
	return nil
}

// inRange accepts zero and leaves room for a refill over any number of blocks.
func inRange(i sdkmath.Int) bool {
	return !i.IsNil() && !i.IsNegative() && i.LTE(maxAmount)
}
