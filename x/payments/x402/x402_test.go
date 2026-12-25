package x402_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/payments/internal/chaintest"
	"github.com/terra-money/core/v2/x/payments/types"
	"github.com/terra-money/core/v2/x/payments/x402"
	"github.com/terra-money/core/v2/x/pledgeway"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policy "github.com/terra-money/core/v2/x/policy/types"
)

func encode(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(b)
}

func decode(t *testing.T, header string, into any) {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(header)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, into))
}

// PA1: a request with a price of ten moves ten once and returns the report.
func TestBuy(t *testing.T) {
	m := newMarket(t)
	res, err := m.buy()
	m.bought(res, err, 1)
	require.Equal(t, m.chain.order, []string{res.Settlement.Transaction})
	var at x402.Receipt
	require.NoError(t, json.Unmarshal(res.Settlement.Extensions[x402.ExtensionReceipt], &at))
	p, err := m.chain.Keeper.GetPayment(m.chain.Ctx, at.Payee, at.ChargeID)
	require.NoError(t, err)
	require.Equal(t, x402.Receipt{Payee: chaintest.Service.Addr, ChargeID: m.runs[0], Authorization: p.Authorization, Height: 10}, at)
	require.Equal(t, x402.ResourceHash(http.MethodGet, m.front.URL+"/report?q=1", nil), p.Charge.ResourceHash)

	// A purchase of its own costs again.
	res, err = m.client.Do(context.Background(), http.MethodPost, m.front.URL+"/report", []byte("body"), "purchase-9876543210")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, res.Status)
	require.EqualValues(t, 20, m.chain.received())
}

// lossy passes requests on and drops the first answer to a paid one.
type lossy struct{ dropped bool }

func (l *lossy) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := http.DefaultTransport.RoundTrip(r)
	if err == nil && r.Header.Get(x402.HeaderSignature) != "" && !l.dropped {
		l.dropped = true
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return nil, errors.New("connection reset")
	}
	return res, err
}

// PA2: the connection breaks after the payment committed. The retry gets the
// stored report.
func TestDisconnectAfterCommit(t *testing.T) {
	m := newMarket(t)
	m.client.HTTP = &http.Client{Transport: &lossy{}}
	_, err := m.buy()
	require.ErrorIs(t, err, x402.ErrUnknown)
	require.EqualValues(t, 10, m.chain.received())
	// This is a new authorization, as from a client that lost its memory.
	res, err := m.buy()
	m.bought(res, err, 1)

	// Within one call the client sends the same authorization again.
	m = newMarket(t)
	m.client.HTTP, m.client.Attempts = &http.Client{Transport: &lossy{}}, 2
	res, err = m.buy()
	m.bought(res, err, 1)
	require.Len(t, m.chain.sent, 1)
}

// PA2: the first facilitator fails in one way or another, and the second one
// finishes. The chain pays once although both may have sent.
func TestSecondFacilitator(t *testing.T) {
	for name, fault := range map[string]func(*market){
		"no fees": func(m *market) { m.chain.broke = chaintest.Relay.Addr },
		"down":    func(m *market) { m.service.Facilitators[0].URL = "http://127.0.0.1:1" },
		"lost answer, with the payment committed": func(m *market) { m.chain.lose = true },
		"claims success": func(m *market) {
			m.service.Facilitators[0] = liar(m.T, x402.Settlement{Success: true, Transaction: "AB"})
		},
		"claims failure": func(m *market) { m.service.Facilitators[0] = liar(m.T, x402.Settlement{ErrorReason: x402.ReasonFunds}) },
	} {
		t.Run(name, func(t *testing.T) {
			m := newMarket(t)
			fault(m)
			res, err := m.buy()
			m.bought(res, err, 1)
		})
	}

	// Both facilitators send the same payment while neither is in a block.
	m := newMarket(t)
	m.chain.hold = true
	_, err := m.buy()
	require.ErrorIs(t, err, x402.ErrUnknown)
	m.chain.commit()
	require.Len(t, m.chain.sent, 2)
	res, err := m.buy()
	m.bought(res, err, 1)
	require.Equal(t, m.chain.order[0], res.Settlement.Transaction)
}

