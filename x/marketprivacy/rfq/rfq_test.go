package rfq_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/marketapps/appstest"
	marketexecution "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/marketprivacy/rfq"
	"github.com/terra-money/core/v2/x/marketprivacy/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

const (
	usd  = appstest.USD
	luna = appstest.Luna
	far  = 10_000
)

var alice, bob, carol, solver = appstest.Alice, appstest.Bob, appstest.Carol, appstest.Solver

func coin(denom string, amount int64) sdk.Coin { return sdk.NewInt64Coin(denom, amount) }

// wiretap records everything that passes the relay.
type wiretap struct {
	next http.Handler
	mu   sync.Mutex
	seen bytes.Buffer
}

func (w *wiretap) ServeHTTP(out http.ResponseWriter, req *http.Request) {
	b, _ := io.ReadAll(req.Body)
	req.Body = io.NopCloser(bytes.NewReader(b))
	recorder := httptest.NewRecorder()
	w.next.ServeHTTP(recorder, req)
	w.mu.Lock()
	w.seen.Write(b)
	w.seen.Write(recorder.Body.Bytes())
	w.mu.Unlock()
	out.WriteHeader(recorder.Code)
	_, _ = out.Write(recorder.Body.Bytes())
}

// desk is a chain, a relay, a taker and two solvers.
type desk struct {
	*appstest.Chain
	clock                     time.Time
	tap                       *wiretap
	relay                     rfq.Client
	taker, first, second, spy *rfq.Party
}

func newDesk(t *testing.T) *desk {
	d := &desk{Chain: appstest.New(t), clock: time.Unix(1_800_000_000, 0)}
	now := func() time.Time { return d.clock }
	d.tap = &wiretap{next: rfq.NewRelay(appstest.ChainID, now).Handler()}
	server := httptest.NewServer(d.tap)
	t.Cleanup(server.Close)
	d.relay = rfq.Client{URL: server.URL, HTTP: server.Client()}
	for party, account := range map[**rfq.Party]appstest.Account{&d.taker: alice, &d.first: bob, &d.second: carol, &d.spy: solver} {
		p, err := rfq.NewParty(appstest.ChainID, rfq.KeySigner{Key: account.Key}, now)
		require.NoError(t, err)
		*party = p
	}
	return d
}

func (d *desk) card(p *rfq.Party) types.SignedRfqKeyCard {
	d.Helper()
	card, err := p.Card(d.clock.Add(time.Hour))
	require.NoError(d, err)
	return card
}

func (d *desk) send(from *rfq.Party, to string, card types.SignedRfqKeyCard, m types.RfqMessage) types.RfqEnvelope {
	d.Helper()
	e, err := from.Seal(to, card, m)
	require.NoError(d, err)
	require.NoError(d, d.relay.Send(context.Background(), e))
	return e
}

// receive returns the party's new messages.
func (d *desk) receive(p *rfq.Party) (out []types.RfqMessage) {
	d.Helper()
	envelopes, err := d.relay.Poll(context.Background(), p)
	require.NoError(d, err)
	for _, e := range envelopes {
		if m, err := p.Open(e); err == nil {
			out = append(out, m)
		}
	}
	return out
}

func (d *desk) request(input sdk.Coin, solvers ...*rfq.Party) types.RfqMessage {
	d.Helper()
	id, err := rfq.NewRequestID()
	require.NoError(d, err)
	m, err := d.taker.Request(id, input, luna, d.clock.Add(time.Minute))
	require.NoError(d, err)
	for _, s := range solvers {
		d.send(d.taker, s.Account(), d.card(s), m)
	}
	return m
}

func (d *desk) quote(s *rfq.Party, a appstest.Account, output int64, deadline int64) intents.IntentDoc {
	d.Helper()
	got := d.receive(s)
	require.Len(d, got, 1)
	r := got[0].GetRequest()
	doc := d.Quote(a, got[0].Sender, sdk.Coin{Denom: r.InputDenom, Amount: r.InputAmount}, coin(r.OutputDenom, output), deadline)
	d.send(s, got[0].Sender, r.ReplyCard, rfq.Answer(got[0], doc, a.Key.PubKey().Bytes(), d.Sign(a, doc)))
	return doc
}

