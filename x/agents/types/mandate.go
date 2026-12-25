package types

import (
	"bytes"
	"slices"
	"unicode/utf8"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

// refuse marks a refusal that lasts: a mandate's scope never grows.
func refuse(format string, args ...any) error {
	return pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrUnauthorized, format, args...))
}

// SigningBytes returns the canonical encoding of the terms and the mandate
// ID, which is its hash.
func (t MandateTerms) SigningBytes() (signingBytes []byte, id string, err error) {
	b, err := pledgeway.SigningBytes(pledgeway.MandateDomain, &t)
	if err != nil {
		return nil, "", err
	}
	return b, pledgeway.HashHex(b), nil
}

// SigningBytes returns what the delegate signs.
func (d DelegatedIntent) SigningBytes() ([]byte, error) {
	return pledgeway.SigningBytes(pledgeway.DelegationDomain, &d)
}

// NoncePrefix starts the nonce of every intent signed under a mandate.
func NoncePrefix(mandateID string) string { return "m-" + mandateID[:min(16, len(mandateID))] + "." }

// Validate checks the terms that need no state, within the limits of p.
func (t MandateTerms) Validate(p Params) error {
	if t.ChainId == "" || !utf8.ValidString(t.ChainId) {
		return invalid("chain ID is required")
	}
	for _, a := range []struct {
		field, address string
		optional       bool
	}{
		{"principal", t.Principal, false}, {"delegate", t.Delegate, false},
		{"revoker", t.Revoker, true}, {"fee sponsor", t.FeeSponsor, true},
	} {
		if a.optional && a.address == "" {
			continue
		}
		if _, err := pledgeway.Address(a.field, a.address); err != nil {
			return err
		}
	}
	if t.Principal == t.Delegate {
		return invalid("the delegate must be another account than the principal")
	}
	if err := pledgeway.ValidateID(t.Nonce, p.MaxIdLength); err != nil {
		return errorsmod.Wrap(err, "nonce")
	}
	return t.Scope.Validate(p)
}

// Validate checks a scope within the limits of p.
func (s Scope) Validate(p Params) error {
	for _, l := range []struct {
		name  string
		list  []string
		check func(string) error
	}{
		{"vaults", s.Vaults, checkVaults},
		{"actions", s.Actions, policy.ValidateActionName},
		{"handlers", s.Handlers, func(h string) error { return pledgeway.ValidateID(h, Ceilings().MaxIdLength) }},
		{"beneficiaries", s.Beneficiaries, func(a string) error { _, err := pledgeway.Address("beneficiary", a); return err }},
		{"limits", s.denoms(), func(d string) error { return s.limit(d).validate() }},
	} {
		if len(l.list) == 0 {
			return invalid("%s must have an entry", l.name)
		}
		if len(l.list) > int(p.MaxListLength) {
			return overLimit(l.name, len(l.list), p.MaxListLength)
		}
		seen := make(map[string]bool, len(l.list))
		for _, v := range l.list {
			if seen[v] {
				return invalid("%s has %.80q twice", l.name, v)
			}
			seen[v] = true
			if err := l.check(v); err != nil {
				return err
			}
		}
	}
	if err := s.Expires.Validate(); err != nil {
		return err
	}
	if !s.Expires.IsSet() {
		return invalid("a mandate must expire")
	}
	if s.NotBeforeUnixTime < 0 || s.Expires.UnixTime > 0 && s.NotBeforeUnixTime >= s.Expires.UnixTime {
		return invalid("not_before_unix_time must be before the expiry and not negative")
	}
	return nil
}

// checkVaults refuses "*": a mandate names whose vaults it is for.
func checkVaults(scope string) error {
	if scope == pledgeway.ChainScope {
		return invalid("a mandate cannot cover every namespace")
	}
	return policy.ValidateScope(scope)
}

func (l Limit) validate() error {
	if err := sdk.ValidateDenom(l.Denom); err != nil {
		return invalid("%v", err)
	}
	if err := intents.ValidateQuantity(l.MaxPerOperation); err != nil {
		return errorsmod.Wrap(err, "max_per_operation")
	}
	if err := intents.ValidateQuantity(l.MaxTotal); err != nil {
		return errorsmod.Wrap(err, "max_total")
	}
	if l.MaxPerOperation.GT(l.MaxTotal) {
		return invalid("max_per_operation of %s is above max_total", l.Denom)
	}
	return nil
}

func (s Scope) denoms() []string {
	out := make([]string, len(s.Limits))
	for i, l := range s.Limits {
		out[i] = l.Denom
	}
	return out
}

// limit returns the zero Limit for an asset that is not allowed.
func (s Scope) limit(denom string) Limit {
	for _, l := range s.Limits {
		if l.Denom == denom {
			return l
		}
	}
	return Limit{}
}

