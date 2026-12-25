package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"

	sdkmath "cosmossdk.io/math"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	agents "github.com/terra-money/core/v2/x/agents/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	obligations "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

const chainID = "Pledgeway-1"

var (
	agent     = secp256k1.GenPrivKeyFromSecret([]byte("agent"))
	principal = sdk.AccAddress(make([]byte, 20)).String()
	delegate  = sdk.AccAddress(agent.PubKey().Address()).String()
	mandateID = pledgeway.HashHex([]byte("mandate"))
)

// fakeNode answers like a node that knows one type and one mandate.
type fakeNode struct {
	sent  [][]byte
	reply *sdk.TxResponse
	fail  error
	after uint64
}

type (
	fakeIntents struct {
		intents.UnimplementedQueryServer
	}
	fakeAgents struct {
		agents.UnimplementedQueryServer
	}
	fakeTopics struct {
		topics.UnimplementedQueryServer
		n *fakeNode
	}
	fakeAccounts struct {
		authtypes.UnimplementedQueryServer
	}
	fakeTxs struct {
		txtypes.UnimplementedServiceServer
		n *fakeNode
	}
)

func (fakeIntents) Type(context.Context, *intents.QueryTypeRequest) (*intents.QueryTypeResponse, error) {
	return &intents.QueryTypeResponse{Type: intents.IntentType{Name: "desk/fund", Version: 1, SchemaHash: pledgeway.Hash([]byte("s")), Handler: expected.HandlerFund}}, nil
}

func (f fakeIntents) Types(ctx context.Context, _ *intents.QueryTypesRequest) (*intents.QueryTypesResponse, error) {
	t, err := f.Type(ctx, nil)
	return &intents.QueryTypesResponse{Types: []intents.IntentType{t.Type}}, err
}

func (fakeAgents) Mandate(_ context.Context, req *agents.QueryMandateRequest) (*agents.QueryMandateResponse, error) {
	if req.Id != mandateID {
		return nil, status.Error(codes.NotFound, "mandate: not found")
	}
	return &agents.QueryMandateResponse{Mandate: agents.Mandate{Id: mandateID, Terms: agents.MandateTerms{Principal: principal, Delegate: delegate}}}, nil
}

func (fakeAgents) Remaining(context.Context, *agents.QueryRemainingRequest) (*agents.QueryRemainingResponse, error) {
	return &agents.QueryRemainingResponse{Refusal: "revoked"}, nil
}

func (f fakeTopics) Entries(_ context.Context, req *topics.QueryEntriesRequest) (*topics.QueryEntriesResponse, error) {
	f.n.after = req.After
	return &topics.QueryEntriesResponse{Entries: []topics.Entry{{Topic: req.Topic, Sequence: req.After + 1}}, Cursor: req.After + 1}, nil
}

func (fakeAccounts) AccountInfo(context.Context, *authtypes.QueryAccountInfoRequest) (*authtypes.QueryAccountInfoResponse, error) {
	return &authtypes.QueryAccountInfoResponse{Info: &authtypes.BaseAccount{AccountNumber: 7, Sequence: 3}}, nil
}

func (f fakeTxs) BroadcastTx(_ context.Context, req *txtypes.BroadcastTxRequest) (*txtypes.BroadcastTxResponse, error) {
	f.n.sent = append(f.n.sent, req.TxBytes)
	return &txtypes.BroadcastTxResponse{TxResponse: f.n.reply}, f.n.fail
}

type session struct {
	*testing.T
	node *fakeNode
	s    *server
	n    int
}

