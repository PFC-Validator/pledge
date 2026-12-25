package x402

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/payments/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

const (
	maxBodyBytes   = 1 << 20
	minIdempotency = 16
	retryAfter     = 2
)

type chargeKey struct{}

// ChargeID returns the paid charge of a request that Service passed on. It is
// the same when a crash makes the service run a request again, so a handler
// with effects of its own can use it to have them once.
func ChargeID(ctx context.Context) string {
	id, _ := ctx.Value(chargeKey{}).(string)
	return id
}

// Service sells the requests that Resource answers.
type Service struct {
	ChainID string
	// BaseURL is how clients reach the service. What a request is for is
	// committed as BaseURL followed by its path and query.
	BaseURL string
	Payee   string
	// Key signs offers. The payee registers it with MsgSetOfferKey.
	Key   *secp256k1.PrivKey
	Price sdk.Coin
	// Intent is the registered type that pays.
	Intent intents.IntentType
	// OfferFor is how long a charge can be paid.
	OfferFor time.Duration
	// Facilitators are asked in this order until the chain has a receipt.
	Facilitators []Remote
	// Chain is a node the service trusts. The word of a facilitator is not
	// enough to hand out a result.
	Chain Reader
	// Wait is how long to wait for the receipt, and Poll how often to look.
	Wait, Poll time.Duration
	Results    Results
	Resource   http.Handler
	Now        func() time.Time

	// locks let one request at a time work on a charge.
	locks [256]sync.Mutex
}

func (s *Service) lock(chargeID string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(chargeID))
	return &s.locks[h.Sum32()%uint32(len(s.locks))]
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := readLimited(r.Body, maxBodyBytes)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	resource := ResourceHash(r.Method, s.BaseURL+r.URL.RequestURI(), body)
	if r.Header.Get(HeaderSignature) == "" {
		s.offer(w, r, resource)
		return
	}
	var p Payload
	if err := readHeader(r.Header, HeaderSignature, &p); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	msg, charge, err := p.Settlement(s.ChainID)
	if err == nil {
		err = s.checkOffer(p.Accepted, charge, resource)
	}
	if err == nil {
		err = p.checkDelivery(charge, msg.Doc.Principal)
	}
	if err != nil {
		s.refuse(w, Settlement{ErrorReason: reasonOf(err, ReasonPayload), ErrorMessage: err.Error()})
		return
	}
	// From here on the payer's money may move, so the work goes on when the
	// client hangs up.
	r = r.WithContext(context.WithoutCancel(r.Context()))
	r.Body, r.ContentLength = http.NoBody, int64(len(body))
	if len(body) > 0 {
		r.Body = readCloser{bytes.NewReader(body)}
	}
	s.deliver(w, r, p, msg.Doc.Principal, charge)
}

type readCloser struct{ *bytes.Reader }

func (readCloser) Close() error { return nil }

// offer answers with a new charge. Nothing is stored: the signature lets the
// service know its own charge again.
func (s *Service) offer(w http.ResponseWriter, r *http.Request, resource []byte) {
	id := rand.Text()
	if key := r.Header.Get(HeaderIdempotency); key != "" {
		if len(key) < minIdempotency {
			http.Error(w, fmt.Sprintf("%s needs at least %d characters that nobody can guess", HeaderIdempotency, minIdempotency), http.StatusBadRequest)
			return
		}
		id = pledgeway.HashHex([]byte("pledge.payments.x402.v1.IdempotencyKey\n" + key))
	}
	charge := types.Charge{
		ChainId: s.ChainID, Payee: s.Payee, Id: id, Scheme: types.SchemeExact, Denom: s.Price.Denom, Amount: s.Price.Amount,
		ResourceHash: resource, Expires: pledgeway.Deadline{UnixTime: s.Now().Add(s.OfferFor).Unix()},
	}
	signingBytes, err := charge.SigningBytes()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	signature, err := s.Key.Sign(signingBytes)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	required := Required{
		X402Version: Version, Error: HeaderSignature + " header is required", Resource: Resource{URL: s.BaseURL + r.URL.RequestURI()},
		Accepts: []Requirements{{
			Scheme: charge.Scheme, Network: Network(s.ChainID), Amount: charge.Amount.String(), Asset: charge.Denom, PayTo: charge.Payee,
			MaxTimeoutSeconds: int64(s.OfferFor / time.Second),
			Extra: Extra{
				PaymentFlow: FlowUpfront, ChargeID: id, ResourceHash: hex.EncodeToString(resource), Expires: charge.Expires.UnixTime,
				OfferSignature: signature, IntentType: s.Intent.Name, IntentVersion: s.Intent.Version, IntentSchema: hex.EncodeToString(s.Intent.SchemaHash),
			},
		}},
	}
	if err := setHeader(w.Header(), HeaderRequired, required); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusPaymentRequired, required)
}

