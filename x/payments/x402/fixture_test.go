package x402_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	errorsmod "cosmossdk.io/errors"

	intentskeeper "github.com/terra-money/core/v2/x/intents/keeper"
	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/payments/internal/chaintest"
	"github.com/terra-money/core/v2/x/payments/types"
	"github.com/terra-money/core/v2/x/payments/x402"
	"github.com/terra-money/core/v2/x/pledgeway"
)

const purchase = "purchase-0123456789"

var offerKey = chaintest.NewAccount("offer key")

// chain serves the real keepers over gRPC. It checks and runs transactions as
// a node with a block for each one does.
type chain struct {
	*chaintest.Chain
	mu        sync.Mutex
	sequences map[string]uint64
	results   map[string]*sdk.TxResponse
	order     []string
	sent      []*types.MsgSettlePayment

	// broke cannot pay fees. lose makes the answer to a broadcast get lost,
	// and hold keeps transactions out of blocks.
	broke      string
	lose, hold bool
	held       []func()
}

type (
	paymentQueries struct {
		types.UnimplementedQueryServer
		c *chain
	}
	intentQueries struct {
		intents.UnimplementedQueryServer
		c *chain
	}
	accountQueries struct {
		authtypes.UnimplementedQueryServer
		c *chain
	}
	transactions struct {
		txtypes.UnimplementedServiceServer
		c *chain
	}
)

func (q paymentQueries) Payment(_ context.Context, r *types.QueryPaymentRequest) (*types.QueryPaymentResponse, error) {
	q.c.mu.Lock()
	defer q.c.mu.Unlock()
	return q.c.Query.Payment(q.c.Ctx, r)
}

func (q paymentQueries) VerifyPayment(_ context.Context, r *types.QueryVerifyPaymentRequest) (*types.QueryVerifyPaymentResponse, error) {
	q.c.mu.Lock()
	defer q.c.mu.Unlock()
	return q.c.Query.VerifyPayment(q.c.Ctx, r)
}

func (q paymentQueries) OfferKey(_ context.Context, r *types.QueryOfferKeyRequest) (*types.QueryOfferKeyResponse, error) {
	q.c.mu.Lock()
	defer q.c.mu.Unlock()
	return q.c.Query.OfferKey(q.c.Ctx, r)
}

func (q intentQueries) Type(_ context.Context, r *intents.QueryTypeRequest) (*intents.QueryTypeResponse, error) {
	return intentskeeper.NewQueryServerImpl(q.c.Intents).Type(q.c.Ctx, r)
}

func (q accountQueries) AccountInfo(_ context.Context, r *authtypes.QueryAccountInfoRequest) (*authtypes.QueryAccountInfoResponse, error) {
	q.c.mu.Lock()
	defer q.c.mu.Unlock()
	return &authtypes.QueryAccountInfoResponse{Info: &authtypes.BaseAccount{Address: r.Address, AccountNumber: 7, Sequence: q.c.sequences[r.Address]}}, nil
}

func (t transactions) GetTx(_ context.Context, r *txtypes.GetTxRequest) (*txtypes.GetTxResponse, error) {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	res := t.c.results[r.Hash]
	if res == nil {
		return nil, status.Error(codes.NotFound, "tx not found")
	}
	return &txtypes.GetTxResponse{TxResponse: res}, nil
}

func (t transactions) BroadcastTx(_ context.Context, r *txtypes.BroadcastTxRequest) (*txtypes.BroadcastTxResponse, error) {
	c := t.c
	c.mu.Lock()
	defer c.mu.Unlock()
	msg, sender, err := c.check(r.TxBytes)
	if err != nil {
		return &txtypes.BroadcastTxResponse{TxResponse: response(err)}, nil
	}
	c.sequences[sender]++
	hash := fmt.Sprintf("%X", sha256.Sum256(r.TxBytes))
	run := func() {
		ctx, write := c.Ctx.WithTxBytes(r.TxBytes).CacheContext()
		_, err := c.Msg.SettlePayment(ctx, msg)
		if err == nil {
			write()
		}
		c.results[hash], c.order, c.sent = response(err), append(c.order, hash), append(c.sent, msg)
	}
	if c.hold {
		c.held = append(c.held, run)
	} else {
		run()
	}
	if c.lose {
		return nil, status.Error(codes.Unavailable, "connection lost")
	}
	return &txtypes.BroadcastTxResponse{TxResponse: &sdk.TxResponse{TxHash: hash}}, nil
}

