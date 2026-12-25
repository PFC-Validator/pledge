package types

import (
	"bytes"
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

// ValidateQuantity checks that q is positive and at most MaxQuantity.
func ValidateQuantity(q sdkmath.Int) error {
	if q.IsNil() || !q.IsPositive() || q.GT(MaxQuantity) {
		return invalid("quantity must be between 1 and 2^128")
	}
	return nil
}

// ValidateIntentID checks for 64 lower-case hex digits.
func ValidateIntentID(id string) error {
	if len(id) != 64 {
		return invalid("intent ID must be 64 lower-case hex digits")
	}
	for _, c := range []byte(id) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return invalid("intent ID must be 64 lower-case hex digits")
		}
	}
	return nil
}

// Validate checks the terms that need no state, within the limits of p.
func (t IntentType) Validate(p Params) error {
	if _, _, err := pledgeway.ParseRef(t.Name, p.MaxIdLength); err != nil {
		return err
	}
	if t.Version == 0 {
		return invalid("type version must be positive")
	}
	if len(t.Schema) > int(p.MaxSchemaBytes) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "schema has %d bytes, the limit is %d", len(t.Schema), p.MaxSchemaBytes)
	}
	// Genesis is JSON, which would replace invalid UTF-8 and break the hash.
	if t.Schema == "" || !utf8.ValidString(t.Schema) {
		return invalid("schema must be UTF-8 text")
	}
	if !bytes.Equal(t.SchemaHash, pledgeway.Hash([]byte(t.Schema))) {
		return invalid("schema hash of %s version %d does not match its schema", t.Name, t.Version)
	}
	if t.Handler == "" {
		return invalid("handler is required")
	}
	if t.FillRule != FillRule_FILL_RULE_EXACT && t.FillRule != FillRule_FILL_RULE_PARTIAL {
		return invalid("fill rule must be exact or partial")
	}
	_, err := pledgeway.Address("publisher", t.Publisher)
	return err
}

// Validate checks the terms that need no state, within the limits of p.
func (d IntentDoc) Validate(p Params) error {
	if d.ChainId == "" || !utf8.ValidString(d.ChainId) {
		return invalid("chain ID is required")
	}
	if _, _, err := pledgeway.ParseRef(d.Type, p.MaxIdLength); err != nil {
		return err
	}
	if _, err := pledgeway.Address("principal", d.Principal); err != nil {
		return err
	}
	if err := pledgeway.ValidateID(d.Nonce, p.MaxIdLength); err != nil {
		return errorsmod.Wrap(err, "nonce")
	}
	if err := d.Deadline.Validate(); err != nil {
		return err
	}
	if !d.Deadline.IsSet() {
		return invalid("a deadline is required")
	}
	if d.NotBeforeUnixTime < 0 {
		return invalid("not_before_unix_time cannot be negative")
	}
	if d.Deadline.UnixTime > 0 && d.NotBeforeUnixTime >= d.Deadline.UnixTime {
		return invalid("not_before_unix_time must be before the deadline")
	}
	if err := sdk.ValidateDenom(d.Denom); err != nil {
		return invalid("%v", err)
	}
	if err := ValidateQuantity(d.Quantity); err != nil {
		return err
	}
	if len(d.Payload) > int(p.MaxPayloadBytes) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "payload has %d bytes, the limit is %d", len(d.Payload), p.MaxPayloadBytes)
	}
	if len(d.Executors) > int(p.MaxListLength) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "%d executors, the limit is %d", len(d.Executors), p.MaxListLength)
	}
	seen := make(map[string]bool, len(d.Executors))
	for _, e := range d.Executors {
		if _, err := pledgeway.Address("executor", e); err != nil {
			return err
		}
		if seen[e] {
			return invalid("executor %s is listed twice", e)
		}
		seen[e] = true
	}
	return nil
}

// SigningBytes returns what the principal signs and the intent ID, which is
// its hash.
func (d IntentDoc) SigningBytes() (signingBytes []byte, id string, err error) {
	b, err := pledgeway.SigningBytes(pledgeway.IntentDomain, &d)
	if err != nil {
		return nil, "", err
	}
	return b, pledgeway.HashHex(b), nil
}

// AllowsExecutor reports whether address may fill the intent.
func (d IntentDoc) AllowsExecutor(address string) bool {
	for _, e := range d.Executors {
		if e == address {
			return true
		}
	}
	return len(d.Executors) == 0
}

// IsOpen reports whether something of the intent can still be filled,
// deadline aside.
func (i Intent) IsOpen() bool {
	return i.State == IntentState_INTENT_STATE_OPEN || i.State == IntentState_INTENT_STATE_PARTIALLY_FILLED
}

// Validate checks the shape of a fill.
func (c FillCommand) Validate() error {
	if err := ValidateIntentID(c.IntentId); err != nil {
		return err
	}
	if err := pledgeway.ValidateID(c.FillId, Ceilings().MaxIdLength); err != nil {
		return errorsmod.Wrap(err, "fill ID")
	}
	return ValidateQuantity(c.Quantity)
}