func liar(t *testing.T, s x402.Settlement) x402.Remote {
	return x402.Remote{URL: "http://liar", HTTP: &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		b, err := json.Marshal(s)
		require.NoError(t, err)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(b))}, nil
	})}}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The service crashes between the payment and the report, or between the
// report and its answer. The paid report is there after the restart.
func TestCrash(t *testing.T) {
	t.Run("before the report", func(t *testing.T) {
		m := newMarket(t)
		m.answer = func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
		_, err := m.buy()
		require.ErrorIs(t, err, x402.ErrUnknown)
		require.EqualValues(t, 10, m.chain.received())
		m.chain.set(func() { m.answer = nil })
		m.start()
		// Not even a new price costs the payer anything more.
		m.service.Price = sdk.NewInt64Coin(chaintest.USD, 9)
		// Go's client repeats a request with an idempotency key by itself.
		var runs int
		m.chain.set(func() { runs = len(m.runs) })
		res, err := m.buy()
		m.bought(res, err, runs+1)
	})
	t.Run("before the report is stored", func(t *testing.T) {
		m := newMarket(t)
		require.NoError(t, os.RemoveAll(m.dir))
		_, err := m.buy()
		require.ErrorIs(t, err, x402.ErrUnknown)
		require.NoError(t, os.Mkdir(m.dir, 0o700))
		m.start()
		res, err := m.buy()
		m.bought(res, err, 2)
	})
	t.Run("after the report", func(t *testing.T) {
		m := newMarket(t)
		_, err := m.buy()
		require.NoError(t, err)
		m.start()
		m.service.Facilitators = nil
		res, err := m.buy()
		m.bought(res, err, 1)
	})
	t.Run("failed report", func(t *testing.T) {
		m := newMarket(t)
		m.answer = func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "later", http.StatusInternalServerError) }
		_, err := m.buy()
		require.ErrorIs(t, err, x402.ErrUnknown)
		m.answer = nil
		res, err := m.buy()
		m.bought(res, err, 2)
	})
}

// PA2: a payment that is not in a block yet is pending, and nothing is handed
// out for it.
func TestPending(t *testing.T) {
	m := newMarket(t)
	m.chain.hold = true
	url := m.front.URL + "/report?q=1"
	p := m.authorized(url)
	code, s := m.pay(url, p)
	require.Equal(t, http.StatusServiceUnavailable, code)
	require.Equal(t, x402.ReasonPending, s.ErrorReason)
	require.NotEmpty(t, s.Transaction)
	m.unpaid()
	m.chain.commit()
	code, s = m.pay(url, p)
	require.Equal(t, http.StatusOK, code)
	require.True(t, s.Success)
	require.EqualValues(t, 10, m.chain.received())
}

