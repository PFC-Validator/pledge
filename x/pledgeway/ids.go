// Package pledgeway holds the rules the Pledgeway modules share: object IDs,
// signing bytes, exact retries, error classes and the interfaces through
// which one module calls another.
package pledgeway

import (
	"fmt"
	"regexp"
	"strings"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// ChainScope is the policy scope that covers the whole chain.
const ChainScope = "*"

var idPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

// ValidateID checks one name: a namespace, or the part of an object ID after
// the slash. It also checks nonces, fill IDs, command IDs and operation IDs.
func ValidateID(id string, max uint32) error {
	if id == "" || len(id) > int(max) || !idPattern.MatchString(id) {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "ID %.80q must be 1 to %d letters, digits, '.', '_' or '-', starting with a letter or digit", id, max)
	}
	return nil
}

// ParseRef splits an object ID, "namespace/name", and checks both halves.
func ParseRef(ref string, max uint32) (namespace, name string, err error) {
	namespace, name, ok := strings.Cut(ref, "/")
	if !ok {
		return "", "", errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "object ID %.80q must be namespace/name", ref)
	}
	if err := ValidateID(namespace, max); err != nil {
		return "", "", err
	}
	return namespace, name, ValidateID(name, max)
}

// Namespace returns the namespace of an object ID that was already checked.
func Namespace(ref string) string {
	namespace, _, _ := strings.Cut(ref, "/")
	return namespace
}

// Address checks a required bech32 address.
func Address(field, address string) (sdk.AccAddress, error) {
	a, err := sdk.AccAddressFromBech32(address)
	if err != nil {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidAddress, "%s: %v", field, err)
	}
	// Bech32 allows an upper-case spelling. Requiring the canonical one keeps
	// one account from having two names in keys and comparisons.
	if a.String() != address {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidAddress, "%s must be written as %s", field, a)
	}
	return a, nil
}

// Validate checks that neither limit is negative.
func (d Deadline) Validate() error {
	if d.Height < 0 || d.UnixTime < 0 {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a deadline cannot be negative")
	}
	return nil
}

// IsSet reports whether the deadline has any limit.
func (d Deadline) IsSet() bool { return d.Height > 0 || d.UnixTime > 0 }

// Reached reports whether the deadline has come. It has at equality.
func (d Deadline) Reached(ctx sdk.Context) bool {
	return d.Height > 0 && ctx.BlockHeight() >= d.Height ||
		d.UnixTime > 0 && ctx.BlockTime().Unix() >= d.UnixTime
}

// NewEffect describes an effect committed by the current transaction.
func NewEffect(ctx sdk.Context, module, kind, id string) EffectRef {
	e := EffectRef{Module: module, Kind: kind, Id: id, Height: ctx.BlockHeight()}
	if tx := ctx.TxBytes(); len(tx) > 0 {
		e.TxHash = fmt.Sprintf("%X", hash(tx))
	}
	return e
}
