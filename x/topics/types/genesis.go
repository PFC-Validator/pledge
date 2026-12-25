package types

import (
	"bytes"
	"math"

	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// DefaultGenesis is a module without topics.
func DefaultGenesis() *GenesisState { return &GenesisState{Params: DefaultParams()} }

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

type entryKey struct {
	topic    string
	sequence uint64
}

type commandKey struct{ topic, id string }

// Validate refuses a state the module could not have reached. Sizes are held
// to the ceilings, because the parameters may have been lowered later.
func (g GenesisState) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	topics := make(map[string]Topic, len(g.Topics))
	for _, t := range g.Topics {
		if err := t.ValidateSettings(MaxIDLength, MaxListLength); err != nil {
			return err
		}
		if _, err := pledgeway.Address("owner", t.Owner); err != nil {
			return err
		}
		if _, dup := topics[t.Id]; dup {
			return invalid("topic %s appears twice", t.Id)
		}
		if t.FirstSequence == 0 || t.NextSequence < t.FirstSequence || t.NextSequence > math.MaxInt64 || t.PolicyVersion == 0 {
			return invalid("topic %s has invalid sequences or version", t.Id)
		}
		topics[t.Id] = t
	}

	entries := make(map[entryKey]Entry, len(g.Entries))
	stored := make(map[string]uint64, len(topics))
	for _, e := range g.Entries {
		t, ok := topics[e.Topic]
		key := entryKey{e.Topic, e.Sequence}
		switch _, dup := entries[key]; {
		case !ok:
			return invalid("entry %d refers to unknown topic %s", e.Sequence, e.Topic)
		case dup || e.Sequence < t.FirstSequence || e.Sequence >= t.NextSequence:
			return invalid("entry %d of %s is repeated or out of range", e.Sequence, e.Topic)
		case e.Height < 0 || len(e.Commitment) != CommitmentSize:
			return invalid("entry %d of %s has an invalid height or commitment", e.Sequence, e.Topic)
		}
		if _, err := pledgeway.Address("publisher", e.Publisher); err != nil {
			return err
		}
		if e.Kind == EntryKind_ENTRY_KIND_EVENT {
			if _, _, err := pledgeway.ParseRef(e.Schema, MaxIDLength); err != nil {
				return err
			}
			restricted := t.Visibility == Visibility_VISIBILITY_RESTRICTED
			if e.CommandId != "" || len(e.Payload) > MaxPayloadBytes || restricted && len(e.Payload) > 0 ||
				!restricted && !bytes.Equal(e.Commitment, pledgeway.Hash(e.Payload)) {
				return invalid("event %d of %s is inconsistent", e.Sequence, e.Topic)
			}
		}
		entries[key] = e
		stored[e.Topic]++
	}
	// Entries are distinct and in range, so the count shows there is no hole.
	for _, t := range g.Topics {
		if stored[t.Id] != t.NextSequence-t.FirstSequence {
			return invalid("topic %s has %d of its %d retained entries", t.Id, stored[t.Id], t.NextSequence-t.FirstSequence)
		}
	}

	commands := make(map[commandKey]bool, len(g.Commands))
	used := make(map[entryKey]bool, 2*len(g.Commands))
	for _, c := range g.Commands {
		t, ok := topics[c.Topic]
		if !ok || commands[commandKey{c.Topic, c.CommandId}] {
			return invalid("command %s of %s is repeated or has no topic", c.CommandId, c.Topic)
		}
		commands[commandKey{c.Topic, c.CommandId}] = true
		if err := c.validate(t); err != nil {
			return err
		}
		if err := matchEntry(t, entries, used, c.commandEntry()); err != nil {
			return err
		}
		if c.State == CommandState_COMMAND_STATE_PENDING {
			continue
		}
		payload, err := c.ResultPayload()
		if err != nil {
			return err
		}
		if err := matchEntry(t, entries, used, Entry{
			Topic: c.Topic, Sequence: c.ResultSequence, Kind: EntryKind_ENTRY_KIND_RESULT, Schema: ResultSchema, Payload: payload, CommandId: c.CommandId,
		}); err != nil {
			return err
		}
	}
	for _, e := range g.Entries {
		if e.Kind != EntryKind_ENTRY_KIND_EVENT && !used[entryKey{e.Topic, e.Sequence}] {
			return invalid("entry %d of %s belongs to no command", e.Sequence, e.Topic)
		}
	}

	operations := make(map[commandKey]bool, len(g.Operations))
	for _, o := range g.Operations {
		if _, err := pledgeway.Address("signer", o.Signer); err != nil {
			return err
		}
		if err := pledgeway.ValidateID(o.OperationId, pledgeway.MaxOperationIDLength); err != nil {
			return err
		}
		var res MsgPublishEventResponse
		key := commandKey{o.Signer, o.OperationId}
		if operations[key] || len(o.Digest) != CommitmentSize || o.Height < 0 || res.Unmarshal(o.Response) != nil || res.Sequence == 0 {
			return invalid("operation %s is repeated or invalid", o.OperationId)
		}
		operations[key] = true
	}

	counts := make(map[string]bool, len(g.TestCounts))
	for _, c := range g.TestCounts {
		if err := pledgeway.ValidateID(c.Key, MaxIDLength); err != nil {
			return err
		}
		if counts[c.Key] || c.Count == 0 {
			return invalid("test count %s is repeated or zero", c.Key)
		}
		counts[c.Key] = true
	}
	return nil
}