func response(err error) *sdk.TxResponse {
	space, code, log := errorsmod.ABCIInfo(err, false)
	return &sdk.TxResponse{Codespace: space, Code: code, RawLog: log}
}

// check does what the ante handler does.
func (c *chain) check(raw []byte) (*types.MsgSettlePayment, string, error) {
	var tx txtypes.TxRaw
	var body txtypes.TxBody
	var auth txtypes.AuthInfo
	if err := errors.Join(tx.Unmarshal(raw), body.Unmarshal(tx.BodyBytes), auth.Unmarshal(tx.AuthInfoBytes)); err != nil {
		return nil, "", err
	}
	var msg types.MsgSettlePayment
	if err := msg.Unmarshal(body.Messages[0].Value); err != nil {
		return nil, "", err
	}
	signer := auth.SignerInfos[0]
	if msg.Submitter == c.broke {
		return nil, "", sdkerrors.ErrInsufficientFunds
	}
	if signer.Sequence != c.sequences[msg.Submitter] {
		return nil, "", sdkerrors.ErrWrongSequence
	}
	doc, err := (&txtypes.SignDoc{BodyBytes: tx.BodyBytes, AuthInfoBytes: tx.AuthInfoBytes, ChainId: chaintest.ChainID, AccountNumber: 7}).Marshal()
	if err != nil {
		return nil, "", err
	}
	for _, a := range []chaintest.Account{chaintest.Relay, chaintest.Relay2} {
		key, err := codectypes.NewAnyWithValue(a.Key.PubKey())
		if err != nil {
			return nil, "", err
		}
		if a.Addr == msg.Submitter && key.Equal(signer.PublicKey) && a.Key.PubKey().VerifySignature(doc, tx.Signatures[0]) {
			return &msg, msg.Submitter, nil
		}
	}
	return nil, "", sdkerrors.ErrUnauthorized
}

// commit puts the held transactions into a block.
func (c *chain) commit() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, run := range c.held {
		run()
	}
	c.held, c.hold = nil, false
}

func (c *chain) set(change func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	change()
}

// received is what the service was paid.
func (c *chain) received() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Balance(chaintest.Service.Addr)
}

// market is a service with two facilitators and a client, all of them on HTTP
// servers of their own.
type market struct {
	*testing.T
	chain        *chain
	conn         *grpc.ClientConn
	facilitators []*x402.Facilitator
	urls         []string
	front        *httptest.Server
	service      *x402.Service
	client       *x402.Client
	dir          string
	// runs are the charges the resource was run for, and answer replaces it.
	runs   []string
	answer http.HandlerFunc
}

func newMarket(t *testing.T) *market {
	t.Helper()
	c := &chain{Chain: chaintest.New(t), sequences: map[string]uint64{}, results: map[string]*sdk.TxResponse{}}
	_, err := c.Msg.SetOfferKey(c.Ctx, &types.MsgSetOfferKey{Payee: chaintest.Service.Addr, PublicKey: offerKey.Key.PubKey().Bytes()})
	require.NoError(t, err)
	listener := bufconn.Listen(1 << 20)
	g := grpc.NewServer(grpc.ForceServerCodec(x402.Codec()))
	types.RegisterQueryServer(g, &paymentQueries{c: c})
	intents.RegisterQueryServer(g, &intentQueries{c: c})
	authtypes.RegisterQueryServer(g, &accountQueries{c: c})
	txtypes.RegisterServiceServer(g, &transactions{c: c})
	go func() { _ = g.Serve(listener) }()
	t.Cleanup(g.Stop)
	conn, err := grpc.NewClient("passthrough:///node", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDefaultCallOptions(grpc.ForceCodec(x402.Codec())),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })

	m := &market{T: t, chain: c, conn: conn, dir: t.TempDir()}
	for _, a := range []chaintest.Account{chaintest.Relay, chaintest.Relay2} {
		node := x402.NewNode(conn, chaintest.ChainID)
		node.Key, node.Gas = a.Key, 1_000_000
		f := &x402.Facilitator{ChainID: chaintest.ChainID, Chain: node, Wait: 200 * time.Millisecond, Poll: 5 * time.Millisecond}
		s := httptest.NewServer(f.Handler())
		t.Cleanup(s.Close)
		m.facilitators, m.urls = append(m.facilitators, f), append(m.urls, s.URL)
	}
	m.front = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { m.service.ServeHTTP(w, r) }))
	t.Cleanup(m.front.Close)
	m.start()
	m.client = &x402.Client{
		ChainID: chaintest.ChainID, Key: chaintest.Payer.Key, Vault: chaintest.Vault, Reservation: chaintest.Budget,
		Max: sdk.NewInt64Coin(chaintest.USD, 10), Attempts: 1, Now: now,
	}
	return m
}

