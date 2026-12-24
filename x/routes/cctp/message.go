// Package cctp reads CCTP version 2 burn messages and checks their
// attestations. It knows the format only: which domains, tokens and attesters
// to accept is the caller's to say.
package cctp

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"

	sdkmath "cosmossdk.io/math"
)

const (
	// Version is the version of the message and of its body.
	Version = 1
	// FinalityStandard is the threshold at which a burn is final on its source.
	FinalityStandard = 2000

	headerLength = 148
	bodyLength   = 228
	// MaxHookLength bounds the hook data this package accepts.
	MaxHookLength = 256
	// MaxLength is the length of the longest message.
	MaxLength = headerLength + bodyLength + MaxHookLength
)

// Message is a burn message: the CCTP version 2 header and burn body. Numbers
// are big-endian on the wire, in the order of the fields here.
type Message struct {
	SourceDomain      uint32
	DestinationDomain uint32
	// Nonce is unique on the source domain. The attestation service assigns it.
	Nonce             [32]byte
	Sender            [32]byte
	Recipient         [32]byte
	DestinationCaller [32]byte
	MinFinality       uint32
	Finality          uint32

	BurnToken     [32]byte
	MintRecipient [32]byte
	Amount        sdkmath.Int
	MessageSender [32]byte
	MaxFee        sdkmath.Int
	// Fee is taken from Amount when the mint happens.
	Fee sdkmath.Int
	// ExpirationBlock is a height on the destination, or zero.
	ExpirationBlock sdkmath.Int
	Hook            []byte
}

// Encode returns the bytes the attesters sign.
func (m Message) Encode() ([]byte, error) {
	if len(m.Hook) > MaxHookLength {
		return nil, fmt.Errorf("hook data has %d bytes, more than %d", len(m.Hook), MaxHookLength)
	}
	b := make([]byte, 0, headerLength+bodyLength+len(m.Hook))
	b = binary.BigEndian.AppendUint32(b, Version)
	b = binary.BigEndian.AppendUint32(b, m.SourceDomain)
	b = binary.BigEndian.AppendUint32(b, m.DestinationDomain)
	for _, word := range [][32]byte{m.Nonce, m.Sender, m.Recipient, m.DestinationCaller} {
		b = append(b, word[:]...)
	}
	b = binary.BigEndian.AppendUint32(b, m.MinFinality)
	b = binary.BigEndian.AppendUint32(b, m.Finality)

	b = binary.BigEndian.AppendUint32(b, Version)
	b = append(append(b, m.BurnToken[:]...), m.MintRecipient[:]...)
	var err error
	if b, err = appendInt(b, m.Amount); err != nil {
		return nil, err
	}
	b = append(b, m.MessageSender[:]...)
	for _, n := range []sdkmath.Int{m.MaxFee, m.Fee, m.ExpirationBlock} {
		if b, err = appendInt(b, n); err != nil {
			return nil, err
		}
	}
	return append(b, m.Hook...), nil
}

func appendInt(b []byte, n sdkmath.Int) ([]byte, error) {
	if n.IsNil() || n.IsNegative() {
		return nil, errors.New("a number in a message cannot be missing or negative")
	}
	return append(b, n.BigInt().FillBytes(make([]byte, 32))...), nil
}

// Decode reads a message. Every byte belongs to a field, so two different
// inputs never give the same message.
func Decode(b []byte) (Message, error) {
	var m Message
	if len(b) < headerLength+bodyLength || len(b) > MaxLength {
		return m, fmt.Errorf("a burn message has %d to %d bytes, not %d", headerLength+bodyLength, MaxLength, len(b))
	}
	r := reader(b)
	if v := r.uint32(); v != Version {
		return m, fmt.Errorf("message version %d is not supported", v)
	}
	m.SourceDomain, m.DestinationDomain = r.uint32(), r.uint32()
	m.Nonce, m.Sender, m.Recipient, m.DestinationCaller = r.word(), r.word(), r.word(), r.word()
	m.MinFinality, m.Finality = r.uint32(), r.uint32()
	if v := r.uint32(); v != Version {
		return m, fmt.Errorf("burn message version %d is not supported", v)
	}
	m.BurnToken, m.MintRecipient, m.Amount, m.MessageSender = r.word(), r.word(), r.int(), r.word()
	m.MaxFee, m.Fee, m.ExpirationBlock = r.int(), r.int(), r.int()
	m.Hook = append([]byte(nil), r...)
	return m, nil
}

// reader takes fields off a slice whose length was checked.
type reader []byte

func (r *reader) take(n int) []byte { b := (*r)[:n]; *r = (*r)[n:]; return b }
func (r *reader) uint32() uint32    { return binary.BigEndian.Uint32(r.take(4)) }
func (r *reader) word() [32]byte    { return [32]byte(r.take(32)) }
func (r *reader) int() sdkmath.Int {
	return sdkmath.NewIntFromBigInt(new(big.Int).SetBytes(r.take(32)))
}

// Word pads an address of at most 32 bytes on the left, as CCTP does.
func Word(address []byte) (w [32]byte) {
	copy(w[max(0, 32-len(address)):], address)
	return w
}
