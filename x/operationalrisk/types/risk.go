package types

import (
	"slices"
	"strings"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// Reason codes. Clients match on them, so they never change.
const (
	// ReasonTripped is a recorded trip that no recovery has cleared.
	ReasonTripped = "risk_tripped"
	// ReasonRecovering is a state that a partial recovery left.
	ReasonRecovering = "risk_recovering"
	// ReasonTrigger is a trigger whose bound is reached and not recorded yet.
	ReasonTrigger        = "risk_trigger"
	ReasonSignalMissing  = "risk_signal_missing"
	ReasonSignalStale    = "risk_signal_stale"
	ReasonSignalConflict = "risk_signal_conflict"
	ReasonCapacity       = "risk_capacity"
	ReasonOperationLimit = "risk_operation_limit"
	// ReasonNotPermitted is an action that is not permitted even when nothing
	// restricts the scope.
	ReasonNotPermitted = "risk_not_permitted"
)

// Subjects tells who owns the objects behind one type of scope.
type Subjects interface {
	// SubjectOwner returns the owner of "namespace/instance", or
	// pledgeway.ErrNotFound.
	SubjectOwner(ctx sdk.Context, ref string) (sdk.AccAddress, error)
}

// Contracts tells what code a contract runs now.
type Contracts interface {
	// ContractCode returns false for an account that is not a contract.
	ContractCode(ctx sdk.Context, address sdk.AccAddress) (string, bool)
}

// Validate checks a request's form.
func (r Request) Validate() error {
	if _, _, err := ParseScope(r.Scope); err != nil {
		return err
	}
	if err := checkName("action", r.Action); err != nil {
		return err
	}
	if err := checkText("operation", r.Operation, MaxOperationLength); err != nil {
		return err
	}
	if len(r.Amounts) > ceilListLength {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "a request has more than %d amounts", ceilListLength)
	}
	for i, a := range r.Amounts {
		if err := checkText("measure", a.Measure, MaxIDLength); err != nil {
			return err
		}
		if !inRange(a.Amount) {
			return invalid("the amount of %s must be zero or more and at most 2^128", a.Measure)
		}
		if slices.ContainsFunc(r.Amounts[:i], func(o Amount) bool { return o.Measure == a.Measure }) {
			return invalid("measure %s is given twice", a.Measure)
		}
	}
	if len(r.Terms) > MaxHashLength {
		return invalid("terms must be at most %d bytes", MaxHashLength)
	}
	return nil
}

// ValidateAsync checks what only a reservation has.
func (r Request) ValidateAsync() error {
	if err := checkText("leg", r.Leg, MaxOperationLength); err != nil {
		return err
	}
	return checkName("evidence_rule", r.EvidenceRule)
}

// Digest binds an operation to its terms under the action's canonical name.
// The evidence rule is left out, because it belongs to the handler's version
// and another version may retry.
func (r Request) Digest(chainID, canonical string) ([]byte, error) {
	r.Action, r.EvidenceRule = canonical, ""
	r.Amounts = slices.SortedFunc(slices.Values(r.Amounts), func(a, b Amount) int { return strings.Compare(a.Measure, b.Measure) })
	return digest(pledgeway.RiskRequestDomain, &RequestBinding{ChainId: chainID, Request: r})
}

// Digest identifies an observation within its stream.
func (o Observation) Digest(chainID, scope string, stream uint64) ([]byte, error) {
	return digest(pledgeway.RiskObservationDomain, &ObservationBinding{ChainId: chainID, Scope: scope, Stream: stream, Observation: o})
}

// Commitment identifies an exact change of a scope's rules.
func (v ScopeVersion) Commitment(chainID string) ([]byte, error) {
	return digest(pledgeway.RiskVersionDomain, &VersionBinding{ChainId: chainID, BaseVersion: v.Version - 1, Next: v})
}

func digest(domain string, m pledgeway.Marshaler) ([]byte, error) {
	b, err := pledgeway.SigningBytes(domain, m)
	if err != nil {
		return nil, err
	}
	return pledgeway.Hash(b), nil
}

// Validate checks a settlement's form. release tells which of the two it is.
func (s Settlement) Validate(release bool) error {
	if _, _, err := ParseScope(s.Scope); err != nil {
		return err
	}
	if err := checkName("action", s.Action); err != nil {
		return err
	}
	if err := checkText("operation", s.Operation, MaxOperationLength); err != nil {
		return err
	}
	if err := checkHash("evidence", s.Evidence); err != nil {
		return err
	}
	known := s.Cause >= ReleaseCause_RELEASE_CAUSE_CANCELLED && s.Cause <= ReleaseCause_RELEASE_CAUSE_REFUNDED
	if release && !known {
		return invalid("a release needs the cause that was proved: cancelled, failed or refunded")
	}
	if !release && s.Cause != ReleaseCause_RELEASE_CAUSE_UNSPECIFIED {
		return invalid("only a release has a cause")
	}
	return nil
}

// Validate checks an observation's form.
func (o Observation) Validate() error {
	if err := checkName("signal", o.Signal); err != nil {
		return err
	}
	if o.Revision == 0 || o.ObservedUnixTime <= 0 {
		return invalid("an observation needs a revision and the time it was made")
	}
	if o.Value.IsNil() || o.Value.Abs().GT(maxAmount) {
		return invalid("an observed value must be within 2^128")
	}
	return checkHash("commitment", o.Commitment)
}

// CheckCommitment checks a hash that a message names.
func CheckCommitment(hash []byte) error { return checkHash("commitment", hash) }

// Held is the error for the reasons that stand in an action's way. All of them
// can pass, so a queued command stays pending.
func Held(reasons []Reason) error {
	if len(reasons) == 0 {
		return nil
	}
	codes := make([]string, 0, len(reasons))
	for _, r := range reasons {
		code := r.Code
		if r.Subject != "" {
			code += ":" + r.Subject
		}
		if !slices.Contains(codes, code) {
			codes = append(codes, code)
		}
	}
	return pledgeway.WithReasons(errorsmod.Wrap(pledgeway.ErrHeld, strings.Join(codes, ",")), codes...)
}
