package types

import (
	"encoding/hex"
	"strings"

	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// Family returns the part of "family/version" that identifies a source
// record together with the issuer. The version is left out, so that a new
// version of a schema cannot make a second record of one receipt.
func Family(schema string) string {
	family, _, _ := strings.Cut(schema, "/")
	return family
}

// SigningBytes returns what the issuer signs, key ID included.
func (s Statement) SigningBytes() ([]byte, error) {
	return pledgeway.SigningBytes(pledgeway.StatementDomain, &s)
}

// AttestationID returns the ID of the record the statement makes. The key ID
// is left out, so that signing again with another key names the same record.
func (s Statement) AttestationID() (string, error) {
	s.KeyId = ""
	b, err := s.SigningBytes()
	if err != nil {
		return "", err
	}
	return pledgeway.HashHex(b), nil
}

// Validate checks the shape and size of the statement on its own. Whether
// the issuer may make it is the keeper's question.
func (s Statement) Validate(p Params) error {
	if err := validateText("chain_id", s.ChainId, int(p.MaxIdLength)); err != nil {
		return err
	}
	if err := pledgeway.ValidateID(s.Audience, p.MaxIdLength); err != nil {
		return errorsmod.Wrap(err, "audience")
	}
	if _, _, err := pledgeway.ParseRef(s.Schema, p.MaxIdLength); err != nil {
		return errorsmod.Wrap(err, "schema")
	}
	if err := validateSubject(s.Subject, p); err != nil {
		return err
	}
	namespace, _, err := pledgeway.ParseRef(s.Issuer, p.MaxIdLength)
	if err != nil {
		return errorsmod.Wrap(err, "issuer")
	}
	if namespace != s.Audience {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "issuer %s does not belong to the audience %s", s.Issuer, s.Audience)
	}
	if err := pledgeway.ValidateID(s.KeyId, p.MaxIdLength); err != nil {
		return errorsmod.Wrap(err, "key_id")
	}
	if err := validateText("source_record_id", s.SourceRecordId, int(p.MaxIdLength)); err != nil {
		return err
	}
	if s.IssuedUnixTime <= 0 {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "issued_unix_time is required")
	}
	if err := s.Expires.Validate(); err != nil {
		return err
	}
	if len(s.Claims) > int(p.MaxClaimsBytes) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "claims are %d bytes and the limit is %d", len(s.Claims), p.MaxClaimsBytes)
	}
	if s.Corrects != "" && !IsAttestationID(s.Corrects) {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "corrects must be an attestation ID")
	}
	return nil
}

// IsAttestationID reports whether id is a lower-case hex SHA-256.
func IsAttestationID(id string) bool {
	b, err := hex.DecodeString(id)
	return err == nil && len(b) == 32 && strings.ToLower(id) == id
}

// validateText checks an ID that someone outside the chain chose. Bank and
// servicer references use more characters than the chain's own IDs do.
func validateText(field, text string, max int) error {
	if text == "" || len(text) > max {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s must be 1 to %d characters", field, max)
	}
	for i := range len(text) {
		if text[i] <= ' ' || text[i] > '~' {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s must be printable ASCII without spaces", field)
		}
	}
	return nil
}

// maxSubjectLength leaves room for an object ID, "namespace/name".
func maxSubjectLength(p Params) int { return 2*int(p.MaxIdLength) + 1 }

func validateSubject(subject string, p Params) error {
	if err := validateText("subject", subject, maxSubjectLength(p)); err != nil {
		return err
	}
	if strings.Contains(subject, "*") {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a statement is about one subject, so it cannot contain '*'")
	}
	return nil
}
