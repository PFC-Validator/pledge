// Package beacon is the one place that touches the threshold signatures. It
// checks and combines bytes and knows nothing about the chain.
//
// The cryptography is github.com/drand/kyber v1.3.2 (sign/tbls, share) over
// github.com/drand/kyber-bls12381 v0.3.4. x/randomness/README.md says why.
package beacon

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/drand/kyber"
	bls12381 "github.com/drand/kyber-bls12381"
	"github.com/drand/kyber/share"
	"github.com/drand/kyber/sign/tbls"
)

const (
	// Ciphersuite is the IETF name of the signature scheme. Its public keys
	// are on G2 and its signatures on G1.
	Ciphersuite = "BLS_SIG_BLS12381G1_XMD:SHA-256_SSWU_RO_NUL_"

	SignatureSize = 48
	PublicKeySize = 96
	SecretSize    = 32

	// indexSize is the length of the index tbls puts in front of a share.
	indexSize = 2
)

// The suite and the scheme hold no state, so they can be shared.
var (
	suite  = bls12381.NewBLS12381SuiteWithDST([]byte(Ciphersuite), nil)
	scheme = tbls.NewThresholdSchemeOnG1(suite)
)

// KeyGroup is the group of the public keys.
func KeyGroup() kyber.Group { return suite.G2() }

// point decodes a point in its only accepted encoding. The library checks the
// curve and the subgroup. The identity is refused, because it would verify
// signatures that nobody made.
func point(g kyber.Group, size int, b []byte) (kyber.Point, error) {
	if len(b) != size {
		return nil, fmt.Errorf("a point of %s has %d bytes, not %d", g, size, len(b))
	}
	p := g.Point()
	if err := p.UnmarshalBinary(b); err != nil {
		return nil, err
	}
	if p.Equal(g.Point().Null()) {
		return nil, errors.New("the point is the identity")
	}
	again, err := p.MarshalBinary()
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(b, again) {
		return nil, errors.New("the point is not in its canonical encoding")
	}
	return p, nil
}

// PublicShares evaluates the public polynomial for each index.
func PublicShares(commitments [][]byte, indices []uint32) ([][]byte, error) {
	points := make([]kyber.Point, len(commitments))
	for i, c := range commitments {
		p, err := point(suite.G2(), PublicKeySize, c)
		if err != nil {
			return nil, fmt.Errorf("commitment %d: %w", i, err)
		}
		points[i] = p
	}
	if len(points) == 0 {
		return nil, errors.New("there are no commitments")
	}
	poly := share.NewPubPoly(suite.G2(), nil, points)
	out := make([][]byte, len(indices))
	for i, index := range indices {
		b, err := poly.Eval(int(index)).V.MarshalBinary()
		if err != nil {
			return nil, err
		}
		if _, err := point(suite.G2(), PublicKeySize, b); err != nil {
			return nil, fmt.Errorf("the public share of %d: %w", index, err)
		}
		out[i] = b
	}
	return out, nil
}

// Verify checks a signature with a group key, or a share with a public share.
func Verify(public, message, signature []byte) error {
	key, err := point(suite.G2(), PublicKeySize, public)
	if err != nil {
		return fmt.Errorf("public key: %w", err)
	}
	if _, err := point(suite.G1(), SignatureSize, signature); err != nil {
		return fmt.Errorf("signature: %w", err)
	}
	return scheme.VerifyRecovered(key, message, signature)
}

// Share is a signature share with its index.
type Share struct {
	Index     uint32
	Signature []byte
}

// Recover combines shares that were already verified. Any threshold of them
// gives the same bytes. The caller verifies the result with the group key.
func Recover(shares []Share, threshold int) ([]byte, error) {
	points := make([]*share.PubShare, len(shares))
	for i, s := range shares {
		p, err := point(suite.G1(), SignatureSize, s.Signature)
		if err != nil {
			return nil, fmt.Errorf("the share of %d: %w", s.Index, err)
		}
		points[i] = &share.PubShare{I: int(s.Index), V: p}
	}
	sum, err := share.RecoverCommit(suite.G1(), points, threshold, len(points))
	if err != nil {
		return nil, err
	}
	return sum.MarshalBinary()
}

// Sign returns the signature share of a secret share.
func Sign(secret, message []byte) ([]byte, error) {
	v := suite.G2().Scalar()
	if err := v.UnmarshalBinary(secret); err != nil {
		return nil, errors.New("the secret share is not a scalar")
	}
	b, err := scheme.Sign(&share.PriShare{V: v}, message)
	if err != nil {
		return nil, err
	}
	return b[indexSize:], nil
}