// checkOffer requires that this service made the charge, for this request.
func (s *Service) checkOffer(r Requirements, charge types.Charge, resource []byte) error {
	b, err := charge.SigningBytes()
	if err != nil {
		return err
	}
	if charge.Payee != s.Payee || !pledgeway.VerifySecp256k1(s.Key.PubKey().Bytes(), b, r.Extra.OfferSignature) {
		return refuse(ReasonRequirements, "this service did not offer charge %s", charge.Id)
	}
	if !bytes.Equal(charge.ResourceHash, resource) {
		return refuse(ReasonRequirements, "charge %s is for another request", charge.Id)
	}
	return nil
}

// deliver returns the result of a paid charge: the stored one, or else a new
// one once the chain has the receipt. A crash at any point leaves either no
// payment, or a receipt from which a retry goes on, or the stored result.
func (s *Service) deliver(w http.ResponseWriter, r *http.Request, p Payload, payer string, charge types.Charge) {
	lock := s.lock(charge.Id)
	lock.Lock()
	defer lock.Unlock()
	result, err := s.Results.Get(charge.Id)
	if err != nil {
		http.Error(w, "the result cannot be read, try again", http.StatusInternalServerError)
		return
	}
	if result != nil && (result.Payer != payer || !bytes.Equal(result.ResourceHash, charge.ResourceHash)) {
		s.refuse(w, Settlement{ErrorReason: ReasonState, ErrorMessage: "the charge was paid by someone else or for another request"})
		return
	}
	if result == nil {
		payment, failure := s.pay(r.Context(), p, payer, charge)
		if payment == nil {
			s.refuse(w, failure)
			return
		}
		settlement, err := settled(*payment)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		out := &buffer{header: http.Header{}}
		s.Resource.ServeHTTP(out, r.WithContext(context.WithValue(r.Context(), chargeKey{}, charge.Id)))
		result = &Result{Payer: payer, ResourceHash: charge.ResourceHash, Settlement: settlement, Status: max(out.status, http.StatusOK), Header: out.header, Body: out.body.Bytes()}
		// A failure is not what was paid for, so a retry runs the request again.
		if result.Status < http.StatusInternalServerError {
			if err := s.Results.Put(charge.Id, *result); err != nil {
				http.Error(w, "the result cannot be stored, try again", http.StatusInternalServerError)
				return
			}
		}
	}
	maps.Copy(w.Header(), result.Header)
	if err := setHeader(w.Header(), HeaderResponse, result.Settlement); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(result.Status)
	_, _ = w.Write(result.Body)
}

// buffer holds a response until it is stored.
type buffer struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (b *buffer) Header() http.Header { return b.header }
func (b *buffer) WriteHeader(status int) {
	if b.status == 0 {
		b.status = status
	}
}
func (b *buffer) Write(p []byte) (int, error) {
	b.WriteHeader(http.StatusOK)
	return b.body.Write(p)
}

