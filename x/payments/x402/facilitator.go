package x402

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/payments/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// Chain is what a facilitator needs of a node. Node implements it.
type Chain interface {
	Reader
	Verify(ctx context.Context, msg types.MsgSettlePayment) (*types.QueryVerifyPaymentResponse, error)
	Send(ctx context.Context, msg types.MsgSettlePayment) (hash string, err error)
	Result(ctx context.Context, hash string) (done bool, err error)
	Address() string
}

// callTimeout bounds what is not waiting for a block.
const callTimeout = 20 * time.Second

// Reader finds committed receipts.
type Reader interface {
	Payment(ctx context.Context, payee, chargeID string) (*types.Payment, error)
}

// Facilitator checks payments and brings them to the chain at its own cost. It
// has no authority over them: the payer signed the terms, and any other
// facilitator, or the payer alone, can settle the same payment.
type Facilitator struct {
	ChainID string
	Chain   Chain
	// Wait is how long to wait for a block, and Poll how often to look.
	Wait, Poll time.Duration
}

// Handler serves /verify, /settle and /supported.
func (f *Facilitator) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /verify", func(w http.ResponseWriter, r *http.Request) {
		if req, ok := readRequest(w, r); ok {
			writeJSON(w, http.StatusOK, f.Verify(r.Context(), req))
		}
	})
	mux.HandleFunc("POST /settle", func(w http.ResponseWriter, r *http.Request) {
		if req, ok := readRequest(w, r); ok {
			// Someone who hangs up has not taken the payment back.
			writeJSON(w, http.StatusOK, f.Settle(context.WithoutCancel(r.Context()), req))
		}
	})
	mux.HandleFunc("GET /supported", func(w http.ResponseWriter, _ *http.Request) {
		network := Network(f.ChainID)
		writeJSON(w, http.StatusOK, map[string]any{
			"kinds":      []any{map[string]any{"x402Version": Version, "scheme": types.SchemeExact, "network": network}},
			"extensions": []string{ExtensionReceipt},
			"signers":    map[string][]string{network: {f.Chain.Address()}},
		})
	})
	return mux
}

func readRequest(w http.ResponseWriter, r *http.Request) (FacilitatorRequest, bool) {
	var req FacilitatorRequest
	b, err := readLimited(r.Body, maxMessageBytes)
	if err == nil {
		err = json.Unmarshal(b, &req)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return req, false
	}
	return req, true
}

// settlement checks a request's form.
func (f *Facilitator) settlement(req FacilitatorRequest) (types.MsgSettlePayment, types.Charge, error) {
	msg, charge, err := req.Payload.Settlement(f.ChainID)
	if err != nil {
		return msg, charge, err
	}
	required, err := req.Requirements.Charge(f.ChainID)
	if err != nil {
		return msg, charge, err
	}
	if req.X402Version != Version {
		return msg, charge, refuse(ReasonVersion, "x402 version %d is not supported", req.X402Version)
	}
	if !required.SameTerms(charge) {
		return msg, charge, refuse(ReasonRequirements, "the payment is for other requirements")
	}
	return msg, charge, nil
}

// Verify tells whether a payment would settle now.
func (f *Facilitator) Verify(ctx context.Context, req FacilitatorRequest) Verification {
	msg, _, err := f.settlement(req)
	if err == nil {
		err = f.preflight(ctx, msg)
	}
	if err != nil {
		return Verification{InvalidReason: reasonOf(err, ReasonVerify), InvalidMessage: err.Error(), Payer: msg.Doc.Principal}
	}
	return Verification{IsValid: true, Payer: msg.Doc.Principal}
}

func (f *Facilitator) preflight(ctx context.Context, msg types.MsgSettlePayment) error {
	msg.Submitter = f.Chain.Address()
	res, err := f.Chain.Verify(ctx, msg)
	if err != nil {
		return err
	}
	if !res.Valid {
		return chainRefusal(errorsmod.ABCIError(res.Codespace, res.Code, res.Message))
	}
	return nil
}

