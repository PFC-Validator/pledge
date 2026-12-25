package cctp

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/sha3"
)

const (
	// AddressLength is the length of an attester's Ethereum address.
	AddressLength   = 20
	signatureLength = 65
	// recoveryOffset is what Ethereum adds to a recovery ID.
	recoveryOffset = 27
)

// Hash is the Keccak-256 of a message, which is what attesters sign.
func Hash(message []byte) []byte {
	h := sha3.NewLegacyKeccak256()
	h.Write(message)
	return h.Sum(nil)
}

// Verify checks an attestation as the CCTP contracts do: exactly threshold
// signatures of 65 bytes each, by different enabled attesters, ordered by
// rising address.
func Verify(message, attestation []byte, attesters [][]byte, threshold uint32) error {
	if threshold == 0 {
		return errors.New("the signature threshold cannot be zero")
	}
	if uint64(len(attestation)) != uint64(threshold)*signatureLength {
		return fmt.Errorf("an attestation by %d attesters has %d bytes, not %d", threshold, uint64(threshold)*signatureLength, len(attestation))
	}
	digest := Hash(message)
	var last []byte
	for i := 0; len(attestation) > 0; i++ {
		signer, err := recoverSigner(digest, attestation[:signatureLength])
		if err != nil {
			return fmt.Errorf("signature %d: %w", i, err)
		}
		attestation = attestation[signatureLength:]
		if bytes.Compare(signer, last) <= 0 {
			return fmt.Errorf("signature %d repeats an attester or is out of order", i)
		}
		if !slices.ContainsFunc(attesters, func(a []byte) bool { return bytes.Equal(a, signer) }) {
			return fmt.Errorf("signature %d is by %x, which is not an attester", i, signer)
		}
		last = signer
	}
	return nil
}

// recoverSigner returns the Ethereum address behind an r, s, v signature.
func recoverSigner(digest, signature []byte) ([]byte, error) {
	v := signature[signatureLength-1]
	if v != recoveryOffset && v != recoveryOffset+1 {
		return nil, fmt.Errorf("recovery value %d is not 27 or 28", v)
	}
	var s secp256k1.ModNScalar
	// The contracts refuse a high s, which would make a second valid
	// signature out of a first.
	if s.SetByteSlice(signature[32:64]) || s.IsOverHalfOrder() {
		return nil, errors.New("s is too high")
	}
	key, _, err := ecdsa.RecoverCompact(append([]byte{v}, signature[:64]...), digest)
	if err != nil {
		return nil, err
	}
	return Address(key), nil
}

// Address is the Ethereum address of a public key.
func Address(key *secp256k1.PublicKey) []byte {
	return Hash(key.SerializeUncompressed()[1:])[12:]
}

// Simulate signs a message as the attestation service would, with keys that
// a test or a demonstration made up.
func Simulate(message []byte, keys ...*secp256k1.PrivateKey) []byte {
	keys = slices.SortedFunc(slices.Values(keys), func(a, b *secp256k1.PrivateKey) int {
		return bytes.Compare(Address(a.PubKey()), Address(b.PubKey()))
	})
	var out []byte
	for _, k := range keys {
		s := ecdsa.SignCompact(k, Hash(message), false)
		out = append(append(out, s[1:]...), s[0])
	}
	return out
}
