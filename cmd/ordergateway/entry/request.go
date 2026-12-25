// Package entry is the wire format of signed order entry: the requests that
// clients sign, the receipts that a gateway signs, and the proofs of a
// sequencing committee. A client needs nothing else to check a gateway.
package entry

import (
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	cryptocodec "github.com/cosmos/cosmos-sdk/crypto/codec"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"

	"github.com/terra-money/core/v2/cmd/marketreplica/feed"
	agents "github.com/terra-money/core/v2/x/agents/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	market "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// Codec knows the messages that are relayed.
var Codec = func() *codec.ProtoCodec {
	registry := codectypes.NewInterfaceRegistry()
	cryptocodec.RegisterInterfaces(registry)
	intents.RegisterInterfaces(registry)
	agents.RegisterInterfaces(registry)
	market.RegisterInterfaces(registry)
	topics.RegisterInterfaces(registry)
	return codec.NewProtoCodec(registry)
}()

// Kinds of requests. A signer's IDs are separate for each.
const (
	KindPlace  = "place"
	KindSettle = "settle"
	KindCancel = "cancel"
)

// SettleVersion is the version of SettleTerms.
const SettleVersion = 1

// Rules say what a venue takes.
type Rules struct {
	ChainID, Market string
	// Orders, Quotes and Accepts are the names of the venue's intent types.
	Orders, Quotes, Accepts []string
	// Matchers may ask for settlements. Everyone may when it is empty.
	Matchers []string
	// Certified means that a committee orders the regular queue. It takes
	// orders only, so settlements go to the trade queue. A settlement names
	// the exact result it is for and cannot jump ahead of anything.
	Certified bool
	// MaxBytes limits an encoded request.
	MaxBytes int
}

// Signed is what a checked request says, and who said it.
type Signed struct {
	Request Request
	Queue   Queue
	Kind    string
	Signer  string
	ID      string
	Digest  []byte
	// SignedDigest tells apart all requests that differ in what the chain gets
	// from the client. Two orders that differ in the mandate only have one
	// Digest. A signature's own bytes count for a cancel only, because they are
	// part of its transaction's hash.
	SignedDigest []byte
	Deadline     pledgeway.Deadline
	// Sequence is the account sequence that a cancel uses up.
	Sequence uint64
	// Order is the order a cancel is about.
	Order string
	// Latest is the last block that the signer accepts, or zero.
	Latest int64

	key           []byte
	chain, market string
}

// Key is what a request is found by. A signer uses each key for one request.
func (s Signed) Key() string { return s.Signer + "/" + s.Kind + "/" + s.ID }

// DigestHex is the digest in the form of an intent ID.
func (s Signed) DigestHex() string { return hex.EncodeToString(s.Digest) }

// Check decodes a request and verifies its signature and every bound field
// that can be verified without the chain.
func (r Rules) Check(raw []byte) (Signed, error) {
	if len(raw) == 0 || len(raw) > r.MaxBytes {
		return Signed{}, fmt.Errorf("a request has 1 to %d bytes", r.MaxBytes)
	}
	var q Request
	if err := pledgeway.DecodeCanonical(raw, &q); err != nil {
		return Signed{}, err
	}
	var s Signed
	var err error
	switch {
	case q.Place != nil && q.Settle == nil && q.Cancel == nil:
		s, err = r.place(q)
	case q.Settle != nil && q.Place == nil && q.Cancel == nil:
		s, err = r.settle(q)
	case q.Cancel != nil && q.Place == nil && q.Settle == nil:
		s, err = r.cancel(q)
	default:
		return Signed{}, errors.New("a request has exactly one of place, settle and cancel")
	}
	s.chain, s.market = r.ChainID, r.Market
	if err != nil || q.Latest == nil {
		return s, err
	}
	return r.latest(s)
}

// LatestVersion is the version of LatestTerms, and LatestDomain is what they
// are signed under.
const (
	LatestVersion = 1
	LatestDomain  = "pledge.ordergateway.v1.LatestTerms"
)

// SigningBytes is what a client signs to limit what a gateway can promise.
func (t LatestTerms) SigningBytes() ([]byte, error) {
	return pledgeway.SigningBytes(LatestDomain, &t)
}

func (r Rules) latest(s Signed) (Signed, error) {
	l := s.Request.Latest
	if l.Height <= 0 {
		return Signed{}, errors.New("the latest block needs a height")
	}
	signed, err := LatestTerms{Version: LatestVersion, ChainId: r.ChainID, Market: r.Market, Digest: s.Digest, Height: l.Height}.SigningBytes()
	if err != nil {
		return Signed{}, err
	}
	if _, err := signer(s.key, signed, l.Signature); err != nil {
		return Signed{}, fmt.Errorf("the latest block: %w", err)
	}
	s.Latest = l.Height
	return s, nil
}

func (r Rules) scope(chainID, market string) error {
	if chainID != r.ChainID {
		return fmt.Errorf("the request is for chain %.80q and not %s", chainID, r.ChainID)
	}
	if market != r.Market {
		return fmt.Errorf("the request is for market %.80q and not %s", market, r.Market)
	}
	return nil
}

// signer returns the address of a key that signed.
func signer(key, signed, signature []byte) (string, error) {
	if len(key) != secp256k1.PubKeySize {
		return "", fmt.Errorf("a public key has %d bytes", secp256k1.PubKeySize)
	}
	if !pledgeway.VerifySecp256k1(key, signed, signature) {
		return "", errors.New("the signature does not match the request")
	}
	return sdk.AccAddress((&secp256k1.PubKey{Key: key}).Address()).String(), nil
}

func (r Rules) place(q Request) (Signed, error) {
	p := q.Place
	if err := p.Doc.Validate(intents.Ceilings()); err != nil {
		return Signed{}, err
	}
	venue, queue, err := r.terms(p.Doc)
	if err != nil {
		return Signed{}, err
	}
	if err := r.scope(p.Doc.ChainId, venue); err != nil {
		return Signed{}, err
	}
	signed, id, err := p.Doc.SigningBytes()
	if err != nil {
		return Signed{}, err
	}
	if p.MandateId != "" {
		if err := pledgeway.ValidateID(p.MandateId, intents.Ceilings().MaxIdLength); err != nil {
			return Signed{}, err
		}
		if signed, err = (agents.DelegatedIntent{MandateId: p.MandateId, Doc: p.Doc}).SigningBytes(); err != nil {
			return Signed{}, err
		}
	}
	who, err := signer(p.PublicKey, signed, p.Signature)
	if err != nil {
		return Signed{}, err
	}
	if p.MandateId == "" && who != p.Doc.Principal {
		return Signed{}, fmt.Errorf("%s signed for %s without a mandate", who, p.Doc.Principal)
	}
	digest, err := hex.DecodeString(id)
	return Signed{Request: q, Queue: queue, Kind: KindPlace, Signer: who, ID: p.Doc.Nonce, Digest: digest, SignedDigest: pledgeway.Hash(signed), Deadline: p.Doc.Deadline, key: p.PublicKey}, err
}

// terms reads the payload of an intent. A quote and an acceptance name no
// market, and this gateway's is as good as any for them.
func (r Rules) terms(doc intents.IntentDoc) (venue string, queue Queue, err error) {
	has := func(names []string) bool {
		for _, n := range names {
			if n == doc.Type {
				return true
			}
		}
		return false
	}
	switch {
	case has(r.Orders):
		o, err := market.DecodeOrder(doc)
		return o.Market, Queue_QUEUE_REGULAR, err
	case has(r.Quotes):
		_, err = market.CheckQuote(doc, market.Ceilings())
	case has(r.Accepts):
		_, err = market.CheckAccept(doc, market.Ceilings())
	default:
		return "", 0, fmt.Errorf("the venue has no intent type %.80q", doc.Type)
	}
	return r.Market, Queue_QUEUE_TRADE, err
}

// SigningBytes is what a matcher signs.
func (t SettleTerms) SigningBytes() ([]byte, error) {
	return pledgeway.SigningBytes(pledgeway.OrderSettleDomain, &t)
}

func (r Rules) settle(q Request) (Signed, error) {
	t := q.Settle.Terms
	if err := r.scope(t.ChainId, t.Market); err != nil {
		return Signed{}, err
	}
	if err := errors.Join(pledgeway.ValidateID(t.Id, intents.Ceilings().MaxIdLength), t.Deadline.Validate()); err != nil {
		return Signed{}, err
	}
	batch, trade := t.Number > 0 && len(t.Digest) == 32, t.QuoteId != "" && t.AcceptId != ""
	queue := Queue_QUEUE_REGULAR
	switch {
	case t.Version != SettleVersion:
		return Signed{}, fmt.Errorf("version %d of the settlement terms is unknown", t.Version)
	case !t.Deadline.IsSet():
		return Signed{}, errors.New("a deadline is required")
	case batch && t.QuoteId == "" && t.AcceptId == "":
		if r.Certified {
			queue = Queue_QUEUE_TRADE
		}
	case trade && t.Number == 0 && len(t.Digest) == 0:
		if err := errors.Join(market.ValidateOrderID(t.QuoteId), market.ValidateOrderID(t.AcceptId)); err != nil {
			return Signed{}, err
		}
		queue = Queue_QUEUE_TRADE
	default:
		return Signed{}, errors.New("a settlement names a batch number and its digest, or a quote and its acceptance")
	}
	signed, err := t.SigningBytes()
	if err != nil {
		return Signed{}, err
	}
	who, err := signer(q.Settle.PublicKey, signed, q.Settle.Signature)
	if err != nil {
		return Signed{}, err
	}
	if who != t.Signer {
		return Signed{}, fmt.Errorf("%s signed for %.80q", who, t.Signer)
	}
	allowed := len(r.Matchers) == 0
	for _, m := range r.Matchers {
		allowed = allowed || m == who
	}
	if !allowed {
		return Signed{}, fmt.Errorf("%s is not a matcher of this venue", who)
	}
	digest := pledgeway.Hash(signed)
	return Signed{Request: q, Queue: queue, Kind: KindSettle, Signer: who, ID: t.Id, Digest: digest, SignedDigest: digest, Deadline: t.Deadline, key: q.Settle.PublicKey}, nil
}

func (r Rules) cancel(q Request) (Signed, error) {
	var raw txtypes.TxRaw
	if err := pledgeway.DecodeCanonical(q.Cancel.Tx, &raw); err != nil {
		return Signed{}, err
	}
	var body txtypes.TxBody
	if err := Codec.Unmarshal(raw.BodyBytes, &body); err != nil {
		return Signed{}, fmt.Errorf("the transaction's body: %w", err)
	}
	var auth txtypes.AuthInfo
	if err := Codec.Unmarshal(raw.AuthInfoBytes, &auth); err != nil {
		return Signed{}, fmt.Errorf("the transaction's auth info: %w", err)
	}
	if len(body.Messages) != 1 || len(auth.SignerInfos) != 1 || len(raw.Signatures) != 1 || auth.Fee == nil {
		return Signed{}, errors.New("a cancel is a transaction with one message, one signer and a fee")
	}
	m, ok := body.Messages[0].GetCachedValue().(*market.MsgCancelOrder)
	if !ok {
		return Signed{}, errors.New("a cancel has a MsgCancelOrder and nothing else")
	}
	if err := market.ValidateOrderID(m.OrderId); err != nil {
		return Signed{}, err
	}
	info := auth.SignerInfos[0]
	key, ok := info.PublicKey.GetCachedValue().(*secp256k1.PubKey)
	switch {
	case !ok:
		return Signed{}, errors.New("a cancel shows the principal's secp256k1 key")
	case info.ModeInfo.GetSingle() == nil || info.ModeInfo.GetSingle().Mode != signing.SignMode_SIGN_MODE_DIRECT:
		return Signed{}, errors.New("a cancel is signed in direct mode")
	case body.TimeoutHeight == 0 || body.TimeoutHeight > 1<<62:
		return Signed{}, errors.New("a cancel needs a timeout height")
	case body.Unordered || len(body.ExtensionOptions) > 0 || len(body.NonCriticalExtensionOptions) > 0:
		return Signed{}, errors.New("a cancel has no extensions and uses the account's sequence")
	case auth.Fee.Payer != "" && auth.Fee.Payer != m.Principal:
		return Signed{}, errors.New("a cancel is paid for by its principal")
	}
	signed, err := (&txtypes.SignDoc{
		BodyBytes: raw.BodyBytes, AuthInfoBytes: raw.AuthInfoBytes, ChainId: r.ChainID, AccountNumber: q.Cancel.AccountNumber,
	}).Marshal()
	if err != nil {
		return Signed{}, err
	}
	who, err := signer(key.Key, signed, raw.Signatures[0])
	if err != nil {
		return Signed{}, fmt.Errorf("on chain %s with account number %d: %w", r.ChainID, q.Cancel.AccountNumber, err)
	}
	if who != m.Principal {
		return Signed{}, fmt.Errorf("%s signed for %.80q", who, m.Principal)
	}
	digest := pledgeway.Hash(q.Cancel.Tx)
	return Signed{
		Request: q, Queue: Queue_QUEUE_CANCEL, Kind: KindCancel, Signer: who, ID: hex.EncodeToString(digest), Digest: digest, SignedDigest: digest,
		Deadline: pledgeway.Deadline{Height: int64(body.TimeoutHeight)}, Sequence: info.Sequence, Order: m.OrderId, key: key.Key,
	}, nil
}

// ToSequence is an order in the committee's format. The signature has a field
// of its own there, so the body leaves it out.
func ToSequence(raw []byte, s Signed) ([]byte, error) {
	if s.Kind != KindPlace || s.Queue != Queue_QUEUE_REGULAR {
		return nil, errors.New("only orders are put in sequence")
	}
	p := *s.Request.Place
	signature := p.Signature
	p.Signature = nil
	body, err := (&Request{Place: &p}).Marshal()
	if err != nil {
		return nil, err
	}
	o, err := market.DecodeOrder(p.Doc)
	if err != nil {
		return nil, err
	}
	return (&feed.Request{ChainId: p.Doc.ChainId, Market: o.Market, Kind: feed.Request_KIND_PLACE, OrderId: s.DigestHex(), Body: body, Signature: signature}).Marshal()
}

// FromSequence is the opposite of ToSequence, and checks the request.
func (r Rules) FromSequence(sequenced []byte) (raw []byte, s Signed, err error) {
	var q feed.Request
	if err := pledgeway.DecodeCanonical(sequenced, &q); err != nil {
		return nil, s, err
	}
	var body Request
	if err := pledgeway.DecodeCanonical(q.Body, &body); err != nil {
		return nil, s, err
	}
	if body.Place == nil || len(body.Place.Signature) > 0 {
		return nil, s, errors.New("the body is not an order without its signature")
	}
	body.Place.Signature = q.Signature
	if raw, err = body.Marshal(); err != nil {
		return nil, s, err
	}
	if s, err = r.Check(raw); err != nil {
		return nil, s, err
	}
	again, err := ToSequence(raw, s)
	if err == nil && string(again) != string(sequenced) {
		err = errors.New("the bound fields differ from the signed order")
	}
	return raw, s, err
}