func now() time.Time { return time.Unix(1_000, 0) }

// start makes the service anew, as after a crash: only its directory stays.
func (m *market) start() {
	node := x402.NewNode(m.conn, chaintest.ChainID)
	m.service = &x402.Service{
		ChainID: chaintest.ChainID, BaseURL: m.front.URL, Payee: chaintest.Service.Addr, Key: offerKey.Key, Price: sdk.NewInt64Coin(chaintest.USD, 10),
		Intent: intents.IntentType{Name: chaintest.PayType, Version: 1}, OfferFor: 500 * time.Second,
		Facilitators: []x402.Remote{{URL: m.urls[0]}, {URL: m.urls[1]}}, Chain: node, Wait: 200 * time.Millisecond, Poll: 5 * time.Millisecond,
		Results: x402.Results{Dir: m.dir}, Now: now,
		Resource: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var answer http.HandlerFunc
			m.chain.set(func() { m.runs, answer = append(m.runs, x402.ChargeID(r.Context())), m.answer })
			if answer != nil {
				answer(w, r)
				return
			}
			w.Header().Set("X-Report", "1")
			_, _ = w.Write([]byte("the report"))
		}),
	}
	require.NoError(m, m.service.Check(context.Background(), node))
}

func (m *market) buy() (*x402.Response, error) {
	return m.client.Do(context.Background(), http.MethodGet, m.front.URL+"/report?q=1", nil, purchase)
}

// bought requires the report, and that it was paid once and run runs times.
func (m *market) bought(res *x402.Response, err error, runs int) {
	m.Helper()
	require.NoError(m, err)
	require.Equal(m, http.StatusOK, res.Status, string(res.Body))
	require.Equal(m, "the report", string(res.Body))
	require.Equal(m, "1", res.Header.Get("X-Report"))
	require.True(m, res.Settlement.Success)
	require.EqualValues(m, 10, m.chain.received())
	require.Len(m, m.runs, runs)
	for _, id := range m.runs {
		require.Equal(m, m.runs[0], id)
	}
	m.chain.mu.Lock()
	defer m.chain.mu.Unlock()
	p, err := m.chain.Keeper.GetPayment(m.chain.Ctx, chaintest.Service.Addr, m.runs[0])
	require.NoError(m, err)
	require.Equal(m, p.Effect.TxHash, res.Settlement.Transaction)
	require.Equal(m, chaintest.Payer.Addr, res.Settlement.Payer)
	require.Equal(m, "10", res.Settlement.Amount)
}

func (m *market) unpaid() {
	m.Helper()
	require.Zero(m, m.chain.received())
	require.Empty(m, m.runs)
}

// authorized is the client's payment of a new offer.
func (m *market) authorized(url string) *x402.Payload {
	m.Helper()
	var required x402.Required
	res, err := http.Get(url)
	require.NoError(m, err)
	defer res.Body.Close()
	require.Equal(m, http.StatusPaymentRequired, res.StatusCode)
	decode(m.T, res.Header.Get(x402.HeaderRequired), &required)
	p, err := m.client.Authorize(required, x402.ResourceHash(http.MethodGet, url, nil))
	require.NoError(m, err)
	return p
}

func (m *market) pay(url string, p *x402.Payload) (int, x402.Settlement) {
	m.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(m, err)
	req.Header.Set(x402.HeaderSignature, encode(m.T, p))
	res, err := http.DefaultClient.Do(req)
	require.NoError(m, err)
	defer res.Body.Close()
	var s x402.Settlement
	if v := res.Header.Get(x402.HeaderResponse); v != "" {
		decode(m.T, v, &s)
	}
	return res.StatusCode, s
}

func (m *market) request(p *x402.Payload) x402.FacilitatorRequest {
	return x402.FacilitatorRequest{X402Version: x402.Version, Payload: *p, Requirements: p.Accepted}
}

func hash(s string) []byte { return pledgeway.Hash([]byte(s)) }
