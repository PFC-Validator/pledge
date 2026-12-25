package types

import (
	"bytes"
	"math"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/randomness/beacon"
)

// digest hashes the signing bytes of a message that has no maps, so that it
// always marshals.
func digest(domain string, m pledgeway.Marshaler) []byte {
	return pledgeway.Hash(signingBytes(domain, m))
}

func signingBytes(domain string, m pledgeway.Marshaler) []byte {
	b, err := pledgeway.SigningBytes(domain, m)
	if err != nil {
		panic(err)
	}
	return b
}

// ID returns the key ID.
func (k GroupKey) ID() []byte { return digest(pledgeway.RandomnessKeyDomain, &k) }

// Public returns the group public key.
func (k GroupKey) Public() []byte { return k.Commitments[0] }

// Validate checks the shape. The points are checked when they are used.
func (k GroupKey) Validate() error {
	if k.Ciphersuite != beacon.Ciphersuite {
		return invalid("ciphersuite %.80q is not supported", k.Ciphersuite)
	}
	if k.Threshold < 2 || k.Threshold > MaxParticipants {
		return invalid("the threshold must be from 2 to %d", MaxParticipants)
	}
	if len(k.Commitments) != int(k.Threshold) {
		return invalid("a threshold of %d needs as many commitments, not %d", k.Threshold, len(k.Commitments))
	}
	for i, c := range k.Commitments {
		if len(c) != beacon.PublicKeySize {
			return invalid("commitment %d must have %d bytes", i, beacon.PublicKeySize)
		}
	}
	return nil
}

// SignBytes is what the holder of a share signs to confirm that it has one.
func (c KeyConfirmation) SignBytes() []byte {
	return signingBytes(pledgeway.RandomnessConfirmationDomain, &c)
}

// SignBytes is what the committee signs for a round.
func (m RoundMessage) SignBytes() []byte {
	return signingBytes(pledgeway.RandomnessRoundDomain, &m)
}

// Message returns the round's signed message.
func (r Round) Message(chainID string) []byte {
	return RoundMessage{ChainId: chainID, Epoch: r.Epoch, KeyId: r.KeyId, Round: r.Number}.SignBytes()
}

// Assign computes the assigned fields of an epoch: its key ID and public
// shares. It checks everything that does not depend on the other epochs,
// including that every participant proved its share.
func (e Epoch) Assign(chainID string) (Epoch, error) {
	if err := e.Key.Validate(); err != nil {
		return e, err
	}
	if e.Number == 0 {
		return e, invalid("epochs are counted from 1")
	}
	if e.ActivationHeight <= 0 || e.ActivationHeight > math.MaxInt64/2 {
		return e, invalid("the activation height is out of range")
	}
	if e.RoundInterval == 0 || e.RoundInterval > MaxRoundInterval {
		return e, invalid("round_interval must be from 1 to %d", MaxRoundInterval)
	}
	n := len(e.Participants)
	if n > MaxParticipants || n < int(e.Key.Threshold) {
		return e, invalid("%d participants cannot have a threshold of %d; at most %d are allowed", n, e.Key.Threshold, MaxParticipants)
	}
	if 2*int(e.Key.Threshold) <= n {
		return e, invalid("the threshold must be more than half of the participants")
	}
	indices, validators := make([]uint32, n), map[string]bool{}
	for i, p := range e.Participants {
		if p.Index >= MaxParticipants || i > 0 && p.Index <= indices[i-1] {
			return e, invalid("index %d is repeated, out of order or not below %d", p.Index, MaxParticipants)
		}
		address, err := sdk.ConsAddressFromBech32(p.Validator)
		if err != nil || address.String() != p.Validator {
			return e, invalid("participant %d needs a consensus address, not %.100q", p.Index, p.Validator)
		}
		if validators[p.Validator] {
			return e, invalid("validator %s has two indices", p.Validator)
		}
		indices[i], validators[p.Validator] = p.Index, true
	}
	shares, err := beacon.PublicShares(e.Key.Commitments, indices)
	if err != nil {
		return e, invalid("the public key is not valid: %v", err)
	}
	e.KeyId = e.Key.ID()
	participants := make([]Participant, n)
	for i, p := range e.Participants {
		p.PublicShare = shares[i]
		message := KeyConfirmation{ChainId: chainID, Epoch: e.Number, KeyId: e.KeyId, Index: p.Index, Validator: p.Validator}.SignBytes()
		if err := beacon.Verify(p.PublicShare, message, p.Confirmation); err != nil {
			return e, invalid("participant %d did not confirm its share: %v", p.Index, err)
		}
		participants[i] = p
	}
	e.Participants = participants
	return e, nil
}

// Follows checks an epoch against the one before it.
func (e Epoch) Follows(last Epoch) error {
	if e.Number != last.Number+1 {
		return invalid("the epoch after %d is %d", last.Number, last.Number+1)
	}
	since := e.ActivationHeight - last.ActivationHeight
	if since <= 0 || since%int64(last.RoundInterval) != 0 {
		return invalid("epoch %d can only start at a cutoff of epoch %d: %d plus a multiple of %d",
			e.Number, last.Number, last.ActivationHeight, last.RoundInterval)
	}
	if bytes.Equal(e.Key.Public(), last.Key.Public()) {
		return invalid("epoch %d needs a new key", e.Number)
	}
	return nil
}

// NextRound returns the first round whose cutoff is above a height in the
// epoch.
func (e Epoch) NextRound(height int64) uint64 {
	return uint64((height-e.ActivationHeight)/int64(e.RoundInterval)) + 1
}

// Cutoff returns a round's cutoff height, and false for a round that is too
// far away to exist.
func (e Epoch) Cutoff(round uint64) (int64, bool) {
	if round == 0 || round > uint64((math.MaxInt64-e.ActivationHeight)/int64(e.RoundInterval)) {
		return 0, false
	}
	return e.ActivationHeight + int64(round)*int64(e.RoundInterval), true
}

// Participant returns the holder with a consensus address, given in bech32.
func (e Epoch) Participant(validator string) (Participant, bool) {
	for _, p := range e.Participants {
		if p.Validator == validator {
			return p, true
		}
	}
	return Participant{}, false
}