// pay returns the receipt of a charge that is paid, or lets the facilitators
// settle it. Asking a second one is safe, since the chain pays a charge once.
func (s *Service) pay(ctx context.Context, p Payload, payer string, charge types.Charge) (*types.Payment, Settlement) {
	payment, err := s.await(ctx, 0, payer, charge)
	if payment != nil {
		return payment, Settlement{}
	}
	if err != nil {
		return nil, Settlement{ErrorReason: reasonOf(err, ReasonSettle), ErrorMessage: err.Error()}
	}
	p.Payload.Delivery = nil
	req := FacilitatorRequest{X402Version: Version, Payload: p, Requirements: p.Accepted}
	failure := Settlement{ErrorReason: ReasonSettle, ErrorMessage: "there is no facilitator"}
	pending := ""
	for _, f := range s.Facilitators {
		answer, err := s.ask(ctx, f, req)
		if err != nil {
			answer = Settlement{ErrorReason: ReasonSettle, ErrorMessage: err.Error()}
		}
		wait := time.Duration(0)
		if answer.Success || answer.ErrorReason == ReasonPending {
			wait, pending = s.Wait, answer.Transaction
		}
		if payment, err = s.await(ctx, wait, payer, charge); payment != nil {
			return payment, Settlement{}
		}
		if err != nil {
			answer = Settlement{ErrorReason: reasonOf(err, ReasonSettle), ErrorMessage: err.Error()}
		}
		failure = Settlement{ErrorReason: cmp.Or(answer.ErrorReason, ReasonSettle), ErrorMessage: answer.ErrorMessage}
	}
	if pending != "" {
		return nil, Settlement{ErrorReason: ReasonPending, ErrorMessage: "this service's node has no receipt yet", Transaction: pending}
	}
	return nil, failure
}

func (s *Service) ask(ctx context.Context, f Remote, req FacilitatorRequest) (Settlement, error) {
	ctx, cancel := context.WithTimeout(ctx, s.Wait+callTimeout)
	defer cancel()
	return f.Settle(ctx, req)
}

// await looks for a receipt until the time is over, at least once. The price
// may have changed since the payer paid, so only the request must be the same.
// The chain let nobody pay less, because it knows the service's offer key.
func (s *Service) await(ctx context.Context, wait time.Duration, payer string, charge types.Charge) (*types.Payment, error) {
	ctx, cancel := context.WithTimeout(ctx, wait+callTimeout)
	defer cancel()
	for end := time.Now().Add(wait); ; time.Sleep(s.Poll) {
		payment, err := receiptFor(ctx, s.Chain, payer, charge, sameRequest)
		if payment != nil || reasonOf(err, "") != "" || !time.Now().Before(end) {
			return payment, err
		}
	}
}

func sameRequest(paid, asked types.Charge) bool {
	return bytes.Equal(paid.ResourceHash, asked.ResourceHash)
}

// refuse answers a payment that brought no receipt. When the reason may pass,
// the client is told to send the same payment again.
func (s *Service) refuse(w http.ResponseWriter, failure Settlement) {
	failure.Network = Network(s.ChainID)
	status := http.StatusPaymentRequired
	if failure.ErrorReason == ReasonPending || failure.ErrorReason == ReasonSettle {
		status = http.StatusServiceUnavailable
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	if err := setHeader(w.Header(), HeaderResponse, failure); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, status, failure)
}

// Check compares the service's settings with the chain. Without a registered
// offer key, anyone could spoil a charge by paying it on made-up terms.
func (s *Service) Check(ctx context.Context, n *Node) error {
	key, err := n.OfferKey(ctx, s.Payee)
	if err != nil {
		return err
	}
	if !bytes.Equal(key, s.Key.PubKey().Bytes()) {
		return fmt.Errorf("the offer key of %s on the chain is not %s: register it with set-offer-key", s.Payee, hex.EncodeToString(s.Key.PubKey().Bytes()))
	}
	if s.Intent, err = n.IntentType(ctx, s.Intent.Name, s.Intent.Version); err != nil {
		return err
	}
	if !bytes.Equal(s.Intent.SchemaHash, pledgeway.Hash([]byte(types.IntentSchema))) {
		return errors.New("the intent type is not one that settles charges")
	}
	return nil
}