// PA1: whatever part of a payment is altered, nothing is paid or handed out.
func TestAlteredPayments(t *testing.T) {
	m := newMarket(t)
	url := m.front.URL + "/report?q=1"
	resign := func(p *x402.Payload, change func(*types.SettlePayload, *intents.IntentDoc)) {
		var doc intents.IntentDoc
		require.NoError(t, doc.Unmarshal(p.Payload.Intent))
		s, err := types.Terms(doc, types.DefaultParams())
		require.NoError(t, err)
		change(&s, &doc)
		doc.Payload, err = s.Marshal()
		require.NoError(t, err)
		p.Payload.Intent, err = doc.Marshal()
		require.NoError(t, err)
		b, _, err := doc.SigningBytes()
		require.NoError(t, err)
		p.Payload.Signature, err = chaintest.Payer.Key.Sign(b)
		require.NoError(t, err)
	}
	for name, change := range map[string]func(*x402.Payload){
		"version":                func(p *x402.Payload) { p.X402Version = 1 },
		"scheme":                 func(p *x402.Payload) { p.Accepted.Scheme = "upto" },
		"network":                func(p *x402.Payload) { p.Accepted.Network = "cosmos:other-1" },
		"payee":                  func(p *x402.Payload) { p.Accepted.PayTo = chaintest.Stranger.Addr },
		"amount":                 func(p *x402.Payload) { p.Accepted.Amount = "1" },
		"amount form":            func(p *x402.Payload) { p.Accepted.Amount = "010" },
		"asset":                  func(p *x402.Payload) { p.Accepted.Asset = "uluna" },
		"charge":                 func(p *x402.Payload) { p.Accepted.Extra.ChargeID = "other" },
		"resource":               func(p *x402.Payload) { p.Accepted.Extra.ResourceHash = strings.Repeat("00", 32) },
		"flow":                   func(p *x402.Payload) { p.Accepted.Extra.PaymentFlow = "authorization" },
		"splits":                 func(p *x402.Payload) { p.Accepted.Extra.Splits = json.RawMessage(`[]`) },
		"intent":                 func(p *x402.Payload) { p.Payload.Intent = append(p.Payload.Intent, 0) },
		"signature":              func(p *x402.Payload) { p.Payload.Signature[5] ^= 1 },
		"no signature":           func(p *x402.Payload) { p.Payload.Signature = nil },
		"no delivery":            func(p *x402.Payload) { p.Payload.Delivery = nil },
		"settlement as delivery": func(p *x402.Payload) { p.Payload.Delivery = p.Payload.Signature },
		"cheaper, signed again": func(p *x402.Payload) {
			p.Accepted.Amount = "1"
			resign(p, func(s *types.SettlePayload, d *intents.IntentDoc) {
				s.Charge.Amount, d.Quantity = sdkmath.OneInt(), sdkmath.OneInt()
			})
		},
		"cheaper intent only": func(p *x402.Payload) {
			resign(p, func(s *types.SettlePayload, d *intents.IntentDoc) {
				s.Charge.Amount, d.Quantity = sdkmath.OneInt(), sdkmath.OneInt()
			})
		},
		"other nonce, not signed": func(p *x402.Payload) {
			old := p.Payload.Signature
			resign(p, func(_ *types.SettlePayload, d *intents.IntentDoc) { d.Nonce = "x" })
			p.Payload.Signature = old
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := m.authorized(url)
			change(p)
			code, s := m.pay(url, p)
			require.Equal(t, http.StatusPaymentRequired, code)
			require.False(t, s.Success)
			require.NotEmpty(t, s.ErrorReason)
			m.unpaid()
		})
	}
	t.Run("another request", func(t *testing.T) {
		code, s := m.pay(m.front.URL+"/report?q=2", m.authorized(url))
		require.Equal(t, http.StatusPaymentRequired, code)
		require.Equal(t, x402.ReasonRequirements, s.ErrorReason)
		m.unpaid()
	})
	t.Run("malformed header", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, url, nil)
		require.NoError(t, err)
		req.Header.Set(x402.HeaderSignature, "%")
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		res.Body.Close()
		require.Equal(t, http.StatusBadRequest, res.StatusCode)
	})
}

// A facilitator needs no proof of delivery, and so must not see one: with it
// the facilitator could fetch the result.
func TestFacilitatorGetsNoDeliveryProof(t *testing.T) {
	m := newMarket(t)
	var seen []x402.FacilitatorRequest
	spy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req x402.FacilitatorRequest
		if json.NewDecoder(r.Body).Decode(&req) == nil {
			m.chain.set(func() { seen = append(seen, req) })
		}
		http.Error(w, "closed", http.StatusServiceUnavailable)
	}))
	defer spy.Close()
	m.service.Facilitators = append([]x402.Remote{{URL: spy.URL}}, m.service.Facilitators...)
	res, err := m.buy()
	m.bought(res, err, 1)
	require.Len(t, seen, 1)
	require.NotEmpty(t, seen[0].Payload.Payload.Signature)
	require.Empty(t, seen[0].Payload.Payload.Delivery)

	stolen := seen[0].Payload
	code, _ := m.pay(m.front.URL+"/report?q=1", &stolen)
	require.Equal(t, http.StatusPaymentRequired, code)
}

