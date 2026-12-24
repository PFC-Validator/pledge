package types

import (
	"slices"
	"strings"

	errorsmod "cosmossdk.io/errors"
	"filippo.io/edwards25519"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// Validate checks the terms of an issuer. recovery is optional.
func (i Issuer) Validate(p Params) error {
	if _, _, err := pledgeway.ParseRef(i.Id, p.MaxIdLength); err != nil {
		return err
	}
	if _, err := pledgeway.Address("admin", i.Admin); err != nil {
		return err
	}
	if i.Recovery != "" {
		if _, err := pledgeway.Address("recovery", i.Recovery); err != nil {
			return err
		}
	}
	if err := validateList("schemas", i.Schemas, p, func(schema string) error {
		_, _, err := pledgeway.ParseRef(schema, p.MaxIdLength)
		return err
	}); err != nil {
		return err
	}
	return validateList("subjects", i.Subjects, p, func(subject string) error {
		if err := validateText("subject", subject, maxSubjectLength(p)); err != nil {
			return err
		}
		if strings.Contains(strings.TrimSuffix(subject, "*"), "*") {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "subject %.80q may have '*' only at the end", subject)
		}
		return nil
	})
}

func validateList(field string, list []string, p Params, check func(string) error) error {
	if len(list) == 0 {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s cannot be empty", field)
	}
	if len(list) > int(p.MaxListLength) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "%s has %d entries and the limit is %d", field, len(list), p.MaxListLength)
	}
	for n, entry := range list {
		if err := check(entry); err != nil {
			return errorsmod.Wrap(err, field)
		}
		if slices.Contains(list[:n], entry) {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s has %.80q twice", field, entry)
		}
	}
	return nil
}

// Covers reports whether the issuer may attest to the schema and subject.
func (i Issuer) Covers(schema, subject string) bool {
	return slices.Contains(i.Schemas, schema) && slices.ContainsFunc(i.Subjects, func(allowed string) bool {
		prefix, wildcard := strings.CutSuffix(allowed, "*")
		return allowed == subject || wildcard && strings.HasPrefix(subject, prefix)
	})
}

// Governs reports whether the account may rotate keys and revoke.
func (i Issuer) Governs(signer string) bool {
	return signer != "" && (signer == i.Admin || signer == i.Recovery)
}

// Validate checks the key ID and that the public key can be used.
func (k IssuerKey) Validate(p Params) error {
	if err := pledgeway.ValidateID(k.KeyId, p.MaxIdLength); err != nil {
		return errorsmod.Wrap(err, "key_id")
	}
	ok := false
	switch k.Type {
	case KeyType_KEY_TYPE_ED25519:
		ok = usableEd25519(k.PublicKey)
	case KeyType_KEY_TYPE_SECP256K1:
		_, err := secp256k1.ParsePubKey(k.PublicKey)
		ok = err == nil && len(k.PublicKey) == secp256k1.PubKeyBytesLenCompressed
	}
	if !ok {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidPubKey, "key %s is not a usable %s key", k.KeyId, k.Type)
	}
	return nil
}

// usableEd25519 refuses bytes that are not a point, a second spelling of a
// point, and the few low-order points, for which anyone can make signatures.
func usableEd25519(key []byte) bool {
	point, err := new(edwards25519.Point).SetBytes(key)
	return err == nil && string(point.Bytes()) == string(key) &&
		new(edwards25519.Point).MultByCofactor(point).Equal(edwards25519.NewIdentityPoint()) == 0
}

// CanSign reports whether the key may sign a new statement at the height.
func (k IssuerKey) CanSign(height int64) bool {
	return k.CompromisedHeight == 0 && height >= k.ValidFromHeight &&
		(k.RetiredHeight == 0 || height < k.RetiredHeight)
}

// Compromised reports whether a record accepted at the height is invalid
// because of a report about the key.
func (k IssuerKey) Compromised(acceptedHeight int64) bool {
	return k.CompromisedHeight > 0 && acceptedHeight >= k.CompromisedHeight
}

// Verify checks the statement's signature with the key.
func (k IssuerKey) Verify(s Statement, signature []byte) error {
	b, err := s.SigningBytes()
	if err != nil {
		return err
	}
	ok := false
	switch k.Type {
	case KeyType_KEY_TYPE_ED25519:
		ok = pledgeway.VerifyEd25519(k.PublicKey, b, signature)
	case KeyType_KEY_TYPE_SECP256K1:
		ok = pledgeway.VerifySecp256k1(k.PublicKey, b, signature)
	}
	if !ok {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "the signature is not valid for key %s of %s", k.KeyId, k.Issuer)
	}
	return nil
}