// chainRefusal gives a refusal of the chain its x402 reason.
func chainRefusal(err error) error {
	reason := ReasonState
	switch {
	case errors.Is(err, pledgeway.ErrInsufficient):
		reason = ReasonFunds
	case errors.Is(err, pledgeway.ErrUnauthorized), errors.Is(err, pledgeway.ErrExpired), errors.Is(err, sdkerrors.ErrInvalidRequest):
		reason = ReasonPayload
	}
	return &refusal{reason, err}
}

// Settle pays and waits for the receipt. Asked again, it returns the first
// receipt with its transaction, whoever sent that.
func (f *Facilitator) Settle(ctx context.Context, req FacilitatorRequest) Settlement {
	msg, charge, err := f.settlement(req)
	hash := ""
	if err == nil {
		ctx, cancel := context.WithTimeout(ctx, f.Wait+callTimeout)
		defer cancel()
		var payment *types.Payment
		payment, hash, err = f.settle(ctx, msg, charge)
		if err == nil {
			var s Settlement
			if s, err = settled(*payment); err == nil {
				return s
			}
		}
	}
	return Settlement{ErrorReason: reasonOf(err, ReasonSettle), ErrorMessage: err.Error(), Payer: msg.Doc.Principal, Transaction: hash, Network: Network(f.ChainID)}
}

func (f *Facilitator) settle(ctx context.Context, msg types.MsgSettlePayment, charge types.Charge) (*types.Payment, string, error) {
	if payment, err := receiptFor(ctx, f.Chain, msg.Doc.Principal, charge, types.Charge.SameTerms); payment != nil || err != nil {
		return payment, "", err
	}
	if err := f.preflight(ctx, msg); err != nil {
		return nil, "", err
	}
	hash, err := f.Chain.Send(ctx, msg)
	if err != nil && !errors.Is(err, errUnknownOutcome) {
		// Another facilitator may have been faster.
		if payment, e := receiptFor(ctx, f.Chain, msg.Doc.Principal, charge, types.Charge.SameTerms); payment != nil || e != nil {
			return payment, "", e
		}
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, f.Wait)
	defer cancel()
	for {
		// The transaction's outcome is read before the receipt, so that a
		// failure is only believed when no receipt came of it.
		done, failed := f.Chain.Result(ctx, hash)
		payment, err := receiptFor(ctx, f.Chain, msg.Doc.Principal, charge, types.Charge.SameTerms)
		if payment != nil {
			return payment, hash, nil
		}
		if reasonOf(err, "") != "" {
			return nil, hash, err
		}
		if err == nil && done && failed != nil {
			return nil, hash, chainRefusal(failed)
		}
		select {
		case <-ctx.Done():
			return nil, hash, refuse(ReasonPending, "transaction %s is not known to be in a block yet", hash)
		case <-time.After(f.Poll):
		}
	}
}

// receiptFor returns the receipt of a charge, or nil when it is unpaid. It
// refuses a charge that someone else paid, or that is not the same.
func receiptFor(ctx context.Context, chain Reader, payer string, charge types.Charge, same func(paid, asked types.Charge) bool) (*types.Payment, error) {
	payment, err := chain.Payment(ctx, charge.Payee, charge.Id)
	if err != nil || payment == nil {
		return nil, err
	}
	if payment.Payer != payer || !same(payment.Charge, charge) {
		return nil, refuse(ReasonState, "charge %s was paid by someone else or on other terms", charge.Id)
	}
	return payment, nil
}

// Remote is a facilitator at a URL.
type Remote struct {
	URL  string
	HTTP *http.Client
}

// Settle asks the facilitator to settle. An error means that nothing is known
// about the outcome.
func (r Remote) Settle(ctx context.Context, req FacilitatorRequest) (Settlement, error) {
	var s Settlement
	b, err := json.Marshal(req)
	if err != nil {
		return s, err
	}
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, r.URL+"/settle", bytes.NewReader(b))
	if err != nil {
		return s, err
	}
	call.Header.Set("Content-Type", "application/json")
	res, err := noRedirect(r.HTTP).Do(call)
	if err != nil {
		return s, err
	}
	defer res.Body.Close()
	if b, err = readLimited(res.Body, maxMessageBytes); err != nil {
		return s, err
	}
	if res.StatusCode != http.StatusOK {
		return s, fmt.Errorf("the facilitator answered %s", res.Status)
	}
	return s, json.Unmarshal(b, &s)
}