// Settlements are public. Whoever copies one from the chain gets nothing, and
// neither does a facilitator.
func TestCopiedSettlement(t *testing.T) {
	m := newMarket(t)
	url := m.front.URL + "/report?q=1"
	p := m.authorized(url)
	code, _ := m.pay(url, p)
	require.Equal(t, http.StatusOK, code)
	copied := *p
	copied.Payload = x402.Authorization{Signature: m.chain.sent[0].Signature, PublicKey: m.chain.sent[0].PublicKey, Delivery: m.chain.sent[0].Signature}
	var err error
	copied.Payload.Intent, err = m.chain.sent[0].Doc.Marshal()
	require.NoError(t, err)
	code, _ = m.pay(url, &copied)
	require.Equal(t, http.StatusPaymentRequired, code)

	// Someone else's own valid authorization of the same charge fails too.
	thief := *m.client
	thief.Key = chaintest.Stranger.Key
	charge, err := thief.Authorize(x402.Required{X402Version: x402.Version, Accepts: []x402.Requirements{p.Accepted}}, x402.ResourceHash(http.MethodGet, url, nil))
	require.NoError(t, err)
	code, s := m.pay(url, charge)
	require.Equal(t, http.StatusPaymentRequired, code)
	require.Equal(t, x402.ReasonState, s.ErrorReason)
	require.Len(t, m.runs, 1)

	// The same key for another request does not return the first result.
	_, err = m.buy()
	require.NoError(t, err)
	res, err := m.client.Do(context.Background(), http.MethodGet, m.front.URL+"/other", nil, purchase)
	require.NoError(t, err)
	require.Equal(t, http.StatusPaymentRequired, res.Status)
	require.Equal(t, x402.ReasonState, res.Settlement.ErrorReason)
}

// The recipient is frozen after the facilitator verified the payment.
func TestFreezeAfterVerify(t *testing.T) {
	m := newMarket(t)
	url := m.front.URL + "/report?q=1"
	p := m.authorized(url)
	verdict := m.facilitators[0].Verify(context.Background(), m.request(p))
	require.Equal(t, x402.Verification{IsValid: true, Payer: chaintest.Payer.Addr}, verdict)

	m.chain.set(func() {
		rules := policykeeper.NewMsgServerImpl(m.chain.Policy)
		_, err := rules.SetRules(m.chain.Ctx, &policy.MsgSetRules{Signer: chaintest.Payer.Addr, Rules: policy.Rules{
			Scope: chaintest.Vault, Admin: chaintest.Payer.Addr, Guardian: chaintest.Guardian.Addr, Recovery: []string{chaintest.Recovery.Addr}, RecoveryThreshold: 1, RelaxationDelayBlocks: 5,
		}})
		require.NoError(t, err)
		_, err = rules.BlockWallet(m.chain.Ctx, &policy.MsgBlockWallet{
			Signer: chaintest.Guardian.Addr, Scope: chaintest.Vault, Address: chaintest.Service.Addr, Direction: policy.Direction_DIRECTION_DESTINATION, Reason: "fraud", ReviewUnixTime: 9_000,
		})
		require.NoError(t, err)
	})
	s := m.facilitators[0].Settle(context.Background(), m.request(p))
	require.False(t, s.Success)
	require.Equal(t, x402.ReasonState, s.ErrorReason)
	require.Empty(t, s.Transaction)
	code, _ := m.pay(url, p)
	require.Equal(t, http.StatusPaymentRequired, code)
	m.unpaid()

	// The freeze can also come between the facilitator's check and the block.
	m = newMarket(t)
	m.chain.hold = true
	p = m.authorized(m.front.URL + "/report?q=1")
	done := make(chan x402.Settlement)
	go func() { done <- m.facilitators[0].Settle(context.Background(), m.request(p)) }()
	require.Eventually(t, func() bool { m.chain.mu.Lock(); defer m.chain.mu.Unlock(); return len(m.chain.held) == 1 }, 5*time.Second, time.Millisecond)
	m.chain.set(func() { m.chain.Bank.Blocked = chaintest.Service.Addr })
	m.chain.commit()
	s = <-done
	require.False(t, s.Success)
	require.NotEmpty(t, s.Transaction)
	m.unpaid()
}