func newSession(t *testing.T) *session {
	n := &fakeNode{reply: &sdk.TxResponse{}}
	listener := bufconn.Listen(1 << 20)
	g := grpc.NewServer()
	intents.RegisterQueryServer(g, &fakeIntents{})
	agents.RegisterQueryServer(g, &fakeAgents{})
	topics.RegisterQueryServer(g, &fakeTopics{n: n})
	authtypes.RegisterQueryServer(g, &fakeAccounts{})
	txtypes.RegisterServiceServer(g, &fakeTxs{n: n})
	go func() { _ = g.Serve(listener) }()
	t.Cleanup(g.Stop)
	conn, err := dial("passthrough:///node", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	s := &session{T: t, node: n, s: newServer(newRelay(conn, chainID))}
	s.request("initialize", map[string]any{"protocolVersion": "2025-11-25"})
	return s
}

func (s *session) lines(in string) []map[string]any {
	s.Helper()
	var out strings.Builder
	require.NoError(s, s.s.serve(context.Background(), strings.NewReader(in), &out))
	var all []map[string]any
	for line := range strings.Lines(out.String()) {
		var m map[string]any
		require.NoError(s, json.Unmarshal([]byte(line), &m))
		all = append(all, m)
	}
	return all
}

func (s *session) request(method string, params any) map[string]any {
	s.Helper()
	s.n++
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": s.n, "method": method, "params": params})
	require.NoError(s, err)
	res := s.lines(string(b))
	require.Len(s, res, 1)
	require.EqualValues(s, s.n, res[0]["id"])
	return res[0]
}

// call returns a tool's structured result, or its error text.
func (s *session) call(name string, arguments any) (map[string]any, string) {
	s.Helper()
	res := s.request("tools/call", map[string]any{"name": name, "arguments": arguments})
	require.NotContains(s, res, "error")
	result := res["result"].(map[string]any)
	said := result["content"].([]any)[0].(map[string]any)["text"].(string)
	if result["isError"] == true {
		return nil, said
	}
	require.JSONEq(s, said, mustJSON(s, result["structuredContent"]))
	return result["structuredContent"].(map[string]any), ""
}

func mustJSON(t require.TestingT, v any) string {
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func unb64(t require.TestingT, v any) []byte {
	b, err := base64.StdEncoding.DecodeString(v.(string))
	require.NoError(t, err)
	return b
}

// sign does what the client's wallet does.
func sign(t require.TestingT, prepared map[string]any, by *secp256k1.PrivKey) map[string]any {
	signature, err := by.Sign(unb64(t, prepared["sign_bytes"]))
	require.NoError(t, err)
	return map[string]any{"body_bytes": prepared["body_bytes"], "auth_info_bytes": prepared["auth_info_bytes"], "signatures": []string{b64(signature)}}
}

func (s *session) prepared(messages ...any) map[string]any {
	s.Helper()
	res, refusal := s.call("prepare_transaction", map[string]any{
		"messages": messages, "public_key": b64(agent.PubKey().Bytes()), "gas_limit": 200_000, "fee": "10uluna", "fee_granter": principal,
	})
	require.Empty(s, refusal)
	return res
}

func (s *session) prepareIntent() map[string]any {
	s.Helper()
	res, refusal := s.call("prepare_intent", map[string]any{
		"mandate_id":   mandateID,
		"payload_json": map[string]any{"obligation": "desk/R1", "supplier": principal, "denom": "utusd", "amount": "2000"},
		"doc": map[string]any{"type": "desk/fund", "type_version": 1, "nonce": "1", "deadline": map[string]any{"height": "90"},
			"denom": "utusd", "quantity": "2000"},
	})
	require.Empty(s, refusal)
	return res
}

func (s *session) submission() map[string]any {
	return map[string]any{"@type": "/pledge.agents.v1.MsgSubmitDelegated", "submitter": delegate, "mandate_id": mandateID, "doc": s.prepareIntent()["doc"]}
}

func TestProtocol(t *testing.T) {
	s := newSession(t)
	s.s.initialized = false
	code := func(res map[string]any) any { return res["error"].(map[string]any)["code"] }
	require.EqualValues(t, codeInvalidRequest, code(s.request("tools/list", nil)))
	require.Contains(t, s.request("ping", nil), "result")
	for asked, got := range map[string]string{"2025-06-18": "2025-06-18", "1999-01-01": "2025-11-25"} {
		res := s.request("initialize", map[string]any{"protocolVersion": asked})
		require.Equal(t, got, res["result"].(map[string]any)["protocolVersion"])
	}
	require.EqualValues(t, codeNoMethod, code(s.request("resources/list", nil)))
	require.EqualValues(t, codeInvalidParams, code(s.request("tools/call", map[string]any{"name": "send_money"})))

	res := s.lines("not json\n[]\n{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}\n\n{\"jsonrpc\":\"2.0\",\"id\":null,\"method\":\"ping\"}\n{\"jsonrpc\":\"2.0\",\"id\":\"a\",\"method\":\"ping\"}\n")
	require.Len(t, res, 4)
	require.EqualValues(t, codeParse, code(res[0]))
	require.EqualValues(t, codeInvalidRequest, code(res[1]))
	require.EqualValues(t, codeInvalidRequest, code(res[2]))
	require.Equal(t, "a", res[3]["id"])
	require.Error(t, s.s.serve(context.Background(), strings.NewReader(strings.Repeat("x", maxLine+1)), new(strings.Builder)))
}

func TestToolsPublishTheSchemas(t *testing.T) {
	s := newSession(t)
	names := map[string]map[string]any{}
	for _, v := range s.request("tools/list", nil)["result"].(map[string]any)["tools"].([]any) {
		tool := v.(map[string]any)
		require.Equal(t, "object", tool["inputSchema"].(map[string]any)["type"])
		require.Equal(t, "object", tool["outputSchema"].(map[string]any)["type"])
		names[tool["name"].(string)] = tool
	}
	require.Len(t, names, 9)
	properties := func(schema any, path ...string) map[string]any {
		m := schema.(map[string]any)["properties"].(map[string]any)
		for _, p := range path {
			m = m[p].(map[string]any)["properties"].(map[string]any)
		}
		return m
	}
	require.Contains(t, properties(names["get_mandate"]["outputSchema"], "mandate", "terms", "scope"), "beneficiaries")
	require.Contains(t, properties(names["prepare_intent"]["inputSchema"], "doc"), "quantity")
	for _, name := range []string{"submit_intent", "enqueue_command"} {
		require.Equal(t, false, names[name]["annotations"].(map[string]any)["readOnlyHint"])
	}
}

// What the server returns to sign is what the chain verifies.
func TestPrepareIntent(t *testing.T) {
	s := newSession(t)
	got := s.prepareIntent()
	payload, err := (&obligations.FundPayload{Obligation: "desk/R1", Supplier: principal, Denom: "utusd", Amount: sdkmath.NewInt(2_000)}).Marshal()
	require.NoError(t, err)
	doc := intents.IntentDoc{
		ChainId: chainID, Type: "desk/fund", TypeVersion: 1, SchemaHash: pledgeway.Hash([]byte("s")), Principal: principal,
		Nonce: agents.NoncePrefix(mandateID) + "1", Deadline: pledgeway.Deadline{Height: 90}, Denom: "utusd", Quantity: sdkmath.NewInt(2_000), Payload: payload,
	}
	_, id, err := doc.SigningBytes()
	require.NoError(t, err)
	signingBytes, err := agents.DelegatedIntent{MandateId: mandateID, Doc: doc}.SigningBytes()
	require.NoError(t, err)
	require.Equal(t, id, got["intent_id"])
	require.Equal(t, b64(signingBytes), got["signing_bytes"])
	require.Equal(t, delegate, got["signer"])

	for name, arguments := range map[string]map[string]any{
		"unknown field": {"doc": map[string]any{"type": "desk/fund"}, "key": "x"},
		"unknown doc":   {"doc": map[string]any{"amount": "1"}},
		"other chain":   {"doc": map[string]any{"chain_id": "x"}},
		"incomplete":    {"doc": map[string]any{"type": "desk/fund"}},
	} {
		_, refusal := s.call("prepare_intent", arguments)
		require.NotEmpty(t, refusal, name)
	}
}

func TestRelayPassesTheSignedBytesOn(t *testing.T) {
	s := newSession(t)
	tx := sign(t, s.prepared(s.submission()), agent)
	require.Empty(t, s.node.sent)
	res, refusal := s.call("submit_intent", tx)
	require.Empty(t, refusal)
	require.Equal(t, s.prepareIntent()["intent_id"], res["intent_id"])
	require.Equal(t, false, res["already_known"])
	require.Len(t, s.node.sent, 1)
	var raw txtypes.TxRaw
	require.NoError(t, raw.Unmarshal(s.node.sent[0]))
	require.Equal(t, unb64(t, tx["body_bytes"]), raw.BodyBytes)
	require.Equal(t, unb64(t, tx["signatures"].([]string)[0]), raw.Signatures[0])
	var auth txtypes.AuthInfo
	require.NoError(t, auth.Unmarshal(raw.AuthInfoBytes))
	require.Equal(t, principal, auth.Fee.Granter)
	require.EqualValues(t, 3, auth.SignerInfos[0].Sequence)

	// The node's own code reaches the client.
	s.node.reply = &sdk.TxResponse{Codespace: "sdk", Code: 13, RawLog: "insufficient fee"}
	_, refusal = s.call("submit_intent", tx)
	require.JSONEq(t, fmt.Sprintf(`{"codespace":"sdk","code":13,"message":"insufficient fee","tx_hash":%q}`, res["tx_hash"]), refusal)
	s.node.reply = &sdk.TxResponse{Codespace: sdkerrors.RootCodespace, Code: sdkerrors.ErrTxInMempoolCache.ABCICode()}
	again, refusal := s.call("submit_intent", tx)
	require.Empty(t, refusal)
	require.Equal(t, true, again["already_known"])
	require.Equal(t, res["tx_hash"], again["tx_hash"])
	// A lost reply still names the transaction.
	s.node.fail = status.Error(codes.Unavailable, "gone")
	_, refusal = s.call("submit_intent", tx)
	require.Contains(t, refusal, res["tx_hash"])
	require.Contains(t, refusal, "may or may not")
}

func TestRelayRefusesOtherTransactions(t *testing.T) {
	s := newSession(t)
	enqueue := func() map[string]any {
		return map[string]any{"@type": "/pledge.topics.v1.MsgEnqueue", "publisher": delegate, "topic": "desk/pay", "command_id": "c1", "deadline": map[string]any{}}
	}
	good := sign(t, s.prepared(s.submission()), agent)
	unsigned := map[string]any{"body_bytes": good["body_bytes"], "auth_info_bytes": good["auth_info_bytes"], "signatures": []string{}}
	packed, err := codectypes.NewAnyWithValue(&banktypes.MsgSend{FromAddress: principal, ToAddress: delegate})
	require.NoError(t, err)
	body, err := (&txtypes.TxBody{Messages: []*codectypes.Any{packed}}).Marshal()
	require.NoError(t, err)
	send := map[string]any{"body_bytes": b64(body), "auth_info_bytes": good["auth_info_bytes"], "signatures": good["signatures"]}
	otherChain := s.submission()
	otherChain["doc"].(map[string]any)["chain_id"] = "x"
	strayFill := map[string]any{"@type": "/pledge.intents.v1.MsgFill", "executor": delegate, "intent_id": pledgeway.HashHex(nil), "fill_id": "f", "quantity": "1"}
	for name, c := range map[string]struct {
		tool string
		tx   map[string]any
	}{
		"unsigned":            {"submit_intent", unsigned},
		"another message":     {"submit_intent", send},
		"command as intent":   {"submit_intent", sign(t, s.prepared(enqueue()), agent)},
		"intent as command":   {"enqueue_command", good},
		"private key offered": {"submit_intent", map[string]any{"private_key": "x"}},
	} {
		_, refusal := s.call(c.tool, c.tx)
		require.NotEmpty(t, refusal, name)
	}
	for name, messages := range map[string][]any{
		"another chain": {otherChain}, "a fill of another intent": {s.submission(), strayFill}, "two submissions": {s.submission(), s.submission()},
	} {
		_, refusal := s.call("prepare_transaction", map[string]any{"messages": messages, "public_key": b64(agent.PubKey().Bytes()), "gas_limit": 1})
		require.NotEmpty(t, refusal, name)
	}
	require.Empty(t, s.node.sent)
}

func TestReads(t *testing.T) {
	s := newSession(t)
	res, refusal := s.call("list_intent_types", nil)
	require.Empty(t, refusal)
	require.Equal(t, "desk/fund", res["types"].([]any)[0].(map[string]any)["name"])
	res, refusal = s.call("get_mandate", map[string]any{"mandate_id": mandateID})
	require.Empty(t, refusal)
	require.Equal(t, "revoked", res["remaining"].(map[string]any)["refusal"])
	_, refusal = s.call("get_mandate", map[string]any{"mandate_id": "x"})
	require.JSONEq(t, `{"codespace":"grpc","code":5,"message":"mandate: not found"}`, refusal)
	res, refusal = s.call("read_topic", map[string]any{"topic": "desk/pay", "after": 41})
	require.Empty(t, refusal)
	require.EqualValues(t, 41, s.node.after)
	require.Equal(t, "42", res["cursor"])
	for _, arguments := range []map[string]any{{}, {"topic": "desk/pay"}, {"intent_id": "x", "tx_hash": "y"}} {
		_, refusal = s.call("get_result", arguments)
		require.NotEmpty(t, refusal)
	}
	require.Empty(t, s.node.sent)
}

// An answer arrives whatever it holds, an integer of its own or a message of a
// module that this program does not know.
func TestAnswersArrive(t *testing.T) {
	listener := bufconn.Listen(1 << 20)
	unknown := &txtypes.GetTxResponse{TxResponse: &sdk.TxResponse{Tx: &codectypes.Any{TypeUrl: "/other.v1.Thing", Value: []byte{1}}}}
	answers := map[string]proto.Message{"integer": &intents.MsgFill{IntentId: "x", Quantity: sdkmath.NewInt(95)}, "unknown": unknown}
	g := grpc.NewServer(grpc.ForceServerCodec(cdc.GRPCCodec()), grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		if err := stream.RecvMsg(&txtypes.GetTxRequest{}); err != nil {
			return err
		}
		method, _ := grpc.MethodFromServerStream(stream)
		return stream.SendMsg(answers[strings.TrimPrefix(method, "/test/")])
	}))
	go func() { _ = g.Serve(listener) }()
	t.Cleanup(g.Stop)
	conn, err := dial("passthrough:///node", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	defer conn.Close()

	var fill intents.MsgFill
	require.NoError(t, conn.Invoke(t.Context(), "/test/integer", &txtypes.GetTxRequest{}, &fill))
	require.Equal(t, "95", fill.Quantity.String())
	var tx txtypes.GetTxResponse
	require.NoError(t, conn.Invoke(t.Context(), "/test/unknown", &txtypes.GetTxRequest{}, &tx))
	require.Equal(t, "/other.v1.Thing", tx.TxResponse.Tx.TypeUrl)
}
