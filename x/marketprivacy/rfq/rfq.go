// Package rfq lets a taker ask chosen solvers for firm quotes without telling
// anyone else. Messages are signed by their sender's account and encrypted to
// the recipient with HPKE (RFC 9180: X25519, HKDF-SHA256, ChaCha20-Poly1305)
// from Go's standard library. Nothing here runs in consensus, and a trade
// settles in public like any other: only the asking is private.
package rfq

import (
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"

	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	intents "github.com/terra-money/core/v2/x/intents/types"
	marketexecution "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/marketprivacy/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

const (
	// MaxMessageBytes bounds an envelope's ciphertext.
	MaxMessageBytes = 32 << 10
	// MaxLifetime bounds how far ahead a message can expire. Whoever receives
	// messages remembers them that long to refuse a second delivery.
	MaxLifetime = 10 * time.Minute
)

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

// Signer is an account's secp256k1 key, or something that signs with it.
type Signer interface {
	PublicKey() []byte
	Sign(signingBytes []byte) ([]byte, error)
}

// KeySigner signs with a key in memory.
type KeySigner struct{ Key *secp256k1.PrivKey }

func (s KeySigner) PublicKey() []byte             { return s.Key.PubKey().Bytes() }
func (s KeySigner) Sign(b []byte) ([]byte, error) { return s.Key.Sign(b) }
func accountOf(publicKey []byte) string {
	return sdk.AccAddress((&secp256k1.PubKey{Key: publicKey}).Address()).String()
}

func verify(domain, account string, m pledgeway.Marshaler, publicKey, signature []byte) error {
	b, err := pledgeway.SigningBytes(domain, m)
	if err != nil {
		return err
	}
	if len(publicKey) != secp256k1.PubKeySize || accountOf(publicKey) != account || !pledgeway.VerifySecp256k1(publicKey, b, signature) {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "this is not signed by %.100q", account)
	}
	return nil
}

func sign(s Signer, domain string, m pledgeway.Marshaler) ([]byte, error) {
	b, err := pledgeway.SigningBytes(domain, m)
	if err != nil {
		return nil, err
	}
	return s.Sign(b)
}

// live checks a time limit.
func live(expires int64, now time.Time) error {
	if expires <= now.Unix() {
		return errorsmod.Wrap(pledgeway.ErrExpired, "the message")
	}
	if expires > now.Add(MaxLifetime).Unix() {
		return invalid("a message lives at most %s", MaxLifetime)
	}
	return nil
}

// Party is an account that sends and receives messages.
type Party struct {
	chainID, account string
	signer           Signer
	key              hpke.PrivateKey
	now              func() time.Time

	mu sync.Mutex
	// seen holds the hashes of delivered messages until they expire.
	seen map[string]int64
}

// NewParty makes an encryption key that lives as long as the party. Without a
// copy of it, nobody can read the messages later.
func NewParty(chainID string, signer Signer, now func() time.Time) (*Party, error) {
	key, err := hpke.DHKEM(ecdh.X25519()).GenerateKey()
	if err != nil {
		return nil, err
	}
	return &Party{chainID: chainID, account: accountOf(signer.PublicKey()), signer: signer, key: key, now: now, seen: map[string]int64{}}, nil
}

// Account is the party's address.
func (p *Party) Account() string { return p.account }

// Card is what others need to write to the party.
func (p *Party) Card(expires time.Time) (types.SignedRfqKeyCard, error) {
	card := types.RfqKeyCard{ChainId: p.chainID, Account: p.account, EncryptionKey: p.key.PublicKey().Bytes(), ExpiresUnixTime: expires.Unix()}
	signature, err := sign(p.signer, pledgeway.RfqKeyCardDomain, &card)
	return types.SignedRfqKeyCard{Card: card, PublicKey: p.signer.PublicKey(), Signature: signature}, err
}

// recipientKey checks a card. The caller has to know the account that it wants
// to write to from elsewhere: a valid card only proves whose it is.
func (p *Party) recipientKey(account string, c types.SignedRfqKeyCard) (hpke.PublicKey, error) {
	if c.Card.ChainId != p.chainID || c.Card.Account != account {
		return nil, invalid("the key card is not that of %.100q on %s", account, p.chainID)
	}
	if err := verify(pledgeway.RfqKeyCardDomain, account, &c.Card, c.PublicKey, c.Signature); err != nil {
		return nil, err
	}
	if c.Card.ExpiresUnixTime <= p.now().Unix() {
		return nil, errorsmod.Wrap(pledgeway.ErrExpired, "the key card")
	}
	return hpke.DHKEM(ecdh.X25519()).NewPublicKey(c.Card.EncryptionKey)
}

// info binds a ciphertext to its purpose, chain and recipient.
func info(chainID, recipient string) []byte {
	return []byte(pledgeway.RfqMessageDomain + "\x00" + chainID + "\x00" + recipient)
}

// Seal signs a message to the owner of a card and encrypts it. It fills in who
// sends it to whom.
func (p *Party) Seal(to string, card types.SignedRfqKeyCard, m types.RfqMessage) (types.RfqEnvelope, error) {
	fail := func(err error) (types.RfqEnvelope, error) { return types.RfqEnvelope{}, err }
	key, err := p.recipientKey(to, card)
	if err != nil {
		return fail(err)
	}
	m.ChainId, m.Sender, m.Recipient = p.chainID, p.account, to
	if err := p.check(m, p.now()); err != nil {
		return fail(err)
	}
	signature, err := sign(p.signer, pledgeway.RfqMessageDomain, &m)
	if err != nil {
		return fail(err)
	}
	plain, err := (&types.SignedRfqMessage{Message: m, PublicKey: p.signer.PublicKey(), Signature: signature}).Marshal()
	if err != nil {
		return fail(err)
	}
	sealed, err := hpke.Seal(key, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), info(p.chainID, to), plain)
	if err != nil {
		return fail(err)
	}
	if len(sealed) > MaxMessageBytes {
		return fail(errorsmod.Wrapf(pledgeway.ErrLimit, "a message has at most %d bytes", MaxMessageBytes))
	}
	return types.RfqEnvelope{Recipient: to, ExpiresUnixTime: m.ExpiresUnixTime, Ciphertext: sealed}, nil
}

