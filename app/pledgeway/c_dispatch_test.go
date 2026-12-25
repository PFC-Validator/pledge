package pledgeway_test

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"testing"

	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	dispatch "github.com/terra-money/core/v2/x/dispatch/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	policy "github.com/terra-money/core/v2/x/policy/types"
	topics "github.com/terra-money/core/v2/x/topics/types"
)

const cQueue = "fund/calls"

// cCalls is a vault, a contract that sends whatever it is told to (origin),
// and one that only counts.
type cCalls struct {
	*R1
	origin, counter string
}

func (d cCalls) with(c *Chain) cCalls { return cCalls{d.R1.With(c), d.origin, d.counter} }

func cDeploy(c *Chain, file, init string) string {
	c.t.Helper()
	code, err := os.ReadFile(file)
	require.NoError(c.t, err)
	funder := c.Actor("funder").String()
	id := Must[wasmtypes.MsgStoreCodeResponse](c, &wasmtypes.MsgStoreCode{Sender: funder, WASMByteCode: code}).CodeID
	return Must[wasmtypes.MsgInstantiateContractResponse](c, &wasmtypes.MsgInstantiateContract{Sender: funder, Admin: funder, CodeID: id, Label: "c", Msg: []byte(init)}).Address
}

func cNewCalls(t *testing.T) cCalls {
	c := New(t)
	r := cVault(NewR1(c), 10_000)
	d := cCalls{R1: r}
	d.counter = cDeploy(c, "../../integration-tests/src/contracts/counter.wasm", `{"count":0}`)
	d.origin = cDeploy(c, "../../x/dispatch/keeper/testdata/origin.wasm", fmt.Sprintf(`{"sender":"%s","funds":[]}`, dispatch.Replier()))
	funder := c.Actor("funder").String()
	rules := r.VaultRules()
	rules.Scope = "fund/contract"
	rules.Grants = append(rules.Grants, policy.Grant{Principal: d.origin, MaxAmount: cInt(500), Actions: []string{"collateral.reserve", "collateral.withdraw", "collateral.consume"}})
	c.OK(&collateral.MsgCreateVault{Owner: funder, Id: rules.Scope, Handlers: []string{"obligations.fund"}, Denoms: []string{Denom}, Backend: collateral.Backend_BACKEND_ESCROW})
	c.OK(&policy.MsgSetRules{Signer: funder, Rules: rules})
	c.OK(bDepositMsg(c, "funder", "contract", rules.Scope, 5_000))
	c.OK(&banktypes.MsgSend{FromAddress: funder, ToAddress: d.origin, Amount: sdk.NewCoins(sdk.NewInt64Coin(Denom, 1_000))})
	c.OK(&topics.MsgCreateTopic{Owner: funder, Topic: topics.Topic{Id: cQueue, Visibility: topics.Visibility_VISIBILITY_PUBLIC,
		Publishers: []string{funder, d.origin, dispatch.Replier().String()}, Executors: []string{c.Actor("worker").String(), d.origin},
		Handlers: []string{dispatch.HandlerCall, dispatch.HandlerReply}}})
	for _, b := range []dispatch.Binding{
		{Id: "fund/counter", Runtime: dispatch.Runtime_RUNTIME_WASM, Address: d.counter, Interface: "counter/1", Methods: []string{"increment"}},
		{Id: "fund/origin", Runtime: dispatch.Runtime_RUNTIME_WASM, Address: d.origin, Interface: "origin/1", Methods: []string{"on_reply", "send", "jam", "unjam"}},
		{Id: "fund/native", Runtime: dispatch.Runtime_RUNTIME_NATIVE, Handler: "pledgeway", Interface: "pledgeway/1", Methods: []string{"reserve"}},
	} {
		b.ChainId, b.Topic, b.MaxArgsBytes, b.MaxResultBytes, b.MaxGas = ChainID, cQueue, 4_096, 1_024, 1_000_000
		c.OK(&dispatch.MsgRegisterBinding{Owner: funder, Binding: b})
	}
	c.OK(&dispatch.MsgRegisterBinding{Owner: funder, Binding: dispatch.Binding{Id: "fund/me", ChainId: ChainID, Runtime: dispatch.Runtime_RUNTIME_NATIVE, Address: funder, Interface: "account/1"}})
	return d
}

