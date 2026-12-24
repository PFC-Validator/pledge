package types

import (
	errorsmod "cosmossdk.io/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

func hashOf(domain string, m pledgeway.Marshaler) ([]byte, error) {
	b, err := pledgeway.SigningBytes(domain, m)
	return pledgeway.Hash(b), err
}

// Hash is what a commitment puts on the chain. It hides the order only as well
// as the salt is random.
func (o SealedOrder) Hash() ([]byte, error) {
	if len(o.Salt) != SaltSize {
		return nil, invalid("a salt has %d bytes", SaltSize)
	}
	return hashOf(pledgeway.SealedOrderDomain, &o)
}

// CheckHash checks a commitment's form.
func CheckHash(hash []byte) error {
	if len(hash) != HashSize {
		return invalid("a commitment has %d bytes", HashSize)
	}
	return nil
}

// Extend adds a commitment to the round's set digest.
func (r *Round) Extend(chainID string, c Commitment) error {
	digest, err := hashOf(pledgeway.SetLinkDomain, &SetLink{
		ChainId: chainID, Market: c.Market, Round: c.Round, Sequence: c.Sequence, Committer: c.Committer, Hash: c.Hash, Previous: r.SetDigest,
	})
	if err != nil {
		return err
	}
	r.Commitments, r.SetDigest = c.Sequence, digest
	return nil
}

// ErrDigest is the refusal of a reveal that was made for another set.
func ErrDigest(r Round) error {
	return errorsmod.Wrapf(pledgeway.ErrConflict, "round %d of %s has the set digest %x", r.Number, r.Market, r.SetDigest)
}
