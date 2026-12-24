package rfq

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	errorsmod "cosmossdk.io/errors"

	"github.com/terra-money/core/v2/x/marketprivacy/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

const (
	pathSend = "/v1/send"
	pathPoll = "/v1/poll"
	// maxWaiting is how many envelopes one account can have, and maxHeld how
	// many a relay holds in all.
	maxWaiting = 64
	maxHeld    = 4_096
	// maxSkew is how far a poll's time can be from the relay's.
	maxSkew   = 30 * time.Second
	nonceSize = 16
)

// Relay passes envelopes on. It keeps them in memory until they expire, never
// sees what is in them, and writes nothing about them anywhere. It does learn
// who is written to, when, how much, and from which network address.
type Relay struct {
	chainID string
	now     func() time.Time

	mu      sync.Mutex
	waiting map[string][]types.RfqEnvelope
	held    int
	// polls holds the nonces of recent polls, so that nobody can repeat one.
	polls map[string]time.Time
}

func NewRelay(chainID string, now func() time.Time) *Relay {
	return &Relay{chainID: chainID, now: now, waiting: map[string][]types.RfqEnvelope{}, polls: map[string]time.Time{}}
}

// Handler serves the relay. It belongs behind TLS and a limit per client.
func (r *Relay) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+pathSend, func(w http.ResponseWriter, req *http.Request) {
		var e types.RfqEnvelope
		if read(w, req, &e) {
			reply(w, nil, r.accept(e))
		}
	})
	mux.HandleFunc("POST "+pathPoll, func(w http.ResponseWriter, req *http.Request) {
		var p types.SignedRfqPoll
		if read(w, req, &p) {
			envelopes, err := r.poll(p)
			reply(w, &types.RfqEnvelopes{Envelopes: envelopes}, err)
		}
	})
	return mux
}

func read(w http.ResponseWriter, req *http.Request, m interface {
	pledgeway.Marshaler
	Unmarshal([]byte) error
}) bool {
	b, err := io.ReadAll(http.MaxBytesReader(w, req.Body, MaxMessageBytes+1_024))
	if err == nil {
		err = pledgeway.DecodeCanonical(b, m)
	}
	if err != nil {
		http.Error(w, "malformed request", http.StatusBadRequest)
	}
	return err == nil
}

func reply(w http.ResponseWriter, m pledgeway.Marshaler, err error) {
	var b []byte
	if err == nil && m != nil {
		b, err = m.Marshal()
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
	_, _ = w.Write(b)
}

// sweep forgets what has expired.
func (r *Relay) sweep(now time.Time) {
	r.held = 0
	for account, envelopes := range r.waiting {
		var rest []types.RfqEnvelope
		for _, e := range envelopes {
			if e.ExpiresUnixTime > now.Unix() {
				rest = append(rest, e)
			}
		}
		if r.held += len(rest); len(rest) == 0 {
			delete(r.waiting, account)
		} else {
			r.waiting[account] = rest
		}
	}
	for nonce, until := range r.polls {
		if now.After(until) {
			delete(r.polls, nonce)
		}
	}
}

func (r *Relay) accept(e types.RfqEnvelope) error {
	if _, err := pledgeway.Address("recipient", e.Recipient); err != nil {
		return err
	}
	if len(e.Ciphertext) == 0 || len(e.Ciphertext) > MaxMessageBytes {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "a message has 1 to %d bytes", MaxMessageBytes)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if err := live(e.ExpiresUnixTime, now); err != nil {
		return err
	}
	r.sweep(now)
	if len(r.waiting[e.Recipient]) >= maxWaiting || r.held >= maxHeld {
		return errorsmod.Wrap(pledgeway.ErrLimit, "too many messages are waiting")
	}
	r.waiting[e.Recipient] = append(r.waiting[e.Recipient], e)
	return nil
}

// poll returns an account's envelopes. They stay until they expire, because
// the answer can get lost. The recipient refuses the second copy.
func (r *Relay) poll(s types.SignedRfqPoll) ([]types.RfqEnvelope, error) {
	if s.Poll.ChainId != r.chainID || len(s.Poll.Nonce) != nonceSize {
		return nil, invalid("a poll names chain %s and has a nonce of %d bytes", r.chainID, nonceSize)
	}
	if err := verify(pledgeway.RfqPollDomain, s.Poll.Account, &s.Poll, s.PublicKey, s.Signature); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now, asked := r.now(), time.Unix(s.Poll.UnixTime, 0)
	if asked.Before(now.Add(-maxSkew)) || asked.After(now.Add(maxSkew)) {
		return nil, errorsmod.Wrap(pledgeway.ErrExpired, "the poll")
	}
	r.sweep(now)
	nonce := s.Poll.Account + string(s.Poll.Nonce)
	if _, again := r.polls[nonce]; again {
		return nil, errorsmod.Wrap(pledgeway.ErrConflict, "the poll was made before")
	}
	r.polls[nonce] = asked.Add(maxSkew)
	return r.waiting[s.Poll.Account], nil
}

// Client talks to a relay.
type Client struct {
	// URL is the relay's base address.
	URL  string
	HTTP *http.Client
}

func (c Client) post(ctx context.Context, path string, m pledgeway.Marshaler) ([]byte, error) {
	body, err := m.Marshal()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.URL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxWaiting*(MaxMessageBytes+1_024)))
	if err == nil && res.StatusCode != http.StatusOK {
		err = fmt.Errorf("the relay answered %s: %.200q", res.Status, b)
	}
	return b, err
}

// Send leaves an envelope with the relay.
func (c Client) Send(ctx context.Context, e types.RfqEnvelope) error {
	_, err := c.post(ctx, pathSend, &e)
	return err
}

// Poll fetches the party's envelopes.
func (c Client) Poll(ctx context.Context, p *Party) ([]types.RfqEnvelope, error) {
	poll := types.RfqPoll{ChainId: p.chainID, Account: p.account, UnixTime: p.now().Unix(), Nonce: make([]byte, nonceSize)}
	if _, err := rand.Read(poll.Nonce); err != nil {
		return nil, err
	}
	signature, err := sign(p.signer, pledgeway.RfqPollDomain, &poll)
	if err != nil {
		return nil, err
	}
	b, err := c.post(ctx, pathPoll, &types.SignedRfqPoll{Poll: poll, PublicKey: p.signer.PublicKey(), Signature: signature})
	if err != nil {
		return nil, err
	}
	var out types.RfqEnvelopes
	err = out.Unmarshal(b)
	return out.Envelopes, err
}