func cAny(t testing.TB, m proto.Message) string {
	value, err := proto.Marshal(m)
	require.NoError(t, err)
	b, err := json.Marshal(map[string]any{"any": map[string]any{"type_url": "/" + proto.MessageName(m), "value": value}})
	require.NoError(t, err)
	return string(b)
}

// emit has the contract send a message of its own, outside any delivery.
func (d cCalls) emit(msg string) error {
	_, err := d.Tx(&wasmtypes.MsgExecuteContract{Sender: d.Actor("stranger").String(), Contract: d.origin, Msg: []byte(`{"send":` + msg + `}`)})
	return err
}

func (d cCalls) state(contract, key string) string {
	return string(d.App.Keepers.WasmKeeper.QueryRaw(d.Ctx, sdk.MustAccAddressFromBech32(contract), []byte(key)))
}

// increments adds up the counts of all callers. A caller's first call makes its
// count and leaves it at zero.
func (d cCalls) increments() (n int) {
	d.t.Helper()
	d.App.Keepers.WasmKeeper.IterateContractState(d.Ctx, sdk.MustAccAddressFromBech32(d.counter), func(_, value []byte) bool {
		var one struct {
			Count int `json:"count"`
		}
		require.NoError(d.t, json.Unmarshal(value, &one))
		n += one.Count
		return false
	})
	return n
}

func (d cCalls) send(id, target, face, method, args string) *dispatch.MsgSendCall {
	return &dispatch.MsgSendCall{Sender: d.Actor("funder").String(), OperationId: id, Origin: "fund/me", Target: target, Interface: face,
		Method: method, Args: []byte(args), Deadline: d.In(1_000), GasLimit: 900_000}
}

func (d cCalls) execute(command string) topics.Command {
	d.t.Helper()
	return Must[topics.MsgExecuteResponse](d.Chain, &topics.MsgExecute{Executor: d.Actor("worker").String(), Topic: cQueue, CommandId: command}).Command
}

func (d cCalls) call(id string) dispatch.Call {
	d.t.Helper()
	res, err := dispatch.NewQueryClient(d.QueryHelper).Call(d.Ctx, &dispatch.QueryCallRequest{Id: id})
	require.NoError(d.t, err)
	return res.Call
}

func (d cCalls) reserveArgs(id string, amount int64) []byte {
	b, err := proto.Marshal(&collateral.MsgReserve{Signer: d.origin, Id: id, Vault: "fund/contract", Amount: sdk.NewInt64Coin(Denom, amount),
		Beneficiary: d.Actor("supplier").String(), Purpose: "fund/purpose", Handler: "obligations.fund", Expires: pledgeway.Deadline{Height: 100_000}})
	require.NoError(d.t, err)
	return b
}