// TestPrivateQuote runs the first milestone: two invited solvers, a private
// choice, and a public settlement with the ordinary fee.
func TestPrivateQuote(t *testing.T) {
	d := newDesk(t)
	input := coin(usd, 50_000)
	before := d.Dump()
	request := d.request(input, d.first, d.second)
	require.Equal(t, before, d.Dump(), "the request leaves nothing on the chain")
	worse, better := d.quote(d.first, bob, 40_000, far), d.quote(d.second, carol, 41_000, far)

	var best intents.IntentDoc
	var most sdk.Coin
	answers := d.receive(d.taker)
	require.Len(t, answers, 2)
	for _, m := range answers {
		output, err := rfq.CheckQuote(request, m)
		require.NoError(t, err)
		if most.Denom == "" || output.Amount.GT(most.Amount) {
			best, most = m.GetQuote().Doc, output
		}
	}
	require.Equal(t, better.Nonce, best.Nonce)

	// Nothing that the relay saw names the trade or who asks for it.
	seen := d.tap.seen.String()
	for _, private := range []string{usd, luna, "50000", "40000", "41000", request.RequestId, worse.Nonce, better.Nonce} {
		require.NotContains(t, seen, private)
	}
	require.Contains(t, seen, bob.Addr, "the relay does see the recipients")
	// Nor is a loser's quote on the chain.
	require.Empty(t, d.receive(d.spy))

	quote, err := d.Submit(carol, best)
	require.NoError(t, err)
	accept, err := d.Submit(alice, d.Accept(alice, quote, input, coin(luna, 40_500), far))
	require.NoError(t, err)
	trade, existing, err := d.Exec.SettleQuote(d.Ctx, &marketexecution.MsgSettleQuote{Executor: solver.Addr, QuoteId: quote, AcceptId: accept})
	require.NoError(t, err)
	require.False(t, existing)
	require.EqualValues(t, 50, trade.Fee.Int64(), "10 basis points of 50,000")
	require.EqualValues(t, 50, d.Community(usd))

	// A replay settles nothing more.
	state := d.Has(alice, luna)
	_, existing, err = d.Exec.SettleQuote(d.Ctx, &marketexecution.MsgSettleQuote{Executor: solver.Addr, QuoteId: quote, AcceptId: accept})
	require.NoError(t, err)
	require.True(t, existing)
	require.Equal(t, state, d.Has(alice, luna))
	d.Sound()
}

// TestNoTrade lets the chosen quote expire, be cancelled or lose its funds.
func TestNoTrade(t *testing.T) {
	for name, spoil := range map[string]func(d *desk, quote string){
		"expired": func(d *desk, _ string) { d.At(100) },
		"cancelled": func(d *desk, quote string) {
			_, _, err := d.Exec.CancelOrder(d.Ctx, &marketexecution.MsgCancelOrder{Principal: bob.Addr, OrderId: quote})
			require.NoError(d, err)
		},
		"failed": func(d *desk, _ string) {
			d.Bank.Fail = func(_, to string, _ sdk.Coin) error {
				if to == bob.Addr {
					return io.ErrUnexpectedEOF
				}
				return nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDesk(t)
			input := coin(usd, 50_000)
			d.request(input, d.first)
			doc := d.quote(d.first, bob, 40_000, 100)
			quote, err := d.Submit(bob, doc)
			require.NoError(t, err)
			accept, err := d.Submit(alice, d.Accept(alice, quote, input, coin(luna, 1), 200))
			require.NoError(t, err)
			spoil(d, quote)
			d.Refused(nil, func() error {
				_, _, err := d.Exec.SettleQuote(d.Ctx, &marketexecution.MsgSettleQuote{Executor: solver.Addr, QuoteId: quote, AcceptId: accept})
				return err
			})
			require.Zero(t, d.Community(usd), "no trade, no fee")
			require.EqualValues(t, appstest.Endowment, d.Has(alice, usd))
			require.EqualValues(t, appstest.Endowment, d.Has(bob, luna))
			d.Sound()
		})
	}
}

