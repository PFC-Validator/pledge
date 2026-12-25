package types

import (
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// Normalize gives the optional amounts their zero.
func (c Charge) Normalize() Charge {
	if c.Basis.Amount.IsNil() {
		c.Basis.Amount = sdkmath.ZeroInt()
	}
	if c.Protected.IsNil() {
		c.Protected = sdkmath.ZeroInt()
	}
	if c.Terms != nil && c.Terms.MaxTotal.IsNil() {
		terms := *c.Terms
		terms.MaxTotal = sdkmath.ZeroInt()
		c.Terms = &terms
	}
	return c
}

// Validate checks a charge's form.
func (c Charge) Validate() error {
	if _, ok := FindAction(c.Module, c.Action); !ok {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "module %.40q has no action %.40q", c.Module, c.Action)
	}
	if c.Instance != "" {
		if err := ValidateInstance(c.Instance); err != nil {
			return err
		}
	}
	if err := pledgeway.ValidateID(c.Operation, MaxIDLength); err != nil {
		return err
	}
	if err := pledgeway.ValidateID(c.Fill, MaxIDLength); err != nil {
		return err
	}
	if _, err := pledgeway.Address("payer", c.Payer); err != nil {
		return err
	}
	if c.Basis.Denom != "" || !c.Basis.Amount.IsZero() {
		if err := checkCoin("basis", c.Basis); err != nil {
			return err
		}
	}
	if err := CheckAmount("protected", c.Protected); err != nil {
		return err
	}
	if c.Terms != nil {
		return c.Terms.Validate()
	}
	return nil
}

// Validate checks the form of signed terms.
func (t Terms) Validate() error {
	if err := checkCoin("max_fee", t.MaxFee); err != nil {
		return err
	}
	if err := CheckAmount("max_total", t.MaxTotal); err != nil {
		return err
	}
	if err := t.Expires.Validate(); err != nil {
		return err
	}
	if !t.Expires.IsSet() {
		return invalid("signed fee terms need an expiry")
	}
	return nil
}

// Allow checks the fee of a whole operation against what the payer signed.
func (t Terms) Allow(basis, fee sdk.Coin) error {
	if fee.Denom != t.MaxFee.Denom || fee.Amount.GT(t.MaxFee.Amount) {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "the fee %s%s is over the signed %s%s", fee.Amount, fee.Denom, t.MaxFee.Amount, t.MaxFee.Denom)
	}
	if t.MaxTotal.IsPositive() {
		total := basis.Amount
		if fee.Denom == basis.Denom {
			total = total.Add(fee.Amount)
		}
		if total.GT(t.MaxTotal) {
			return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "the total %s%s is over the signed %s", total, basis.Denom, t.MaxTotal)
		}
	}
	return nil
}

// Digest identifies the request. What is protected is left out, because it
// is a fact about the payer's balance that changes between retries.
func (c Charge) Digest() ([]byte, error) {
	c.Protected = sdkmath.ZeroInt()
	b, err := pledgeway.SigningBytes(pledgeway.FeeChargeDomain, &c)
	if err != nil {
		return nil, err
	}
	return pledgeway.Hash(b), nil
}