// A contract that a delivery reaches can pay nobody, whatever it sends, and
// a contract cannot start a delivery.
func TestC_DeliveryNeverMovesMoney(t *testing.T) {
	d := cNewCalls(t)
	mallory := d.Actor("mallory").String()
	coins := sdk.NewCoins(sdk.NewInt64Coin(Denom, 10))
	bank := &banktypes.MsgSend{FromAddress: d.origin, ToAddress: mallory, Amount: coins}
	inner, err := codectypes.NewAnyWithValue(bank)
	require.NoError(t, err)
	n := cReserved(d.R1, "D1", "supplier", 500)
	bSubmit(n, "D1")
	waiting := Must[dispatch.MsgSendCallResponse](d.Chain, d.send("waiting", "fund/counter", "counter/1", "increment", `{}`))
	withdraw := &collateral.MsgWithdraw{Signer: d.origin, OperationId: "w", Vault: "fund/contract", Recipient: d.origin, Amount: sdk.NewInt64Coin(Denom, 10)}
	execute := fmt.Sprintf(`{"wasm":{"execute":{"contract_addr":"%s","msg":"eyJpbmNyZW1lbnQiOnt9fQ==","funds":[]}}}`, d.counter)
	for name, msg := range map[string]struct {
		text    string
		outside bool // it works when no delivery is running
	}{
		"bank":              {fmt.Sprintf(`{"bank":{"send":{"to_address":"%s","amount":[{"denom":"%s","amount":"10"}]}}}`, mallory, Denom), true},
		"burn":              {fmt.Sprintf(`{"bank":{"burn":{"amount":[{"denom":"%s","amount":"10"}]}}}`, Denom), true},
		"any bank":          {cAny(t, bank), true},
		"authz":             {cAny(t, &authz.MsgExec{Grantee: d.origin, Msgs: []*codectypes.Any{inner}}), true},
		"another contract":  {execute, true},
		"any contract":      {cAny(t, &wasmtypes.MsgExecuteContract{Sender: d.origin, Contract: d.counter, Msg: []byte(`{"increment":{}}`), Funds: coins}), true},
		"withdraw":          {cAny(t, withdraw), true},
		"fill":              {cAny(t, &intents.MsgFill{Executor: d.origin, IntentId: n.Intent, FillId: "f", Quantity: cInt(500)}), true},
		"a queued command":  {cAny(t, &topics.MsgExecute{Executor: d.origin, Topic: cQueue, CommandId: waiting.Command}), true}, // the attempt is recorded and runs nothing
		"a direct reserve":  {cAny(t, &collateral.MsgReserve{Signer: d.origin, Id: "fund/x", Vault: "fund/contract", Amount: coins[0], Beneficiary: mallory, Purpose: "p", Handler: "obligations.fund", Expires: pledgeway.Deadline{Height: 100_000}}), true},
		"ibc":               {fmt.Sprintf(`{"ibc":{"transfer":{"channel_id":"channel-0","to_address":"x","amount":{"denom":"%s","amount":"10"},"timeout":{"timestamp":"9999999999999999999"}}}}`, Denom), false},
		"someone's message": {cAny(t, &banktypes.MsgSend{FromAddress: d.Actor("funder").String(), ToAddress: mallory, Amount: coins}), false},
	} {
		d.Fork(t, name, func(t *testing.T, c *Chain) {
			d := d.with(c)
			sent := Must[dispatch.MsgSendCallResponse](c, d.send("op", "fund/origin", "origin/1", "send", msg.text))
			before, held, count := bSnap(c), c.State("collateral", "intents", "obligations"), d.increments()
			balance := c.Balance(sdk.MustAccAddressFromBech32(d.origin), Denom)
			d.execute(sent.Command)
			require.NotEqual(t, dispatch.CallState_CALL_STATE_SUCCEEDED, d.call(sent.Call).State)
			bUnmoved(c, before)
			require.Equal(t, held, c.State("collateral", "intents", "obligations"))
			require.Equal(t, balance, c.Balance(sdk.MustAccAddressFromBech32(d.origin), Denom))
			require.Equal(t, count, d.increments())
			require.Equal(t, topics.CommandState_COMMAND_STATE_PENDING, d.command(waiting.Command).State)

			// The same message outside a delivery shows that the guard, and not
			// a mistake here, stopped it.
			err := d.emit(msg.text)
			require.Equal(t, msg.outside, err == nil, "outside a delivery: %v", err)
			if name == "a queued command" {
				require.Equal(t, count, d.increments())
			}
		})
	}
}

func (d cCalls) command(id string) topics.Command {
	d.t.Helper()
	res, err := d.Topics().Command(d.Ctx, &topics.QueryCommandRequest{Topic: cQueue, CommandId: id})
	require.NoError(d.t, err)
	return res.Command
}

