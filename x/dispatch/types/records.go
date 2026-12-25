package types

import (
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"

	errorsmod "cosmossdk.io/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// methodPattern also keeps a method from changing the JSON it is put in.
var methodPattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// ValidateMethod checks a method name.
func ValidateMethod(m string) error {
	if len(m) > MaxMethodLength || !methodPattern.MatchString(m) {
		return invalid("method %.80q must be 1 to %d lower-case letters, digits or '_', starting with a letter", m, MaxMethodLength)
	}
	return nil
}

// CanSend reports whether the binding can be a call's origin.
func (b Binding) CanSend() bool { return b.Handler == "" }

// CanReceive reports whether something can be delivered to the binding.
func (b Binding) CanReceive() bool { return b.Topic != "" }

// Has reports whether the binding lists the method.
func (b Binding) Has(method string) bool { return slices.Contains(b.Methods, method) }

// Settings is the binding without the assigned fields.
func (b Binding) Settings() Binding {
	b.State, b.CodeId, b.AcceptedBy, b.CreatedHeight = 0, 0, "", 0
	return b
}

// Validate checks the terms, which never change.
func (b Binding) Validate(p Params) error {
	if _, _, err := pledgeway.ParseRef(b.Id, p.MaxIdLength); err != nil {
		return err
	}
	if _, err := pledgeway.Address("owner", b.Owner); err != nil {
		return err
	}
	if _, _, err := pledgeway.ParseRef(b.Interface, p.MaxIdLength); err != nil {
		return errorsmod.Wrap(err, "interface")
	}
	if b.Runtime != Runtime_RUNTIME_NATIVE && b.Runtime != Runtime_RUNTIME_WASM {
		return invalid("binding %s names a runtime this chain does not have", b.Id)
	}
	if b.ChainId == "" {
		return invalid("binding %s names no chain", b.Id)
	}
	if b.Handler != "" {
		if b.Runtime != Runtime_RUNTIME_NATIVE || b.Address != "" {
			return invalid("only a native binding has a handler, and then no address")
		}
		if err := pledgeway.ValidateID(b.Handler, p.MaxIdLength); err != nil {
			return errorsmod.Wrap(err, "handler")
		}
	} else if _, err := pledgeway.Address("address", b.Address); err != nil {
		return err
	}
	if len(b.Methods) > int(p.MaxListLength) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "a binding has at most %d methods", p.MaxListLength)
	}
	for i, m := range b.Methods {
		if err := ValidateMethod(m); err != nil {
			return err
		}
		if slices.Contains(b.Methods[:i], m) {
			return invalid("method %s is listed twice", m)
		}
	}
	// The account of a native origin runs nothing, so nothing is delivered.
	if b.Runtime == Runtime_RUNTIME_NATIVE && b.Handler == "" {
		if b.Topic != "" || len(b.Methods) > 0 || b.MaxArgsBytes > 0 || b.MaxResultBytes > 0 || b.MaxGas > 0 {
			return invalid("the binding of an account has no topic, methods or limits")
		}
		return nil
	}
	if _, _, err := pledgeway.ParseRef(b.Topic, p.MaxIdLength); err != nil {
		return errorsmod.Wrap(err, "topic")
	}
	if len(b.Methods) == 0 {
		return invalid("binding %s lists no method", b.Id)
	}
	for _, l := range []struct {
		name       string
		value, max uint64
	}{
		{"max_args_bytes", uint64(b.MaxArgsBytes), uint64(p.MaxArgsBytes)},
		{"max_result_bytes", uint64(b.MaxResultBytes), uint64(p.MaxResultBytes)},
		{"max_gas", b.MaxGas, p.MaxGas},
	} {
		if l.value == 0 || l.value > l.max {
			return errorsmod.Wrapf(pledgeway.ErrLimit, "%s must be between 1 and %d", l.name, l.max)
		}
	}
	return nil
}

// ID is the hash of the terms.
func (t CallTerms) ID() (string, error) {
	b, err := pledgeway.SigningBytes(pledgeway.DispatchCallDomain, &t)
	if err != nil {
		return "", err
	}
	return pledgeway.HashHex(b), nil
}

// Hash commits to the outcome, so that a reply cannot carry another one.
func (r Receipt) Hash() ([]byte, error) {
	b, err := pledgeway.SigningBytes(pledgeway.DispatchReceiptDomain, &r)
	if err != nil {
		return nil, err
	}
	return pledgeway.Hash(b), nil
}

// ValidateCallID checks the form of a call ID.
func ValidateCallID(id string) error {
	if b, err := hex.DecodeString(id); err != nil || len(b) != HashSize || hex.EncodeToString(b) != id {
		return invalid("call ID %.80q must be %d lower-case hex characters", id, 2*HashSize)
	}
	return nil
}

// CommandID names the n-th x/topics command made for a call. It stays short
// enough for a topic with the usual ID limit.
func CommandID(call string, n uint32) string { return fmt.Sprintf("call-%s-%d", call[:40], n) }
