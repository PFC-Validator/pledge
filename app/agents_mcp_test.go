package app_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/crypto/tmhash"
	"github.com/cometbft/cometbft/p2p"
	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	cmttypes "github.com/cometbft/cometbft/types"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/codec"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/cosmos-sdk/x/feegrant"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/terra-money/core/v2/app"
	agentskeeper "github.com/terra-money/core/v2/x/agents/keeper"
	agents "github.com/terra-money/core/v2/x/agents/types"
	intentskeeper "github.com/terra-money/core/v2/x/intents/keeper"
	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

// localRPC stands in for CometBFT: it holds the transactions that passed
// CheckTx until the test makes a block.
type localRPC struct {
	client.CometRPC
	d       *desk
	waiting [][]byte
	done    map[string]*coretypes.ResultTx
}

func (r *localRPC) Status(context.Context) (*coretypes.ResultStatus, error) {
	return &coretypes.ResultStatus{NodeInfo: p2p.DefaultNodeInfo{Network: r.d.chainID}}, nil
}

func (r *localRPC) BroadcastTxSync(_ context.Context, tx cmttypes.Tx) (*coretypes.ResultBroadcastTx, error) {
	res, err := r.d.CheckTx(&abci.RequestCheckTx{Tx: tx, Type: abci.CheckTxType_New})
	if err != nil {
		return nil, err
	}
	if res.Code == 0 {
		r.waiting = append(r.waiting, tx)
	}
	return &coretypes.ResultBroadcastTx{Code: res.Code, Codespace: res.Codespace, Log: res.Log, Hash: tx.Hash()}, nil
}

func (r *localRPC) Tx(_ context.Context, hash []byte, _ bool) (*coretypes.ResultTx, error) {
	if tx, ok := r.done[string(hash)]; ok {
		return tx, nil
	}
	return nil, fmt.Errorf("tx (%X) not found", hash)
}

func (r *localRPC) Block(context.Context, *int64) (*coretypes.ResultBlock, error) {
	return &coretypes.ResultBlock{Block: &cmttypes.Block{Header: cmttypes.Header{Time: r.d.now}}}, nil
}

// agentDesk is a desk with a software agent, a fee sponsor and the
// pledge-mcp program connected over its standard input and output.
type agentDesk struct {
	*desk
	rpc *localRPC
	in  io.Writer
	out *bufio.Reader
	n   int
}

func newAgentDesk(t *testing.T) *agentDesk {
	d := newDesk(t, deskChain)
	d.open()
	for _, name := range []string{"agent", "sponsor"} {
		d.keys[name] = secp256k1.GenPrivKeyFromSecret([]byte("desk " + name))
		d.do(&banktypes.MsgSend{FromAddress: d.address("buyer"), ToAddress: d.address(name), Amount: sdk.NewCoins(sdk.NewInt64Coin(dollar, 100))}, nil)
	}
	d.next()

	a := &agentDesk{desk: d, rpc: &localRPC{d: d, done: map[string]*coretypes.ResultTx{}}}
	encoding := app.MakeEncodingConfig()
	clientCtx := client.Context{}.WithClient(a.rpc).WithChainID(deskChain).WithTxConfig(encoding.TxConfig).
		WithInterfaceRegistry(encoding.InterfaceRegistry).WithCodec(encoding.Marshaler)
	d.RegisterTxService(clientCtx)
	d.RegisterTendermintService(clientCtx)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	// A node encodes its answers with this codec.
	server := grpc.NewServer(grpc.ForceServerCodec(codec.NewProtoCodec(encoding.InterfaceRegistry).GRPCCodec()))
	d.RegisterGRPCServer(server)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	binary := filepath.Join(t.TempDir(), "pledge-mcp")
	built, err := exec.Command("go", "build", "-o", binary, "../cmd/pledge-mcp").CombinedOutput()
	require.NoError(t, err, string(built))
	// Another chain's name is refused before anything is read.
	require.Error(t, exec.Command(binary, "-node", listener.Addr().String(), "-chain-id", "other").Run())
	program := exec.Command(binary, "-node", listener.Addr().String(), "-chain-id", deskChain)
	program.Stderr = os.Stderr
	in, err := program.StdinPipe()
	require.NoError(t, err)
	out, err := program.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, program.Start())
	t.Cleanup(func() {
		in.Close()
		require.NoError(t, program.Wait())
	})
	a.in, a.out = in, bufio.NewReader(out)
	a.request("initialize", map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test", "version": "1"}})
	return a
}

