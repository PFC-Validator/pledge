package types

import (
	"fmt"
	"slices"
	"unicode"
	"unicode/utf8"

	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/gogoproto/proto"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// CanPublish reports whether the account may add events and commands.
func (t Topic) CanPublish(account string) bool { return t.allows(t.Publishers, account) }

// CanExecute reports whether the account may run commands.
func (t Topic) CanExecute(account string) bool { return t.allows(t.Executors, account) }

// CanRead reports whether a payload service may serve the account.
func (t Topic) CanRead(account string) bool { return t.allows(t.Readers, account) }

func (t Topic) allows(list []string, account string) bool {
	return slices.Contains(list, account) && !slices.Contains(t.Denied, account)
}

// ValidateSettings checks what the owner chooses.
func (t Topic) ValidateSettings(maxID, maxList uint32) error {
	if _, _, err := pledgeway.ParseRef(t.Id, maxID); err != nil {
		return err
	}
	if t.Visibility != Visibility_VISIBILITY_PUBLIC && t.Visibility != Visibility_VISIBILITY_RESTRICTED {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "visibility must be public or restricted")
	}
	address := func(field string) func(string) error {
		return func(s string) error { _, err := pledgeway.Address(field, s); return err }
	}
	for _, l := range []struct {
		field string
		list  []string
		check func(string) error
	}{
		{"publishers", t.Publishers, address("publisher")},
		{"executors", t.Executors, address("executor")},
		{"readers", t.Readers, address("reader")},
		{"denied", t.Denied, address("denied account")},
		{"schemas", t.Schemas, func(s string) error { _, _, err := pledgeway.ParseRef(s, maxID); return err }},
		{"handlers", t.Handlers, func(s string) error { return pledgeway.ValidateID(s, maxID) }},
	} {
		if len(l.list) > int(maxList) {
			return errorsmod.Wrapf(pledgeway.ErrLimit, "%s has more than %d items", l.field, maxList)
		}
		seen := make(map[string]bool, len(l.list))
		for _, s := range l.list {
			if err := l.check(s); err != nil {
				return errorsmod.Wrap(err, l.field)
			}
			if seen[s] {
				return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s lists %s twice", l.field, s)
			}
			seen[s] = true
		}
	}
	if len(t.Archive) > MaxArchiveBytes {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "archive is longer than %d bytes", MaxArchiveBytes)
	}
	if !utf8.ValidString(t.Archive) || slices.ContainsFunc([]rune(t.Archive), func(r rune) bool { return !unicode.IsPrint(r) }) {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "archive must be printable text")
	}
	return nil
}

// Digest identifies the whole request. Publisher and topic are part of it, so
// the same ID from another publisher is a different request.
func (m *MsgEnqueue) Digest() ([]byte, error) {
	b, err := pledgeway.SigningBytes(proto.MessageName(m), m)
	if err != nil {
		return nil, err
	}
	return pledgeway.Hash(b), nil
}

// Request is the message that queued the command.
func (c Command) Request() *MsgEnqueue {
	return &MsgEnqueue{
		Publisher: c.Publisher, Topic: c.Topic, CommandId: c.CommandId,
		Handler: c.Handler, HandlerVersion: c.HandlerVersion, Body: c.Body, Deadline: c.Deadline,
	}
}

// ResultPayload is what a finished command's result entry carries. Anyone can
// rebuild it from the command.
func (c Command) ResultPayload() ([]byte, error) {
	c.Body = nil
	return c.Marshal()
}

// CommandSchema names the format of a command's body.
func CommandSchema(handler string, version uint32) string {
	return fmt.Sprintf("%s/%d", handler, version)
}
