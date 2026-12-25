package types

import (
	"slices"
	"unicode/utf8"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

// ValidateAmount checks that an amount is positive and within bounds.
func ValidateAmount(amount sdkmath.Int) error {
	if amount.IsNil() || !amount.IsPositive() || amount.GT(MaxAmount) {
		return invalid("an amount must be positive and at most 2^128")
	}
	return nil
}

// ValidateCoin checks the denom and the amount.
func ValidateCoin(coin sdk.Coin) error {
	if err := sdk.ValidateDenom(coin.Denom); err != nil {
		return invalid("%v", err)
	}
	return ValidateAmount(coin.Amount)
}

// ValidateReason checks the reason for closing a claim.
func ValidateReason(reason string) error {
	if len(reason) > MaxReasonLength {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "a reason has at most %d bytes", MaxReasonLength)
	}
	if !utf8.ValidString(reason) {
		return invalid("a reason must be UTF-8")
	}
	return nil
}

// validateList checks the length and each entry, and refuses repetitions.
func validateList(field string, list []string, limits Params, check func(string) error) error {
	if len(list) > int(limits.MaxListLength) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "%s has at most %d entries", field, limits.MaxListLength)
	}
	for i, s := range list {
		if err := check(s); err != nil {
			return errorsmod.Wrap(err, field)
		}
		if slices.Contains(list[:i], s) {
			return invalid("%s lists %s twice", field, s)
		}
	}
	return nil
}

// Validate checks a vault's terms against the limits.
func (v Vault) Validate(limits Params) error {
	if _, err := pledgeway.Address("owner", v.Owner); err != nil {
		return err
	}
	if _, _, err := pledgeway.ParseRef(v.Id, limits.MaxIdLength); err != nil {
		return err
	}
	switch v.Backend {
	case Backend_BACKEND_ESCROW:
	case Backend_BACKEND_HOLD:
		for _, denom := range v.Denoms {
			if !slices.Contains(limits.HoldDenoms, denom) {
				return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the hold backend is not enabled for %.80q", denom)
			}
		}
		if len(v.Funders) > 0 {
			return invalid("vault %s holds funds in its owner's account, so nobody else can fund it", v.Id)
		}
	default:
		return invalid("vault %s has no known backend", v.Id)
	}
	if len(v.Denoms) == 0 {
		return invalid("vault %s permits no denom", v.Id)
	}
	if err := validateList("denoms", v.Denoms, limits, sdk.ValidateDenom); err != nil {
		return err
	}
	if err := validateList("handlers", v.Handlers, limits, func(s string) error {
		return pledgeway.ValidateID(s, limits.MaxIdLength)
	}); err != nil {
		return err
	}
	return validateList("funders", v.Funders, limits, func(s string) error {
		_, err := pledgeway.Address("funder", s)
		return err
	})
}

// SameTerms reports whether two vaults were created with the same terms.
func (v Vault) SameTerms(o Vault) bool {
	return v.Id == o.Id && v.Owner == o.Owner && v.Backend == o.Backend &&
		slices.Equal(v.Funders, o.Funders) && slices.Equal(v.Handlers, o.Handlers) && slices.Equal(v.Denoms, o.Denoms)
}

// Validate checks a reservation's terms against the limits and its vault.
func (r Reservation) Validate(limits Params, vault Vault) error {
	namespace, _, err := pledgeway.ParseRef(r.Id, limits.MaxIdLength)
	if err != nil {
		return err
	}
	if namespace != pledgeway.Namespace(vault.Id) {
		return invalid("reservation %s must be in the namespace of vault %s", r.Id, vault.Id)
	}
	if err := ValidateCoin(sdk.Coin{Denom: r.Denom, Amount: r.Amount}); err != nil {
		return err
	}
	if _, err := pledgeway.Address("beneficiary", r.Beneficiary); err != nil {
		return err
	}
	// The purpose is an object ID, or one name when it lies outside the
	// modules.
	if _, _, err := pledgeway.ParseRef(r.Purpose, limits.MaxIdLength); err != nil {
		if pledgeway.ValidateID(r.Purpose, limits.MaxIdLength) != nil {
			return errorsmod.Wrap(err, "purpose")
		}
	}
	if err := r.Expires.Validate(); err != nil {
		return err
	}
	if !r.Expires.IsSet() {
		return invalid("reservation %s needs a deadline", r.Id)
	}
	if !slices.Contains(vault.Denoms, r.Denom) {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "vault %s does not permit %s", vault.Id, r.Denom)
	}
	if !slices.Contains(vault.Handlers, r.Handler) {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "vault %s does not permit handler %.80q", vault.Id, r.Handler)
	}
	return nil
}

// SameTerms reports whether two reservations were made with the same terms.
func (r Reservation) SameTerms(o Reservation) bool {
	return r.Id == o.Id && r.Vault == o.Vault && r.Denom == o.Denom && r.Amount.Equal(o.Amount) &&
		r.Beneficiary == o.Beneficiary && r.Purpose == o.Purpose && r.Handler == o.Handler &&
		r.Expires == o.Expires && r.AllowPartial == o.AllowPartial
}

// IsActive reports whether the reservation still sets funds aside.
func (r Reservation) IsActive() bool { return r.State == ReservationState_RESERVATION_STATE_ACTIVE }

// Payable reports whether a claim of this amount could be paid while claims
// for open are already waiting.
func (r Reservation) Payable(amount, open sdkmath.Int) bool {
	return amount.Add(open).LTE(r.Remaining) && (r.AllowPartial || amount.Equal(r.Remaining))
}

// PaymentID names one consumption across every reservation.
func PaymentID(reservation, operation string) string { return reservation + "/" + operation }

// ZeroLedger is the ledger of an asset the vault never held.
func ZeroLedger(vault, denom string) Ledger {
	return Ledger{Vault: vault, Denom: denom, Credited: sdkmath.ZeroInt(), Reserved: sdkmath.ZeroInt()}
}

// Available is what the ledger has beyond its reservations.
func (l Ledger) Available() sdkmath.Int { return l.Credited.Sub(l.Reserved) }