// DI1 and DI2: one reservation and one callback for a call, through a
// callback that fails, repeated and forged commands, and a restart.
func TestC_CallHasOneEffectAndOneReply(t *testing.T) {
	d := cNewCalls(t)
	msg := &dispatch.MsgSendCall{Sender: d.origin, OperationId: "one", Origin: "fund/origin", Target: "fund/native", Interface: "pledgeway/1",
		Method: "reserve", Args: d.reserveArgs("fund/held", 400), Deadline: d.In(1_000), GasLimit: 1_000_000, ReplyMethod: "on_reply", ReplyGasLimit: 500_000}
	forged := *msg
	forged.Sender = d.Actor("mallory").String()
	d.Fails(&forged, pledgeway.ErrUnauthorized, "an injected origin")
	forged.Sender, forged.Origin = d.Actor("mallory").String(), "fund/me"
	d.Fails(&forged, pledgeway.ErrUnauthorized, "another's binding")
	mismatch := *msg
	mismatch.Interface = "pledgeway/2"
	require.Error(t, d.emit(cAny(t, &mismatch)))
	theirs, err := proto.Marshal(&collateral.MsgReserve{Signer: d.Actor("funder").String(), Id: "fund/theirs", Vault: "fund/contract", Amount: sdk.NewInt64Coin(Denom, 4_000),
		Beneficiary: d.origin, Purpose: "p", Handler: "obligations.fund", Expires: d.In(5_000)})
	require.NoError(t, err)
	other := *msg
	other.OperationId, other.Args = "two", theirs
	if err := d.emit(cAny(t, &other)); err == nil {
		calls, err := dispatch.NewQueryClient(d.QueryHelper).Calls(d.Ctx, &dispatch.QueryCallsRequest{Origin: "fund/origin"})
		require.NoError(t, err)
		d.execute(calls.Calls[0].Command)
		require.NotEqual(t, dispatch.CallState_CALL_STATE_SUCCEEDED, d.call(calls.Calls[0].Id).State, "a call reserved with the owner's authority")
	}

	require.NoError(t, d.emit(cAny(t, msg)))
	require.NoError(t, d.emit(cAny(t, msg)), "an exact retry")
	res, err := dispatch.NewQueryClient(d.QueryHelper).Calls(d.Ctx, &dispatch.QueryCallsRequest{Origin: "fund/origin"})
	require.NoError(t, err)
	var one dispatch.Call
	for _, c := range res.Calls {
		if c.Terms.OperationId == "one" {
			require.Empty(t, one.Id, "two calls for one operation")
			one = c
		}
	}
	d.Fails(&topics.MsgExecute{Executor: d.Actor("mallory").String(), Topic: cQueue, CommandId: one.Command}, nil)
	d.OK(&wasmtypes.MsgExecuteContract{Sender: d.Actor("stranger").String(), Contract: d.origin, Msg: []byte(`{"jam":{}}`)})

	// A copy of the command under another name, by an allowed publisher.
	body := d.command(one.Command)
	copied := &topics.MsgEnqueue{Publisher: d.Actor("funder").String(), Topic: cQueue, CommandId: "copy", Handler: dispatch.HandlerCall, HandlerVersion: 1, Body: cBody(t, d, body)}
	d.OK(copied)
	require.Equal(t, topics.CommandState_COMMAND_STATE_REJECTED, d.execute("copy").State)
	d.execute(one.Command)
	held := func() int64 {
		res, err := d.Chain.Collateral().Reservation(d.Ctx, &collateral.QueryReservationRequest{Id: "fund/held"})
		require.NoError(t, err)
		return res.Reservation.Remaining.Int64()
	}
	require.EqualValues(t, 400, held())
	one = d.call(one.Id)
	require.Equal(t, dispatch.CallState_CALL_STATE_SUCCEEDED, one.State)
	for range 2 {
		require.Equal(t, topics.CommandState_COMMAND_STATE_PENDING, d.execute(one.ReplyCommand).State, "a jammed callback")
	}
	d.Fails(&dispatch.MsgRequeueCall{Signer: d.Actor("funder").String(), Call: one.Id}, nil, "while its command is pending")
	d.Fails(&dispatch.MsgCancelCall{Sender: d.origin, Call: one.Id}, nil)
	ledger := bLedger(d.Chain, "fund/contract")
	cRestart(d.Chain)
	d.OK(&wasmtypes.MsgExecuteContract{Sender: d.Actor("stranger").String(), Contract: d.origin, Msg: []byte(`{"unjam":{}}`)})
	d.execute(one.Command)
	for range 3 {
		d.execute(one.ReplyCommand)
	}
	require.Equal(t, "1", d.state(d.origin, "count"))
	require.EqualValues(t, 400, held())
	require.Equal(t, ledger, bLedger(d.Chain, "fund/contract"))
	require.Equal(t, int64(400), ledger[2])
}