// Limit returns the limit of an asset, or a lasting refusal.
func (s Scope) Limit(denom string) (Limit, error) {
	l := s.limit(denom)
	if l.Denom == "" {
		return l, refuse("the mandate does not cover %.128q", denom)
	}
	return l, nil
}

// coversVault reports whether the scope has a vault, by its own name or by
// its namespace's.
func (s Scope) coversVault(vault string) bool {
	return slices.Contains(s.Vaults, vault) || slices.Contains(s.Vaults, pledgeway.Namespace(vault))
}

// Equals compares encodings, since an empty list and none are the same.
func (s Scope) Equals(other Scope) bool {
	a, errA := s.Marshal()
	b, errB := other.Marshal()
	return errA == nil && errB == nil && bytes.Equal(a, b)
}

// NarrowerThan checks that s allows nothing that old does not.
func (s Scope) NarrowerThan(old Scope) error {
	for _, l := range []struct {
		name  string
		list  []string
		holds func(string) bool
	}{
		{"vault", s.Vaults, old.coversVault},
		{"action", s.Actions, func(v string) bool { return slices.Contains(old.Actions, v) }},
		{"handler", s.Handlers, func(v string) bool { return slices.Contains(old.Handlers, v) }},
		{"beneficiary", s.Beneficiaries, func(v string) bool { return slices.Contains(old.Beneficiaries, v) }},
	} {
		for _, v := range l.list {
			if !l.holds(v) {
				return refuse("%s %.150q would widen the mandate", l.name, v)
			}
		}
	}
	for _, l := range s.Limits {
		was := old.limit(l.Denom)
		if was.Denom == "" || l.MaxPerOperation.GT(was.MaxPerOperation) || l.MaxTotal.GT(was.MaxTotal) {
			return refuse("the limit of %s would widen the mandate", l.Denom)
		}
	}
	if s.NotBeforeUnixTime < old.NotBeforeUnixTime || later(s.Expires.Height, old.Expires.Height) || later(s.Expires.UnixTime, old.Expires.UnixTime) {
		return refuse("the period would widen the mandate")
	}
	return nil
}

// later compares two limits of which zero means none.
func later(limit, old int64) bool { return old > 0 && (limit == 0 || limit > old) }

// CheckPayment checks one payment as x/policy is asked about it, which is
// what the paying module is about to do.
func (m Mandate) CheckPayment(a policy.Action) error {
	switch {
	case a.Principal != m.Terms.Principal:
		return refuse("the payment uses the authority of %s", a.Principal)
	case !m.Scope.coversVault(a.Scope):
		return refuse("the mandate does not cover vault %s", a.Scope)
	case !slices.Contains(m.Scope.Actions, a.Action):
		return refuse("the mandate does not cover action %s", a.Action)
	case !slices.Contains(m.Scope.Beneficiaries, a.Recipient):
		return refuse("the mandate does not allow a payment to %s", a.Recipient)
	}
	return m.CheckAmount(a.Denom, a.Amount)
}

// CheckAmount checks one operation against its own limit.
func (m Mandate) CheckAmount(denom string, amount sdkmath.Int) error {
	l, err := m.Scope.Limit(denom)
	if err != nil {
		return err
	}
	if amount.GT(l.MaxPerOperation) {
		return refuse("%s%s is above the %s of one operation", amount, denom, l.MaxPerOperation)
	}
	return nil
}

// Standing is nil while the mandate can be used.
func (m Mandate) Standing(ctx sdk.Context) error {
	switch {
	case m.IsRevoked():
		return refuse("mandate %s was revoked at height %d", m.Id, m.RevokedHeight)
	case m.Terms.ChainId != ctx.ChainID():
		// A chain started from another's exported state gets no authority that
		// was granted on the first.
		return refuse("mandate %s is for chain %s", m.Id, m.Terms.ChainId)
	case m.Scope.Expires.Reached(ctx):
		return pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrExpired, "mandate %s", m.Id))
	case ctx.BlockTime().Unix() < m.Scope.NotBeforeUnixTime:
		return errorsmod.Wrapf(pledgeway.ErrState, "mandate %s starts at %d", m.Id, m.Scope.NotBeforeUnixTime)
	}
	return nil
}

// IsRevoked reports whether the mandate was ended.
func (m Mandate) IsRevoked() bool { return m.RevokedBy != "" }

// CheckReason bounds the reason of a revocation.
func (p Params) CheckReason(reason string) error {
	if len(reason) > int(p.MaxReasonLength) {
		return overLimit("reason", len(reason), p.MaxReasonLength)
	}
	// Genesis is JSON, which would replace invalid UTF-8.
	if !utf8.ValidString(reason) {
		return invalid("reason must be UTF-8 text")
	}
	return nil
}