func (a *agentDesk) request(method string, params any) json.RawMessage {
	a.t.Helper()
	a.n++
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": a.n, "method": method, "params": params})
	require.NoError(a.t, err)
	_, err = a.in.Write(append(b, '\n'))
	require.NoError(a.t, err)
	line, err := a.out.ReadBytes('\n')
	require.NoError(a.t, err)
	var res struct {
		ID     int             `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	require.NoError(a.t, json.Unmarshal(line, &res))
	require.Equal(a.t, a.n, res.ID)
	require.Empty(a.t, res.Error)
	return res.Result
}

// tool returns the structured result, or the text of the refusal.
func (a *agentDesk) tool(name string, arguments map[string]any) (map[string]any, string) {
	a.t.Helper()
	var res struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		Structured map[string]any `json:"structuredContent"`
		IsError    bool           `json:"isError"`
	}
	require.NoError(a.t, json.Unmarshal(a.request("tools/call", map[string]any{"name": name, "arguments": arguments}), &res))
	if res.IsError {
		return nil, res.Content[0].Text
	}
	return res.Structured, ""
}

func (a *agentDesk) must(name string, arguments map[string]any) map[string]any {
	a.t.Helper()
	res, refusal := a.tool(name, arguments)
	require.Empty(a.t, refusal)
	return res
}

// commit makes a block of the waiting transactions and returns their codes.
func (a *agentDesk) commit() []*abci.ExecTxResult {
	a.t.Helper()
	a.now = a.now.Add(time.Second)
	height := a.LastBlockHeight() + 1
	res, err := a.FinalizeBlock(&abci.RequestFinalizeBlock{Height: height, Time: a.now, Txs: a.rpc.waiting})
	require.NoError(a.t, err)
	_, err = a.Commit()
	require.NoError(a.t, err)
	for i, tx := range a.rpc.waiting {
		a.rpc.done[string(tmhash.Sum(tx))] = &coretypes.ResultTx{Hash: tmhash.Sum(tx), Height: height, TxResult: *res.TxResults[i], Tx: tx}
	}
	a.rpc.waiting = nil
	return res.TxResults
}

// relay has the program prepare a transaction, signs it here with the
// sender's key, and has the program relay it with the given tool.
func (a *agentDesk) relay(tool, sender string, fee map[string]any, more map[string]any, messages ...any) (map[string]any, string) {
	a.t.Helper()
	arguments := map[string]any{"messages": messages, "public_key": a.keys[sender].PubKey().Bytes(), "gas_limit": 2_000_000}
	for _, extra := range []map[string]any{fee, more} {
		for k, v := range extra {
			arguments[k] = v
		}
	}
	prepared := a.must("prepare_transaction", arguments)
	require.Equal(a.t, a.address(sender), prepared["sender"])
	signBytes, err := base64.StdEncoding.DecodeString(prepared["sign_bytes"].(string))
	require.NoError(a.t, err)
	signature, err := a.keys[sender].Sign(signBytes)
	require.NoError(a.t, err)
	return a.tool(tool, map[string]any{"body_bytes": prepared["body_bytes"], "auth_info_bytes": prepared["auth_info_bytes"], "signatures": [][]byte{signature}})
}

// grant lends the agent two advances of the funder's money, but not three.
func (a *agentDesk) grant(nonce, beneficiary string) string {
	a.t.Helper()
	var res agents.MsgGrantMandateResponse
	a.do(&agents.MsgGrantMandate{Granter: a.address("funder"), Terms: agents.MandateTerms{
		ChainId: deskChain, Principal: a.address("funder"), Delegate: a.address("agent"), FeeSponsor: a.address("sponsor"), Nonce: nonce,
		Scope: agents.Scope{Vaults: []string{deskVault}, Actions: []string{expected.ActionConsume}, Handlers: []string{expected.HandlerFund},
			Beneficiaries: []string{a.address(beneficiary)}, Limits: []agents.Limit{{Denom: dollar, MaxPerOperation: math.NewInt(95), MaxTotal: math.NewInt(200)}},
			Expires: pledgeway.Deadline{UnixTime: a.now.Add(24 * time.Hour).Unix()}},
	}}, &res)
	return res.MandateId
}

// docFor is the instruction as a native client builds it.
func (a *agentDesk) docFor(mandate, name, approval string) intents.IntentDoc {
	doc := a.instruct(name, approval).Doc
	doc.Nonce = agents.NoncePrefix(mandate) + name
	return doc
}

// prepare has the program build the same instruction.
func (a *agentDesk) prepare(mandate, name, approval string) map[string]any {
	a.t.Helper()
	return a.must("prepare_intent", map[string]any{
		"mandate_id": mandate,
		"payload_json": map[string]any{"obligation": "desk/" + name, "vault": deskVault, "reservation": "desk/" + name + "-advance",
			"supplier": a.address("supplier"), "denom": dollar, "amount": "95", "approval": approval},
		"doc": map[string]any{"type": "desk/fund", "type_version": 1, "nonce": name, "denom": dollar, "quantity": "95",
			"deadline": map[string]any{"unix_time": fmt.Sprint(deskStart.Add(48 * time.Hour).Unix())}, "executors": []string{a.address("relay")}},
	})
}

func (a *agentDesk) submission(sender, mandate string, doc any) map[string]any {
	return map[string]any{"@type": "/pledge.agents.v1.MsgSubmitDelegated", "submitter": a.address(sender), "mandate_id": mandate, "doc": doc}
}

func (a *agentDesk) enqueue(name, intent string) {
	a.t.Helper()
	res, refusal := a.relay("enqueue_command", "relay", nil,
		map[string]any{"fill": map[string]any{"intent_id": intent, "fill_id": "advance", "quantity": "95"}},
		map[string]any{"@type": "/pledge.topics.v1.MsgEnqueue", "publisher": a.address("relay"), "topic": deskTopic, "command_id": name, "deadline": map[string]any{}})
	require.Empty(a.t, refusal)
	require.Equal(a.t, name, res["command_id"])
	require.Zero(a.t, a.commit()[0].Code)
}

func (a *agentDesk) execute(name string) error {
	return a.try(&topics.MsgExecute{Executor: a.address("relay"), Topic: deskTopic, CommandId: name}, nil)
}

// send signs a transaction as a client without MCP does, and commits it.
func (a *agentDesk) send(sender string, msgs ...sdk.Msg) {
	a.t.Helper()
	config := app.MakeEncodingConfig().TxConfig
	account := a.Keepers.AccountKeeper.GetAccount(a.ctx(), a.addr(sender))
	tx, err := simtestutil.GenSignedMockTx(rand.New(rand.NewSource(1)), config, msgs, sdk.NewCoins(), 2_000_000, deskChain,
		[]uint64{account.GetAccountNumber()}, []uint64{account.GetSequence()}, a.keys[sender])
	require.NoError(a.t, err)
	raw, err := config.TxEncoder()(tx)
	require.NoError(a.t, err)
	res, err := a.rpc.BroadcastTxSync(context.Background(), raw)
	require.NoError(a.t, err)
	require.Zero(a.t, res.Code, res.Log)
	done := a.commit()[0]
	require.Zero(a.t, done.Code, done.Log)
}

// native answers a query as gRPC would, from committed state.
func (a *agentDesk) native(mandate string) (left agents.QueryRemainingResponse) {
	a.t.Helper()
	res, err := agentskeeper.NewQueryServerImpl(a.Keepers.AgentsKeeper).Remaining(a.ctx(), &agents.QueryRemainingRequest{Id: mandate})
	require.NoError(a.t, err)
	return *res
}

func (a *agentDesk) left(mandate string) string {
	a.t.Helper()
	b, err := json.Marshal(a.must("get_mandate", map[string]any{"mandate_id": mandate})["remaining"])
	require.NoError(a.t, err)
	left := a.native(mandate)
	own, err := a.GetAppCodec().MarshalJSON(&left)
	require.NoError(a.t, err)
	require.JSONEq(a.t, string(own), string(b))
	return left.Allowances[0].Remaining.String()
}

// AG1 and AG2: one payment from each client, and a duplicate of each sent
// through the other.
func TestAgentMCPAndNativeAgree(t *testing.T) {
	a := newAgentDesk(t)
	mandate := a.grant("one", "supplier")
	first, second, third := a.approve("R1"), a.approve("R2"), a.approve("R3")
	a.next()
	before := a.balance("supplier")
	types := a.must("list_intent_types", map[string]any{"namespace": "desk"})
	require.Len(t, types["types"], 1)

	// Native: the agent sends the message itself.
	doc := a.docFor(mandate, "R1", first)
	_, native, err := doc.SigningBytes()
	require.NoError(t, err)
	a.send("agent", &agents.MsgSubmitDelegated{Submitter: a.address("agent"), MandateId: mandate, Doc: doc})
	a.send("relay", &intents.MsgFill{Executor: a.address("relay"), IntentId: native, FillId: "advance", Quantity: math.NewInt(95)})
	require.Equal(t, before+95, a.balance("supplier"))
	require.Equal(t, "105", a.left(mandate))

	// The same terms through MCP are the same intent and pay nothing more.
	docJSON, err := a.GetAppCodec().MarshalJSON(&doc)
	require.NoError(t, err)
	again, refusal := a.relay("submit_intent", "agent", nil, nil, a.submission("agent", mandate, json.RawMessage(docJSON)))
	require.Empty(t, refusal)
	require.Equal(t, native, again["intent_id"])
	require.Zero(t, a.commit()[0].Code)
	require.Equal(t, "105", a.left(mandate))
	result := a.must("get_result", map[string]any{"tx_hash": again["tx_hash"]})["transaction"].(map[string]any)
	require.EqualValues(t, 0, result["code"])
	require.Equal(t, true, result["responses"].([]any)[0].(map[string]any)["existing"])

	// MCP: prepared, relayed and queued by the program.
	prepared := a.prepare(mandate, "R2", second)
	sent, refusal := a.relay("submit_intent", "agent", nil, nil, a.submission("agent", mandate, prepared["doc"]))
	require.Empty(t, refusal)
	require.Equal(t, prepared["intent_id"], sent["intent_id"])
	require.Zero(t, a.commit()[0].Code)
	id := sent["intent_id"].(string)
	a.enqueue("R2", id)
	require.NoError(t, a.execute("R2"))
	a.next()
	require.Equal(t, before+190, a.balance("supplier"))
	require.Equal(t, "10", a.left(mandate))

	// Both clients read the same result, and the topic resumes at a cursor.
	command := a.must("get_result", map[string]any{"topic": deskTopic, "command_id": "R2"})["command"].(map[string]any)
	require.Equal(t, "COMMAND_STATE_SUCCEEDED", command["state"])
	seen := a.must("get_result", map[string]any{"intent_id": id})["intent"].(map[string]any)
	own, err := intentskeeper.NewQueryServerImpl(a.Keepers.IntentsKeeper).Intent(a.ctx(), &intents.QueryIntentRequest{Id: id})
	require.NoError(t, err)
	ownJSON, err := a.GetAppCodec().MarshalJSON(own)
	require.NoError(t, err)
	seenJSON, err := json.Marshal(seen)
	require.NoError(t, err)
	require.JSONEq(t, string(ownJSON), string(seenJSON))
	page := a.must("read_topic", map[string]any{"topic": deskTopic, "after": 0, "limit": 1})
	require.Len(t, page["entries"], 1)
	var cursor int
	_, err = fmt.Sscan(page["cursor"].(string), &cursor)
	require.NoError(t, err)
	page = a.must("read_topic", map[string]any{"topic": deskTopic, "after": cursor})
	require.NotEmpty(t, page["entries"])

	// A duplicate of the MCP intent through the native client.
	var doc2 intents.IntentDoc
	raw, err := json.Marshal(prepared["doc"])
	require.NoError(t, err)
	require.NoError(t, a.GetAppCodec().UnmarshalJSON(raw, &doc2))
	var dup agents.MsgSubmitDelegatedResponse
	a.do(&agents.MsgSubmitDelegated{Submitter: a.address("agent"), MandateId: mandate, Doc: doc2}, &dup)
	require.True(t, dup.Existing)
	require.Equal(t, id, dup.IntentId)

	// The third payment is over the total.
	err = a.try(&agents.MsgSubmitDelegated{Submitter: a.address("agent"), MandateId: mandate, Doc: a.docFor(mandate, "R3", third)}, nil)
	require.ErrorIs(t, err, pledgeway.ErrInsufficient)
	require.Equal(t, before+190, a.balance("supplier"))
}

// A mandate for another recipient is refused in the vault, before the debit.
func TestAgentCannotPayAnotherRecipient(t *testing.T) {
	a := newAgentDesk(t)
	mandate := a.grant("other", "servicer")
	approval := a.approve("R1")
	before, vault := a.balance("supplier"), a.balance("funder")
	var res agents.MsgSubmitDelegatedResponse
	a.do(&agents.MsgSubmitDelegated{Submitter: a.address("agent"), MandateId: mandate, Doc: a.docFor(mandate, "R1", approval)}, &res)
	err := a.try(&intents.MsgFill{Executor: a.address("relay"), IntentId: res.IntentId, FillId: "advance", Quantity: math.NewInt(95)}, nil)
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)
	require.Equal(t, before, a.balance("supplier"))
	require.Equal(t, vault, a.balance("funder"))
}

// AG3, first half.
func TestAgentRevokedBetweenEnqueueAndExecution(t *testing.T) {
	a := newAgentDesk(t)
	mandate, approval := a.grant("one", "supplier"), a.approve("R1")
	a.next()
	before := a.balance("supplier")
	sent, refusal := a.relay("submit_intent", "agent", nil, nil, a.submission("agent", mandate, a.prepare(mandate, "R1", approval)["doc"]))
	require.Empty(t, refusal)
	require.Zero(t, a.commit()[0].Code)
	a.enqueue("R1", sent["intent_id"].(string))
	a.do(&agents.MsgRevokeMandate{Signer: a.address("funder"), MandateId: mandate, Reason: "lost device"}, nil)
	// The execution itself is recorded, so it is not an error.
	require.NoError(t, a.execute("R1"))
	a.next()
	command := a.must("get_result", map[string]any{"topic": deskTopic, "command_id": "R1"})["command"].(map[string]any)
	require.Equal(t, "COMMAND_STATE_REJECTED", command["state"])
	require.Contains(t, command["reason"], "pledgeway/")
	require.Equal(t, before, a.balance("supplier"))
	held, err := a.Keepers.CollateralKeeper.GetReservation(a.ctx(), "desk/R1-advance")
	require.NoError(t, err)
	require.Equal(t, "95", held.Remaining.String())
}

// AG3, second half: the sponsor's allowance is too small, so another account
// pays the fee for the delegate's same signature.
func TestAgentFeeSponsorFails(t *testing.T) {
	a := newAgentDesk(t)
	mandate, approval := a.grant("one", "supplier"), a.approve("R1")
	allowance, err := feegrant.NewMsgGrantAllowance(&feegrant.BasicAllowance{SpendLimit: sdk.NewCoins(sdk.NewInt64Coin(dollar, 5))}, a.addr("sponsor"), a.addr("agent"))
	require.NoError(t, err)
	a.do(allowance, nil)
	a.next()
	prepared := a.prepare(mandate, "R1", approval)
	signingBytes, err := base64.StdEncoding.DecodeString(prepared["signing_bytes"].(string))
	require.NoError(t, err)
	signature, err := a.keys["agent"].Sign(signingBytes)
	require.NoError(t, err)
	submission := func(sender string) map[string]any {
		m := a.submission(sender, mandate, prepared["doc"])
		m["public_key"], m["signature"] = a.keys["agent"].PubKey().Bytes(), signature
		return m
	}
	sponsored := map[string]any{"fee": "10" + dollar, "fee_granter": a.address("sponsor")}
	_, refusal := a.relay("submit_intent", "agent", sponsored, nil, submission("agent"))
	require.Contains(t, refusal, "fee")
	a.commit()
	require.Equal(t, "200", a.left(mandate))

	relay, sponsor, agent := a.balance("relay"), a.balance("sponsor"), a.balance("agent")
	sent, refusal := a.relay("submit_intent", "relay", map[string]any{"fee": "10" + dollar}, nil, submission("relay"))
	require.Empty(t, refusal)
	require.Equal(t, prepared["intent_id"], sent["intent_id"])
	require.Zero(t, a.commit()[0].Code)
	require.Equal(t, []int64{relay - 10, sponsor, agent}, []int64{a.balance("relay"), a.balance("sponsor"), a.balance("agent")})
	require.Equal(t, "105", a.left(mandate))
	seen := a.must("get_result", map[string]any{"intent_id": sent["intent_id"]})["intent"].(map[string]any)
	require.NotEmpty(t, seen["intent"])
}