// cBody is the body of a queued command, read back from the topic's log.
func cBody(t *testing.T, d cCalls, cmd topics.Command) []byte {
	t.Helper()
	b, err := proto.Marshal(&dispatch.DeliverCall{Call: d.firstCall("one")})
	require.NoError(t, err)
	require.NotEmpty(t, cmd.CommandId)
	return b
}

func (d cCalls) firstCall(operation string) string {
	res, err := dispatch.NewQueryClient(d.QueryHelper).Calls(d.Ctx, &dispatch.QueryCallsRequest{Origin: "fund/origin"})
	require.NoError(d.t, err)
	for _, c := range res.Calls {
		if c.Terms.OperationId == operation {
			return c.Id
		}
	}
	return ""
}

// DI3: random calls that succeed, fail, run out of gas, expire or are
// cancelled, delivered in any order by commands that repeat. The counter
// shows how many really ran.
func TestC_RandomCalls(t *testing.T) {
	for _, seed := range cSeeds(41, 42) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { cRandomCalls(t, rand.New(rand.NewSource(seed))) })
	}
}

func cRandomCalls(t *testing.T, rng *rand.Rand) {
	d := cNewCalls(t)
	type call struct {
		id, command string
		state       dispatch.CallState
		deadline    int64
		runs        bool
	}
	var calls []*call
	ran := 0
	counts := map[string]int{}
	for step := range 500 {
		switch op := rng.Intn(10); {
		case op < 3:
			m := d.send(fmt.Sprint("r", step), "fund/counter", "counter/1", "increment", `{}`)
			c := &call{state: dispatch.CallState_CALL_STATE_QUEUED, runs: true}
			if rng.Intn(4) == 0 {
				m.GasLimit, c.runs = 1_000, false
			} else if rng.Intn(4) == 0 {
				m.Args, c.runs = []byte(`{"no":1}`), true
			}
			m.Deadline = d.In(1 + rng.Int63n(30))
			c.deadline = m.Deadline.Height
			sent := Must[dispatch.MsgSendCallResponse](d.Chain, m)
			again := Must[dispatch.MsgSendCallResponse](d.Chain, m)
			require.Equal(t, sent, again)
			c.id, c.command = sent.Call, sent.Command
			calls = append(calls, c)
		case op < 7 && len(calls) > 0:
			c := calls[rng.Intn(len(calls))]
			d.execute(c.command)
			got := d.call(c.id).State
			if c.state != dispatch.CallState_CALL_STATE_QUEUED {
				require.Equal(t, c.state, got, "step %d: an outcome changed", step)
				break
			}
			switch {
			case d.Height() >= c.deadline:
				require.Equal(t, dispatch.CallState_CALL_STATE_EXPIRED, got)
			case !c.runs:
				require.Equal(t, dispatch.CallState_CALL_STATE_FAILED, got)
			case got == dispatch.CallState_CALL_STATE_SUCCEEDED:
				ran++
			}
			c.state = got
			counts[got.String()]++
		case op == 7 && len(calls) > 0:
			c := calls[rng.Intn(len(calls))]
			_, err := d.Tx(&dispatch.MsgCancelCall{Sender: d.Actor("funder").String(), Call: c.id})
			if c.state == dispatch.CallState_CALL_STATE_QUEUED {
				require.NoError(t, err)
				c.state = dispatch.CallState_CALL_STATE_CANCELLED
				counts["cancelled"]++
			} else if c.state != dispatch.CallState_CALL_STATE_CANCELLED {
				require.Error(t, err)
			}
		case op == 8 && rng.Intn(12) == 0:
			cRestart(d.Chain)
			counts["restarts"]++
		default:
			d.NextBlock(1 + rng.Int63n(3))
		}
		require.Equal(t, max(ran-1, 0), d.increments(), "step %d", step)
	}
	t.Log(counts)
	require.NotZero(t, ran)
}
