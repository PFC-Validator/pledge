// Package x402 lets a service sell HTTP resources for payments in x/payments.
//
// It follows x402 protocol version 2 (specification v2.0 of 2025-12-09, HTTP
// transport v2, scheme "exact" v1.3 of 2026-10-26) as published at
// github.com/x402-foundation/x402, commit
// 263719706042a1472d96b04ff0bc202bf4c60035. That repository has no binding of
// "exact" for Cosmos chains. The one here, which is the content of "extra" and
// "payload", is this project's own.
//
// The service settles before it runs the request (payment flow "upfront"),
// believes only the receipt its own node has, and keeps each result, so that a
// retry of a paid request gets that result and costs nothing.
package x402

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/payments/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

const (
	// Version is the x402 protocol version.
	Version = 2
	// FlowUpfront means that payment is settled before the request runs.
	FlowUpfront = "upfront"

	HeaderRequired  = "PAYMENT-REQUIRED"
	HeaderSignature = "PAYMENT-SIGNATURE"
	HeaderResponse  = "PAYMENT-RESPONSE"
	// HeaderIdempotency is chosen by the client, before it knows a price. The
	// same key always gets the same charge.
	HeaderIdempotency = "Idempotency-Key"

	// ExtensionReceipt holds a Receipt in a SettlementResponse.
	ExtensionReceipt = "pledge-receipt"

	maxHeaderBytes  = 32 << 10
	maxMessageBytes = 64 << 10
)

// Reasons of x402 for a refusal.
const (
	ReasonFunds        = "insufficient_funds"
	ReasonNetwork      = "invalid_network"
	ReasonPayload      = "invalid_payload"
	ReasonRequirements = "invalid_payment_requirements"
	ReasonScheme       = "unsupported_scheme"
	ReasonVersion      = "invalid_x402_version"
	ReasonState        = "invalid_transaction_state"
	ReasonVerify       = "unexpected_verify_error"
	ReasonSettle       = "unexpected_settle_error"
	// ReasonPending means that the outcome is not known yet.
	ReasonPending = "settlement_pending"
)

