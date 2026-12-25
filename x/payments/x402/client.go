package x402

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/payments/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// Client pays for requests from a reservation in its vault.
type Client struct {
	ChainID string
	Key     *secp256k1.PrivKey
	// Vault and Reservation hold the payer's budget for the payee.
	Vault, Reservation string
	// Max is the most a single request may cost.
	Max  sdk.Coin
	HTTP *http.Client
	// Attempts is how often a payment is sent before the client gives up.
	Attempts int
	Now      func() time.Time
}

// Response is the answer to a request.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
	// Settlement is set when the request was paid or payment was refused.
	Settlement *Settlement
}

// ErrUnknown means that a request may have been paid, although no answer
// came. The same request with the same idempotency key gets its result.
var ErrUnknown = errors.New("the payment's outcome is unknown, send the same request with the same idempotency key again")

// Do sends a request and pays for it when asked to. A later call with the same
// request and key, also from another process, never pays a second time. The
// key must have at least 16 characters that nobody can guess.
func (c *Client) Do(ctx context.Context, method, url string, body []byte, idempotencyKey string) (*Response, error) {
	res, err := c.send(ctx, method, url, body, idempotencyKey, nil)
	if err != nil || res.Status != http.StatusPaymentRequired {
		return res, err
	}
	var required Required
	if err := readHeader(res.Header, HeaderRequired, &required); err != nil {
		return nil, err
	}
	payload, err := c.Authorize(required, ResourceHash(method, url, body))
	if err != nil {
		return nil, err
	}
	// The same authorization is sent each time.
	for attempt := 1; ; attempt++ {
		res, err = c.send(ctx, method, url, body, idempotencyKey, payload)
		pause := time.Second
		if err == nil {
			after, e := strconv.Atoi(res.Header.Get("Retry-After"))
			if res.Status < http.StatusInternalServerError {
				return res, nil
			}
			if e == nil && after >= 0 {
				pause = time.Duration(min(after, 30)) * time.Second
			}
			err = fmt.Errorf("the service answered %d", res.Status)
		}
		if attempt >= c.Attempts {
			return nil, fmt.Errorf("%w: %w", ErrUnknown, err)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: %w", ErrUnknown, ctx.Err())
		case <-time.After(pause):
		}
	}
}

func (c *Client) send(ctx context.Context, method, url string, body []byte, idempotencyKey string, p *Payload) (*Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set(HeaderIdempotency, idempotencyKey)
	if p != nil {
		if err := setHeader(req.Header, HeaderSignature, p); err != nil {
			return nil, err
		}
	}
	answer, err := noRedirect(c.HTTP).Do(req)
	if err != nil {
		return nil, err
	}
	defer answer.Body.Close()
	res := &Response{Status: answer.StatusCode, Header: answer.Header}
	if res.Body, err = io.ReadAll(answer.Body); err != nil {
		return nil, err
	}
	if answer.Header.Get(HeaderResponse) != "" {
		res.Settlement = &Settlement{}
		if err := readHeader(answer.Header, HeaderResponse, res.Settlement); err != nil {
			return nil, err
		}
	}
	return res, nil
}

// Authorize signs a payment for the first acceptable requirements. It refuses
// a price above Max and a charge for anything but the given request.
func (c *Client) Authorize(required Required, resource []byte) (*Payload, error) {
	if required.X402Version != Version {
		return nil, refuse(ReasonVersion, "x402 version %d is not supported", required.X402Version)
	}
	reason := errors.New("the service accepts no payment")
	for _, r := range required.Accepts {
		charge, err := r.Charge(c.ChainID)
		switch {
		case err != nil:
			reason = err
		case charge.Denom != c.Max.Denom || charge.Amount.GT(c.Max.Amount):
			reason = fmt.Errorf("the price of %s%s is above the limit of %s", charge.Amount, charge.Denom, c.Max)
		case !bytes.Equal(charge.ResourceHash, resource):
			reason = errors.New("the charge is for another request")
		default:
			return c.sign(required, r, charge)
		}
	}
	return nil, reason
}

func (c *Client) sign(required Required, r Requirements, charge types.Charge) (*Payload, error) {
	schema, err := hex.DecodeString(r.Extra.IntentSchema)
	if err != nil {
		return nil, err
	}
	terms, err := (&types.SettlePayload{Charge: charge, Vault: c.Vault, Reservation: c.Reservation, OfferSignature: r.Extra.OfferSignature}).Marshal()
	if err != nil {
		return nil, err
	}
	deadline := charge.Expires.UnixTime
	if r.MaxTimeoutSeconds > 0 {
		deadline = min(deadline, c.Now().Unix()+r.MaxTimeoutSeconds)
	}
	doc := intents.IntentDoc{
		ChainId: c.ChainID, Type: r.Extra.IntentType, TypeVersion: r.Extra.IntentVersion, SchemaHash: schema,
		Principal: sdk.AccAddress(c.Key.PubKey().Address()).String(), Nonce: "x402-" + rand.Text(),
		Deadline: pledgeway.Deadline{UnixTime: deadline}, Denom: charge.Denom, Quantity: charge.Amount, Payload: terms,
	}
	signingBytes, _, err := doc.SigningBytes()
	if err != nil {
		return nil, err
	}
	delivery, err := pledgeway.SigningBytes(pledgeway.DeliveryDomain, &charge)
	if err != nil {
		return nil, err
	}
	p := &Payload{X402Version: Version, Resource: &required.Resource, Accepted: r, Payload: Authorization{PublicKey: c.Key.PubKey().Bytes()}}
	if p.Payload.Intent, err = doc.Marshal(); err != nil {
		return nil, err
	}
	if p.Payload.Signature, err = c.Key.Sign(signingBytes); err != nil {
		return nil, err
	}
	p.Payload.Delivery, err = c.Key.Sign(delivery)
	return p, err
}