func (c Command) commandEntry() Entry {
	return Entry{
		Topic: c.Topic, Sequence: c.Sequence, Kind: EntryKind_ENTRY_KIND_COMMAND, Publisher: c.Publisher,
		Schema: CommandSchema(c.Handler, c.HandlerVersion), Payload: c.Body, CommandId: c.CommandId,
	}
}

func (c Command) validate(t Topic) error {
	if err := pledgeway.ValidateID(c.CommandId, MaxIDLength); err != nil {
		return err
	}
	if _, err := pledgeway.Address("publisher", c.Publisher); err != nil {
		return err
	}
	if err := pledgeway.ValidateID(c.Handler, MaxIDLength); err != nil {
		return err
	}
	if err := c.Deadline.Validate(); err != nil {
		return err
	}
	digest, err := c.Request().Digest()
	if err != nil {
		return err
	}
	ok := c.HandlerVersion > 0 && len(c.Body) <= MaxPayloadBytes && bytes.Equal(digest, c.Digest) &&
		c.Sequence > 0 && c.Sequence < t.NextSequence && (c.Attempts > 0) == (c.LastAttempt != nil) && len(c.Reason) <= MaxReasonBytes
	switch c.State {
	case CommandState_COMMAND_STATE_PENDING:
		ok = ok && c.Sequence >= t.FirstSequence && c.ResultSequence == 0 && c.ResolvedHeight == 0 && len(c.Effects) == 0 && c.Reason == ""
	case CommandState_COMMAND_STATE_SUCCEEDED:
		ok = ok && c.ResultSequence > c.Sequence && c.ResultSequence < t.NextSequence
	case CommandState_COMMAND_STATE_REJECTED, CommandState_COMMAND_STATE_CANCELLED, CommandState_COMMAND_STATE_EXPIRED:
		ok = ok && c.ResultSequence > c.Sequence && c.ResultSequence < t.NextSequence && len(c.Effects) == 0
	default:
		ok = false
	}
	if !ok {
		return invalid("command %s of %s is inconsistent", c.CommandId, c.Topic)
	}
	return nil
}

// matchEntry checks that no other command uses the sequence and that the
// entry, unless it was pruned, says what the command says.
func matchEntry(t Topic, entries map[entryKey]Entry, used map[entryKey]bool, want Entry) error {
	key := entryKey{want.Topic, want.Sequence}
	got, ok := entries[key]
	if used[key] || !ok && want.Sequence >= t.FirstSequence {
		return invalid("command %s of %s shares or lacks entry %d", want.CommandId, want.Topic, want.Sequence)
	}
	used[key] = true
	if !ok {
		return nil
	}
	payload := want.Payload
	if t.Visibility == Visibility_VISIBILITY_RESTRICTED {
		payload = nil
	}
	if got.Kind != want.Kind || got.CommandId != want.CommandId || got.Schema != want.Schema || want.Publisher != "" && got.Publisher != want.Publisher ||
		!bytes.Equal(got.Payload, payload) || !bytes.Equal(got.Commitment, pledgeway.Hash(want.Payload)) {
		return invalid("entry %d of %s does not match command %s", want.Sequence, want.Topic, want.CommandId)
	}
	return nil
}
