package pledgeway

import (
	"errors"

	errorsmod "cosmossdk.io/errors"
)

const codespace = "pledgeway"

// Shared errors. Modules wrap these, so that a caller can tell what happened
// whichever module refused.
var (
	ErrConflict     = errorsmod.Register(codespace, 2, "the ID was already used with different content")
	ErrUnauthorized = errorsmod.Register(codespace, 3, "not authorized")
	ErrState        = errorsmod.Register(codespace, 4, "not possible in the current state")
	ErrExpired      = errorsmod.Register(codespace, 5, "the deadline has passed")
	ErrInsufficient = errorsmod.Register(codespace, 6, "not enough is available")
	// ErrHeld means a policy stands in the way for now.
	ErrHeld = errorsmod.Register(codespace, 7, "held by policy")
	// ErrDenied means a policy refuses.
	ErrDenied     = errorsmod.Register(codespace, 8, "denied by policy")
	ErrNotFound   = errorsmod.Register(codespace, 9, "not found")
	ErrLimit      = errorsmod.Register(codespace, 10, "over a size limit")
	ErrEvidence   = errorsmod.Register(codespace, 11, "the attestation cannot be relied on")
	ErrNotAllowed = errorsmod.Register(codespace, 12, "the type or handler is not enabled")
)

type terminal struct{ error }

func (t terminal) Unwrap() error { return t.error }

// Cause lets the SDK find the registered code to report to a client.
func (t terminal) Cause() error { return t.error }

// Terminal marks a refusal that trying again can never change. A queued
// command that gets one is rejected. Any other error leaves it pending.
func Terminal(err error) error {
	if err == nil {
		return nil
	}
	return terminal{err}
}

// IsTerminal reports whether any error in the chain was marked Terminal.
func IsTerminal(err error) bool {
	var t terminal
	return errors.As(err, &t)
}

type reasoned struct {
	error
	codes []string
}

func (r reasoned) Unwrap() error { return r.error }
func (r reasoned) Cause() error  { return r.error }

// WithReasons attaches stable reason codes, such as "paused". Unlike an error
// text, they are safe to record in state, so every code must be a constant or
// built only from validated IDs.
func WithReasons(err error, codes ...string) error {
	if err == nil || len(codes) == 0 {
		return err
	}
	return reasoned{err, codes}
}

// Reasons returns the codes attached to the outermost error that has any.
func Reasons(err error) []string {
	var r reasoned
	if errors.As(err, &r) {
		return r.codes
	}
	return nil
}
