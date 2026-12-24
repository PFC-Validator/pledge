package types

import (
	"bytes"

	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

const (
	// EnvelopeVersion is the version of Envelope.
	EnvelopeVersion = 1
	// CommittedVersion is the version of CommittedExtensions.
	CommittedVersion = 1
	// MaxExtensionBytes bounds one validator's whole extension. A larger one
	// is refused before it is decoded. It is a constant because every node has
	// to give the same answer whatever state it has reached.
	MaxExtensionBytes = 4096
	// MaxSlots bounds the slots in one envelope.
	MaxSlots = 8
	// MaxPayloadBytes bounds what a proposer brings for all slots together.
	MaxPayloadBytes = 128 << 10

	// maxSignatureBytes and maxVoteOverhead bound the rest of a
	// CommittedExtension.
	maxSignatureBytes = 64
	maxVoteOverhead   = 16
)

// committedPrefix marks the injected transaction. A protobuf message cannot
// start with a zero byte, so these bytes never decode as a transaction and
// CheckTx never lets them into a mempool.
var committedPrefix = []byte("\x00pledge/voteext\x00")

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

// DecodeEnvelope decodes an extension that was signed at height.
func DecodeEnvelope(b []byte, height int64) (Envelope, error) {
	var e Envelope
	if len(b) > MaxExtensionBytes {
		return e, errorsmod.Wrapf(pledgeway.ErrLimit, "a vote extension of %d bytes is over %d", len(b), MaxExtensionBytes)
	}
	if err := pledgeway.DecodeCanonical(b, &e); err != nil {
		return e, err
	}
	if e.Version != EnvelopeVersion {
		return e, invalid("envelope version %d is not supported", e.Version)
	}
	if e.Height != height {
		return e, invalid("the envelope is for height %d and was signed at %d", e.Height, height)
	}
	if len(e.Slots) > MaxSlots {
		return e, errorsmod.Wrapf(pledgeway.ErrLimit, "an envelope has at most %d slots", MaxSlots)
	}
	last := uint32(0)
	for _, s := range e.Slots {
		if s.Slot <= last || len(s.Data) == 0 {
			return e, invalid("slot %d is empty, repeated or out of order", s.Slot)
		}
		last = s.Slot
	}
	return e, nil
}

// IsCommitted reports whether a transaction claims to carry extensions.
func IsCommitted(tx []byte) bool { return bytes.HasPrefix(tx, committedPrefix) }

// EncodeCommitted returns the transaction that carries c.
func EncodeCommitted(c CommittedExtensions) ([]byte, error) {
	b, err := c.Marshal()
	return append(bytes.Clone(committedPrefix), b...), err
}

// DecodeCommitted decodes a transaction that must carry one entry for each of
// the given number of votes. It checks the size first.
func DecodeCommitted(tx []byte, votes int) (CommittedExtensions, error) {
	var c CommittedExtensions
	if limit := MaxCommittedBytes(votes); len(tx) > limit {
		return c, errorsmod.Wrapf(pledgeway.ErrLimit, "%d bytes of extensions are over %d", len(tx), limit)
	}
	if err := pledgeway.DecodeCanonical(bytes.TrimPrefix(tx, committedPrefix), &c); err != nil {
		return c, err
	}
	if c.Version != CommittedVersion {
		return c, invalid("version %d of the committed extensions is not supported", c.Version)
	}
	if len(c.Votes) != votes {
		return c, invalid("there are %d extensions for %d votes", len(c.Votes), votes)
	}
	last, size := uint32(0), 0
	for _, p := range c.Payloads {
		if p.Slot <= last || len(p.Data) == 0 {
			return c, invalid("the payload of slot %d is empty, repeated or out of order", p.Slot)
		}
		last, size = p.Slot, size+len(p.Data)
	}
	if len(c.Payloads) > MaxSlots || size > MaxPayloadBytes {
		return c, errorsmod.Wrapf(pledgeway.ErrLimit, "%d payloads of %d bytes are over %d or %d", len(c.Payloads), size, MaxSlots, MaxPayloadBytes)
	}
	return c, nil
}

// MaxCommittedBytes bounds the injected transaction for a validator set.
func MaxCommittedBytes(validators int) int {
	return len(committedPrefix) + 32 + validators*(MaxExtensionBytes+maxSignatureBytes+maxVoteOverhead) +
		MaxPayloadBytes + MaxSlots*maxVoteOverhead
}
