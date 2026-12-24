package pledgeway

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"

	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/gogoproto/proto"
)

// Signing domains. A signature made for one can never be used for another.
const (
	StatementDomain    = "pledge.attestation.v1.Statement"
	IntentDomain       = "pledge.intents.v1.IntentDoc"
	ObligationDomain   = "pledge.obligations.v1.Terms"
	MandateDomain      = "pledge.agents.v1.MandateTerms"
	DelegationDomain   = "pledge.agents.v1.DelegatedIntent"
	WalletChangeDomain = "pledge.listoracle.v1.ChangeVote"
	ChargeDomain       = "pledge.payments.v1.Charge"
	DeliveryDomain     = "pledge.payments.x402.v1.Delivery"
)

// Domains of the commitments x/operationalrisk stores. Nobody signs these.
const (
	RiskVersionDomain     = "pledge.operationalrisk.v1.VersionBinding"
	RiskObservationDomain = "pledge.operationalrisk.v1.ObservationBinding"
	RiskRequestDomain     = "pledge.operationalrisk.v1.RequestBinding"
)

// Domains of x/randomness. The committee's shares sign the first two. The
// others separate hashes that anyone can repeat.
const (
	RandomnessRoundDomain        = "pledge.randomness.v1.Round"
	RandomnessConfirmationDomain = "pledge.randomness.v1.KeyConfirmation"
	RandomnessKeyDomain          = "pledge.randomness.v1.GroupKey"
	RandomnessRequestDomain      = "pledge.randomness.v1.DrawRequest"
	RandomnessPopulationDomain   = "pledge.randomness.v1.Population"
	RandomnessOutputDomain       = "pledge.randomness.v1.Output"
	RandomnessSeedDomain         = "pledge.randomness.v1.Seed"
	RandomnessSampleDomain       = "pledge.randomness.v1.Sample"
)

func hash(b []byte) []byte { h := sha256.Sum256(b); return h[:] }

// Hash returns the SHA-256 of b.
func Hash(b []byte) []byte { return hash(b) }

// HashHex returns the lower-case hex SHA-256 of b.
func HashHex(b []byte) string { return hex.EncodeToString(hash(b)) }

// Marshaler is a generated message without map fields.
type Marshaler interface {
	proto.Message
	Marshal() ([]byte, error)
}

// SigningBytes is the domain, a zero byte, and the message in canonical
// protobuf. A client in any language reproduces it by writing fields in
// ascending number order and leaving out empty scalars, strings, bytes and
// lists, with two exceptions that are always written: an integer amount,
// which is its decimal text ("0" for zero), and an embedded message or coin,
// which is written with length zero when it is empty.
func SigningBytes(domain string, m Marshaler) ([]byte, error) {
	b, err := m.Marshal()
	if err != nil {
		return nil, err
	}
	return append(append([]byte(domain), 0), b...), nil
}

// DecodeCanonical decodes b into m and refuses any other encoding of the
// same message, unknown fields included. Claims and payloads are signed as
// bytes, so a second encoding would let one meaning have two hashes.
func DecodeCanonical(b []byte, m interface {
	Marshaler
	Unmarshal([]byte) error
}) error {
	if err := m.Unmarshal(b); err != nil {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "cannot decode %s: %v", proto.MessageName(m), err)
	}
	again, err := m.Marshal()
	if err != nil {
		return err
	}
	if !bytes.Equal(b, again) {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s is not in canonical encoding", proto.MessageName(m))
	}
	return nil
}

// VerifyEd25519 checks a 64-byte signature over the signing bytes.
func VerifyEd25519(publicKey, signingBytes, signature []byte) bool {
	return len(publicKey) == ed25519.PublicKeySize && len(signature) == ed25519.SignatureSize &&
		ed25519.Verify(publicKey, signingBytes, signature)
}

// VerifySecp256k1 checks a 64-byte low-s signature over the SHA-256 of the
// signing bytes.
func VerifySecp256k1(publicKey, signingBytes, signature []byte) bool {
	if len(publicKey) != secp256k1.PubKeySize || len(signature) != 64 {
		return false
	}
	return (&secp256k1.PubKey{Key: publicKey}).VerifySignature(signingBytes, signature)
}