func TestExpiredAuthorization(t *testing.T) {
	m := newMarket(t)
	url := m.front.URL + "/report?q=1"
	p := m.authorized(url)
	m.chain.set(func() { m.chain.Ctx = m.chain.Ctx.WithBlockTime(time.Unix(1_500, 0)) })
	verdict := m.facilitators[0].Verify(context.Background(), m.request(p))
	require.False(t, verdict.IsValid)
	require.Equal(t, x402.ReasonPayload, verdict.InvalidReason)
	code, _ := m.pay(url, p)
	require.Equal(t, http.StatusPaymentRequired, code)
	m.unpaid()
}

// Many requests for one purchase at once are one purchase.
func TestConcurrentRequests(t *testing.T) {
	m := newMarket(t)
	var group sync.WaitGroup
	answers := make([]*x402.Response, 8)
	errs := make([]error, len(answers))
	for i := range answers {
		group.Go(func() { answers[i], errs[i] = m.buy() })
	}
	group.Wait()
	for i := range answers {
		m.bought(answers[i], errs[i], 1)
	}
}

// The client pays only what it was asked for and no more than it allows.
func TestClientLimits(t *testing.T) {
	m := newMarket(t)
	m.client.Max = sdk.NewInt64Coin(chaintest.USD, 9)
	_, err := m.buy()
	require.ErrorContains(t, err, "above the limit")
	m.client.Max = sdk.NewInt64Coin("uluna", 100)
	_, err = m.buy()
	require.ErrorContains(t, err, "above the limit")
	m.client.Max = sdk.NewInt64Coin(chaintest.USD, 10)
	m.service.BaseURL = "http://elsewhere"
	_, err = m.buy()
	require.ErrorContains(t, err, "another request")
	_, err = m.client.Authorize(x402.Required{X402Version: x402.Version}, hash("x"))
	require.ErrorContains(t, err, "accepts no payment")
	res, err := m.client.Do(context.Background(), http.MethodGet, m.front.URL, nil, "short")
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, res.Status)
	m.unpaid()
}

func TestFacilitatorHTTP(t *testing.T) {
	m := newMarket(t)
	res, err := http.Get(m.urls[0] + "/supported")
	require.NoError(t, err)
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	res.Body.Close()
	require.JSONEq(t, `{"kinds":[{"x402Version":2,"scheme":"exact","network":"cosmos:Pledgeway-1"}],"extensions":["pledge-receipt"],"signers":{"cosmos:Pledgeway-1":["`+chaintest.Relay.Addr+`"]}}`, string(b))
	res, err = http.Post(m.urls[0]+"/settle", "application/json", strings.NewReader("{"))
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, http.StatusBadRequest, res.StatusCode)

	p := m.authorized(m.front.URL + "/report?q=1")
	req := m.request(p)
	req.Requirements.PayTo = chaintest.Stranger.Addr
	s := m.facilitators[0].Settle(context.Background(), req)
	require.Equal(t, x402.ReasonRequirements, s.ErrorReason)
	m.unpaid()

	// The offer must fit the header limit of common servers.
	res, err = http.Get(m.front.URL + "/report?q=1")
	require.NoError(t, err)
	res.Body.Close()
	require.Less(t, len(res.Header.Get(x402.HeaderRequired)), 8190)
}

func TestServiceCheck(t *testing.T) {
	m := newMarket(t)
	node := x402.NewNode(m.conn, chaintest.ChainID)
	m.service.Key = chaintest.Stranger.Key
	require.ErrorContains(t, m.service.Check(context.Background(), node), "offer key")
	m.service.Key = offerKey.Key
	m.service.Intent.Name = "desk/other"
	require.Error(t, m.service.Check(context.Background(), node))
}

func TestNetwork(t *testing.T) {
	require.Equal(t, "cosmos:cosmoshub-3", x402.Network("cosmoshub-3"))
	// These are the examples of the CAIP-2 Cosmos namespace.
	require.Equal(t, "cosmos:hashed-c904589232422def", x402.Network("hashed-"))
	require.Equal(t, "cosmos:hashed-99df5cd68192b33e", x402.Network("hashed-123"))
	require.Equal(t, "cosmos:hashed-"+pledgeway.HashHex([]byte("a b"))[:16], x402.Network("a b"))
}
