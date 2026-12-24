package types

import (
	"bytes"

	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

// Validate checks the terms that need no state.
func (c Charge) Validate(p Params) error {
	if c.ChainId == "" {
		return invalid("a charge names its chain")
	}
	if _, err := pledgeway.Address("payee", c.Payee); err != nil {
		return err
	}
	if err := pledgeway.ValidateID(c.Id, p.MaxIdLength); err != nil {
		return errorsmod.Wrap(err, "charge")
	}
	if c.Scheme != SchemeExact {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "scheme %.80q is not supported", c.Scheme)
	}
	if err := sdk.ValidateDenom(c.Denom); err != nil {
		return invalid("%v", err)
	}
	if c.Amount.IsNil() || !c.Amount.IsPositive() || c.Amount.GT(MaxAmount) {
		return invalid("an amount must be positive and at most 2^128")
	}
	if len(c.ResourceHash) != ResourceHashSize {
		return invalid("a resource hash has %d bytes", ResourceHashSize)
	}
	if err := c.Expires.Validate(); err != nil {
		return err
	}
	if !c.Expires.IsSet() {
		return invalid("charge %s needs a deadline", c.Id)
	}
	if c.RefundOf != "" {
		return errorsmod.Wrap(pledgeway.ValidateID(c.RefundOf, p.MaxIdLength), "refund_of")
	}
	return nil
}

// SameTerms reports whether two charges ask for the same thing. The deadline
// may differ, because a service offers an unpaid charge again.
func (c Charge) SameTerms(o Charge) bool {
	return c.ChainId == o.ChainId && c.Payee == o.Payee && c.Id == o.Id && c.Scheme == o.Scheme && c.Denom == o.Denom &&
		!c.Amount.IsNil() && !o.Amount.IsNil() && c.Amount.Equal(o.Amount) &&
		bytes.Equal(c.ResourceHash, o.ResourceHash) && c.RefundOf == o.RefundOf
}

// SigningBytes returns what the payee signs.
func (c Charge) SigningBytes() ([]byte, error) {
	return pledgeway.SigningBytes(pledgeway.ChargeDomain, &c)
}

// Ref names a charge in events.
func (c Charge) Ref() string { return c.Payee + "/" + c.Id }

// Terms decodes the payload of an intent and checks that the intent
// authorizes exactly the charge in it.
func Terms(doc intents.IntentDoc, p Params) (SettlePayload, error) {
	var s SettlePayload
	if err := pledgeway.DecodeCanonical(doc.Payload, &s); err != nil {
		return s, err
	}
	if err := s.Charge.Validate(p); err != nil {
		return s, err
	}
	for _, f := range []struct {
		name string
		same bool
	}{
		{"chain", s.Charge.ChainId == doc.ChainId},
		{"denom", s.Charge.Denom == doc.Denom},
		{"amount", !doc.Quantity.IsNil() && s.Charge.Amount.Equal(doc.Quantity)},
	} {
		if !f.same {
			return s, invalid("the intent's %s is not that of charge %s", f.name, s.Charge.Id)
		}
	}
	return s, nil
}

// Validate checks the account and the key.
func (k OfferKey) Validate() error {
	if _, err := pledgeway.Address("payee", k.Payee); err != nil {
		return err
	}
	// The first byte is the sign of y in the compressed form.
	if len(k.PublicKey) != secp256k1.PubKeySize || k.PublicKey[0] != 2 && k.PublicKey[0] != 3 {
		return invalid("an offer key is a compressed secp256k1 key of %d bytes", secp256k1.PubKeySize)
	}
	return nil
}