func (p *Party) check(m types.RfqMessage, now time.Time) error {
	if m.ChainId != p.chainID {
		return invalid("the message is for chain %.80q", m.ChainId)
	}
	if err := pledgeway.ValidateID(m.RequestId, 64); err != nil {
		return err
	}
	if m.Body == nil {
		return invalid("the message is empty")
	}
	return live(m.ExpiresUnixTime, now)
}

// Open decrypts and checks a message for the party. The same message again is
// refused, whoever delivers it.
func (p *Party) Open(e types.RfqEnvelope) (types.RfqMessage, error) {
	fail := func(err error) (types.RfqMessage, error) { return types.RfqMessage{}, err }
	if len(e.Ciphertext) > MaxMessageBytes {
		return fail(errorsmod.Wrap(pledgeway.ErrLimit, "the message"))
	}
	plain, err := hpke.Open(p.key, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), info(p.chainID, p.account), e.Ciphertext)
	if err != nil {
		return fail(errorsmod.Wrap(pledgeway.ErrUnauthorized, "the message is not for this key or was changed"))
	}
	var s types.SignedRfqMessage
	if err := pledgeway.DecodeCanonical(plain, &s); err != nil {
		return fail(err)
	}
	m, now := s.Message, p.now()
	if m.Recipient != p.account {
		return fail(errorsmod.Wrapf(pledgeway.ErrUnauthorized, "the message was written to %.100q", m.Recipient))
	}
	if err := verify(pledgeway.RfqMessageDomain, m.Sender, &m, s.PublicKey, s.Signature); err != nil {
		return fail(err)
	}
	if err := p.check(m, now); err != nil {
		return fail(err)
	}
	b, err := m.Marshal()
	if err != nil {
		return fail(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for hash, expires := range p.seen {
		if expires <= now.Unix() {
			delete(p.seen, hash)
		}
	}
	// The hash of what was signed: a copy that is encrypted again is the same.
	hash := pledgeway.HashHex(b)
	if _, again := p.seen[hash]; again {
		return fail(errorsmod.Wrap(pledgeway.ErrConflict, "the message was delivered before"))
	}
	p.seen[hash] = m.ExpiresUnixTime
	return m, nil
}

// NewRequestID returns a random name for a request.
func NewRequestID() (string, error) {
	b := make([]byte, 16)
	_, err := rand.Read(b)
	return hex.EncodeToString(b), err
}

// Request is a taker's question to one solver.
func (p *Party) Request(id string, input sdk.Coin, outputDenom string, expires time.Time) (types.RfqMessage, error) {
	card, err := p.Card(expires)
	return types.RfqMessage{RequestId: id, ExpiresUnixTime: expires.Unix(), Body: &types.RfqMessage_Request{Request: &types.RfqRequest{
		InputDenom: input.Denom, InputAmount: input.Amount, OutputDenom: outputDenom, ReplyCard: card,
	}}}, err
}

// Answer is a solver's quote for a request: an intent it has signed.
func Answer(request types.RfqMessage, doc intents.IntentDoc, publicKey, signature []byte) types.RfqMessage {
	return types.RfqMessage{RequestId: request.RequestId, ExpiresUnixTime: request.ExpiresUnixTime, Body: &types.RfqMessage_Quote{
		Quote: &types.RfqQuote{Doc: doc, PublicKey: publicKey, Signature: signature},
	}}
}

// Decline is a solver's answer without a quote.
func Decline(request types.RfqMessage) types.RfqMessage {
	return types.RfqMessage{RequestId: request.RequestId, ExpiresUnixTime: request.ExpiresUnixTime, Body: &types.RfqMessage_Decline{Decline: &types.RfqDecline{}}}
}

// CheckQuote compares a solver's answer with the taker's request and returns
// what the solver gives. It says nothing about the solver's funds: the chain
// checks those when the quote is submitted and again when it is settled.
func CheckQuote(request, answer types.RfqMessage) (sdk.Coin, error) {
	r, q := request.GetRequest(), answer.GetQuote()
	if r == nil || q == nil || answer.RequestId != request.RequestId {
		return sdk.Coin{}, invalid("this does not answer request %s", request.RequestId)
	}
	if q.Doc.Principal != answer.Sender || q.Doc.ChainId != answer.ChainId {
		return sdk.Coin{}, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "the quote is not by %s", answer.Sender)
	}
	if err := verify(pledgeway.IntentDomain, q.Doc.Principal, &q.Doc, q.PublicKey, q.Signature); err != nil {
		return sdk.Coin{}, err
	}
	terms, err := marketexecution.CheckQuote(q.Doc, marketexecution.Ceilings())
	if err != nil {
		return sdk.Coin{}, err
	}
	switch {
	case terms.Input.Denom != r.InputDenom || !terms.Input.Amount.Equal(r.InputAmount) || q.Doc.Denom != r.OutputDenom:
		return sdk.Coin{}, invalid("the quote is for another trade")
	case terms.Taker != "" && terms.Taker != answer.Recipient:
		return sdk.Coin{}, invalid("the quote is for another taker")
	}
	return sdk.Coin{Denom: q.Doc.Denom, Amount: q.Doc.Quantity}, nil
}