func TestMessages(t *testing.T) {
	d := newDesk(t)
	m := d.request(coin(usd, 5))
	card := d.card(d.first)
	e, err := d.taker.Seal(bob.Addr, card, m)
	require.NoError(t, err)

	_, err = d.second.Open(e)
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized, "someone else's message")
	changed := e
	changed.Ciphertext = bytes.Clone(e.Ciphertext)
	changed.Ciphertext[len(changed.Ciphertext)-1]++
	_, err = d.first.Open(changed)
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)

	got, err := d.first.Open(e)
	require.NoError(t, err)
	require.Equal(t, alice.Addr, got.Sender)
	_, err = d.first.Open(e)
	require.ErrorIs(t, err, pledgeway.ErrConflict, "a replay")

	_, err = d.taker.Seal(carol.Addr, card, m)
	require.Error(t, err, "bob's card is not carol's")
	forged := card
	forged.Card.Account = carol.Addr
	_, err = d.taker.Seal(carol.Addr, forged, m)
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized, "a card needs its account's signature")

	late, err := d.taker.Seal(bob.Addr, card, m)
	require.NoError(t, err)
	d.clock = d.clock.Add(2 * time.Minute)
	_, err = d.first.Open(late)
	require.ErrorIs(t, err, pledgeway.ErrExpired)
	_, err = d.taker.Seal(bob.Addr, card, m)
	require.ErrorIs(t, err, pledgeway.ErrExpired)
	d.clock = d.clock.Add(time.Hour)
	_, err = d.taker.Seal(bob.Addr, card, d.request(coin(usd, 5)))
	require.ErrorIs(t, err, pledgeway.ErrExpired, "the card")
}

func TestCheckQuote(t *testing.T) {
	d := newDesk(t)
	input := coin(usd, 5_000)
	request := d.request(input, d.first)
	got := d.receive(d.first)[0]
	answer := func(input sdk.Coin, taker string, signer appstest.Account) types.RfqMessage {
		doc := d.Quote(bob, taker, input, coin(luna, 4_000), far)
		m := rfq.Answer(got, doc, signer.Key.PubKey().Bytes(), d.Sign(signer, doc))
		m.ChainId, m.Sender, m.Recipient = appstest.ChainID, bob.Addr, alice.Addr
		return m
	}
	output, err := rfq.CheckQuote(request, answer(input, alice.Addr, bob))
	require.NoError(t, err)
	require.Equal(t, coin(luna, 4_000), output)
	for name, m := range map[string]types.RfqMessage{
		"another amount": answer(coin(usd, 5_001), alice.Addr, bob),
		"another taker":  answer(input, carol.Addr, bob),
		"another signer": answer(input, alice.Addr, carol),
		"a decline":      rfq.Decline(got),
	} {
		_, err := rfq.CheckQuote(request, m)
		require.Error(t, err, name)
	}
	other := answer(input, alice.Addr, bob)
	other.RequestId = "x"
	_, err = rfq.CheckQuote(request, other)
	require.Error(t, err)
}

func TestRelay(t *testing.T) {
	d := newDesk(t)
	ctx := context.Background()
	card := d.card(d.first)
	m := d.request(coin(usd, 5))
	e, err := d.taker.Seal(bob.Addr, card, m)
	require.NoError(t, err)
	for range 64 {
		require.NoError(t, d.relay.Send(ctx, e))
	}
	require.ErrorContains(t, d.relay.Send(ctx, e), "too many")
	require.Len(t, d.receive(d.first), 1, "copies count once")
	require.Empty(t, d.receive(d.second))

	// Without the account's signature the relay does not even say how many
	// messages wait.
	poll := types.SignedRfqPoll{Poll: types.RfqPoll{ChainId: appstest.ChainID, Account: bob.Addr, UnixTime: d.clock.Unix(), Nonce: make([]byte, 16)}, PublicKey: carol.Key.PubKey().Bytes()}
	b, err := pledgeway.SigningBytes(pledgeway.RfqPollDomain, &poll.Poll)
	require.NoError(t, err)
	poll.Signature, err = carol.Key.Sign(b)
	require.NoError(t, err)
	post := func() int {
		body, err := poll.Marshal()
		require.NoError(t, err)
		res, err := d.relay.HTTP.Post(d.relay.URL+"/v1/poll", "", bytes.NewReader(body))
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		return res.StatusCode
	}
	require.Equal(t, http.StatusBadRequest, post())
	poll.PublicKey = bob.Key.PubKey().Bytes()
	poll.Signature, err = bob.Key.Sign(b)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, post())
	require.Equal(t, http.StatusBadRequest, post(), "a recorded poll does not work again")

	d.clock = d.clock.Add(2 * time.Minute)
	require.Error(t, d.relay.Send(ctx, e), "expired")
	envelopes, err := d.relay.Poll(ctx, d.first)
	require.NoError(t, err)
	require.Empty(t, envelopes, "expired messages are gone")

	res, err := d.relay.HTTP.Post(d.relay.URL+"/v1/send", "", strings.NewReader(strings.Repeat("x", 1<<20)))
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	require.Equal(t, http.StatusBadRequest, res.StatusCode)
}