// Resource describes what is sold.
type Resource struct {
	URL         string `json:"url"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// Extra is this binding's part of the requirements: the rest of the charge,
// the service's signature over it, and the intent type that pays it.
type Extra struct {
	PaymentFlow    string `json:"paymentFlow"`
	ChargeID       string `json:"chargeId"`
	ResourceHash   string `json:"resourceHash"`
	Expires        int64  `json:"expires"`
	OfferSignature []byte `json:"offerSignature"`
	IntentType     string `json:"intentType"`
	IntentVersion  uint32 `json:"intentVersion"`
	IntentSchema   string `json:"intentSchemaHash"`
	// Splits is an option of "exact" that this binding does not support.
	Splits json.RawMessage `json:"splits,omitempty"`
}

// Requirements is a PaymentRequirements object.
type Requirements struct {
	Scheme            string `json:"scheme"`
	Network           string `json:"network"`
	Amount            string `json:"amount"`
	Asset             string `json:"asset"`
	PayTo             string `json:"payTo"`
	MaxTimeoutSeconds int64  `json:"maxTimeoutSeconds"`
	Extra             Extra  `json:"extra"`
}

// Required is a PaymentRequired object.
type Required struct {
	X402Version int                        `json:"x402Version"`
	Error       string                     `json:"error,omitempty"`
	Resource    Resource                   `json:"resource"`
	Accepts     []Requirements             `json:"accepts"`
	Extensions  map[string]json.RawMessage `json:"extensions,omitempty"`
}

// Authorization is this binding's payload.
type Authorization struct {
	// Intent is the canonical protobuf of the payer's intent.
	Intent    []byte `json:"intent"`
	PublicKey []byte `json:"publicKey"`
	Signature []byte `json:"signature"`
	// Delivery is the payer's signature over the charge under its own domain.
	// Settlements are public, so without it anyone could copy one from the
	// chain and collect the result. Only the service ever gets it.
	Delivery []byte `json:"delivery,omitempty"`
}

// Payload is a PaymentPayload object.
type Payload struct {
	X402Version int                        `json:"x402Version"`
	Resource    *Resource                  `json:"resource,omitempty"`
	Accepted    Requirements               `json:"accepted"`
	Payload     Authorization              `json:"payload"`
	Extensions  map[string]json.RawMessage `json:"extensions,omitempty"`
}

// Receipt tells where the chain keeps the receipt. Package receipt proves it.
type Receipt struct {
	Payee         string `json:"payee"`
	ChargeID      string `json:"chargeId"`
	Authorization string `json:"authorization"`
	Height        int64  `json:"height"`
}

// Settlement is a SettlementResponse object.
type Settlement struct {
	Success      bool                       `json:"success"`
	ErrorReason  string                     `json:"errorReason,omitempty"`
	ErrorMessage string                     `json:"errorMessage,omitempty"`
	Payer        string                     `json:"payer,omitempty"`
	Transaction  string                     `json:"transaction"`
	Network      string                     `json:"network"`
	Amount       string                     `json:"amount,omitempty"`
	Extensions   map[string]json.RawMessage `json:"extensions,omitempty"`
}

// Verification is a VerifyResponse object.
type Verification struct {
	IsValid        bool   `json:"isValid"`
	InvalidReason  string `json:"invalidReason,omitempty"`
	InvalidMessage string `json:"invalidMessage,omitempty"`
	Payer          string `json:"payer,omitempty"`
}

// FacilitatorRequest is the body of /verify and /settle.
type FacilitatorRequest struct {
	X402Version  int          `json:"x402Version"`
	Payload      Payload      `json:"paymentPayload"`
	Requirements Requirements `json:"paymentRequirements"`
}

// refusal is an error with an x402 reason.
type refusal struct {
	reason string
	err    error
}

func (r *refusal) Error() string { return r.err.Error() }
func (r *refusal) Unwrap() error { return r.err }

func refuse(reason, format string, args ...any) error {
	return &refusal{reason, fmt.Errorf(format, args...)}
}

func reasonOf(err error, otherwise string) string {
	var r *refusal
	if errors.As(err, &r) {
		return r.reason
	}
	return otherwise
}

var caip2 = regexp.MustCompile(`^[-a-zA-Z0-9]{1,32}$`)

// Network is the CAIP-2 name of a Cosmos chain.
func Network(chainID string) string {
	if caip2.MatchString(chainID) && !strings.HasPrefix(chainID, "hashed-") {
		return "cosmos:" + chainID
	}
	return "cosmos:hashed-" + pledgeway.HashHex([]byte(chainID))[:16]
}

// ResourceHash commits a charge to one request.
func ResourceHash(method, url string, body []byte) []byte {
	return pledgeway.Hash(fmt.Appendf(nil, "pledge.payments.x402.v1.Resource\n%s\n%s\n%x\n", method, url, sha256.Sum256(body)))
}

// Charge returns the charge that the requirements describe.
func (r Requirements) Charge(chainID string) (types.Charge, error) {
	var c types.Charge
	switch {
	case r.Scheme != types.SchemeExact:
		return c, refuse(ReasonScheme, "scheme %.80q is not supported", r.Scheme)
	case r.Network != Network(chainID):
		return c, refuse(ReasonNetwork, "network %.80q is not %s", r.Network, Network(chainID))
	case r.Extra.PaymentFlow != FlowUpfront || len(r.Extra.Splits) != 0:
		return c, refuse(ReasonRequirements, "only the upfront flow without splits is supported")
	}
	amount, ok := sdkmath.NewIntFromString(r.Amount)
	if !ok || amount.String() != r.Amount {
		return c, refuse(ReasonRequirements, "amount %.80q is not a whole number", r.Amount)
	}
	resource, err := hex.DecodeString(r.Extra.ResourceHash)
	if err != nil {
		return c, refuse(ReasonRequirements, "resourceHash: %w", err)
	}
	c = types.Charge{
		ChainId: chainID, Payee: r.PayTo, Id: r.Extra.ChargeID, Scheme: r.Scheme, Denom: r.Asset, Amount: amount,
		ResourceHash: resource, Expires: pledgeway.Deadline{UnixTime: r.Extra.Expires},
	}
	if err := c.Validate(types.Ceilings()); err != nil {
		return c, refuse(ReasonRequirements, "%w", err)
	}
	return c, nil
}

// Settlement checks that the payer authorized exactly the accepted charge and
// returns the message that pays it. It does not check the payer's signature,
// which is the chain's part, because the chain may know the intent already.
func (p Payload) Settlement(chainID string) (types.MsgSettlePayment, types.Charge, error) {
	var msg types.MsgSettlePayment
	if p.X402Version != Version {
		return msg, types.Charge{}, refuse(ReasonVersion, "x402 version %d is not supported", p.X402Version)
	}
	charge, err := p.Accepted.Charge(chainID)
	if err != nil {
		return msg, charge, err
	}
	var doc intents.IntentDoc
	if err := pledgeway.DecodeCanonical(p.Payload.Intent, &doc); err != nil {
		return msg, charge, refuse(ReasonPayload, "intent: %w", err)
	}
	terms, err := types.Terms(doc, types.Ceilings())
	if err != nil {
		return msg, charge, refuse(ReasonPayload, "intent: %w", err)
	}
	if !terms.Charge.SameTerms(charge) || terms.Charge.Expires != charge.Expires || !bytes.Equal(terms.OfferSignature, p.Accepted.Extra.OfferSignature) {
		return msg, charge, refuse(ReasonPayload, "the intent does not pay the accepted charge")
	}
	return types.MsgSettlePayment{Doc: doc, PublicKey: p.Payload.PublicKey, Signature: p.Payload.Signature}, charge, nil
}

// checkDelivery requires that the payer of the intent asks for the result.
func (p Payload) checkDelivery(charge types.Charge, payer string) error {
	b, err := pledgeway.SigningBytes(pledgeway.DeliveryDomain, &charge)
	if err != nil {
		return err
	}
	if len(p.Payload.PublicKey) != secp256k1.PubKeySize ||
		sdk.AccAddress((&secp256k1.PubKey{Key: p.Payload.PublicKey}).Address()).String() != payer ||
		!pledgeway.VerifySecp256k1(p.Payload.PublicKey, b, p.Payload.Delivery) {
		return refuse(ReasonPayload, "the request is not signed by %s", payer)
	}
	return nil
}

// settled describes a receipt.
func settled(p types.Payment) (Settlement, error) {
	receipt, err := json.Marshal(Receipt{Payee: p.Charge.Payee, ChargeID: p.Charge.Id, Authorization: p.Authorization, Height: p.Effect.Height})
	return Settlement{
		Success: true, Payer: p.Payer, Transaction: p.Effect.TxHash, Network: Network(p.Charge.ChainId), Amount: p.Charge.Amount.String(),
		Extensions: map[string]json.RawMessage{ExtensionReceipt: receipt},
	}, err
}

// setHeader writes a value as the HTTP transport does, in base64 JSON.
func setHeader(h http.Header, name string, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	h.Set(name, base64.StdEncoding.EncodeToString(b))
	return nil
}

func readHeader(h http.Header, name string, into any) error {
	v := h.Get(name)
	if len(v) > maxHeaderBytes {
		return fmt.Errorf("%s is longer than %d bytes", name, maxHeaderBytes)
	}
	b, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := json.Unmarshal(b, into); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// readLimited reads all of r, or fails when it is longer than limit.
func readLimited(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = errors.New("more than " + strconv.FormatInt(limit, 10) + " bytes")
	}
	return b, err
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// noRedirect returns a client that never follows a redirect, which would take
// a payment to an address nobody chose.
func noRedirect(c *http.Client) *http.Client {
	own := http.Client{}
	if c != nil {
		own = *c
	}
	own.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &own
}
