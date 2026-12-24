package keeper_test

import (
	"os"
	"strings"
	"testing"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/dispatch/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policykeeper "github.com/terra-money/core/v2/x/policy/keeper"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
	topicstypes "github.com/terra-money/core/v2/x/topics/types"
)

const (
	pending   = topicstypes.CommandState_COMMAND_STATE_PENDING
	succeeded = topicstypes.CommandState_COMMAND_STATE_SUCCEEDED
	rejected  = topicstypes.CommandState_COMMAND_STATE_REJECTED
)

func TestSendRefusesWhatDoesNotMatch(t *testing.T) {
	f, _ := toCounter(t)
	for name, c := range map[string]struct {
		edit func(*types.MsgSendCall)
		want error
	}{
		"another account's origin": {func(m *types.MsgSendCall) { m.Sender = stranger }, pledgeway.ErrUnauthorized},
		"unknown origin":           {func(m *types.MsgSendCall) { m.Origin = "acme/nobody" }, pledgeway.ErrNotFound},
		"unknown target":           {func(m *types.MsgSendCall) { m.Target = "acme/nobody" }, pledgeway.ErrNotFound},
		"an account as target":     {func(m *types.MsgSendCall) { m.Target = "acme/alice" }, pledgeway.ErrNotAllowed},
		"another interface":        {func(m *types.MsgSendCall) { m.Interface = "counter/2" }, pledgeway.ErrNotAllowed},
		"an unlisted method":       {func(m *types.MsgSendCall) { m.Method = "decrement" }, pledgeway.ErrNotAllowed},
		"arguments that escape":    {func(m *types.MsgSendCall) { m.Args = []byte(`{}},"reset":{"count":9}`) }, pledgeway.ErrNotAllowed},
		"arguments of two values":  {func(m *types.MsgSendCall) { m.Args = []byte(`{}{}`) }, pledgeway.ErrNotAllowed},
		"null arguments":           {func(m *types.MsgSendCall) { m.Args = []byte(`null`) }, pledgeway.ErrNotAllowed},
		"long arguments":           {func(m *types.MsgSendCall) { m.Args = make([]byte, 4_097) }, pledgeway.ErrLimit},
		"no gas":                   {func(m *types.MsgSendCall) { m.GasLimit = 0 }, pledgeway.ErrLimit},
		"too much gas":             {func(m *types.MsgSendCall) { m.GasLimit = 1_000_001 }, pledgeway.ErrLimit},
		"no deadline":              {func(m *types.MsgSendCall) { m.Deadline = pledgeway.Deadline{} }, pledgeway.ErrNotAllowed},
		"a deadline of now":        {func(m *types.MsgSendCall) { m.Deadline.Height = 10 }, pledgeway.ErrExpired},
		"a reply to an account":    {func(m *types.MsgSendCall) { m.ReplyMethod, m.ReplyGasLimit = "increment", 1 }, pledgeway.ErrNotAllowed},
		"reply gas alone":          {func(m *types.MsgSendCall) { m.ReplyGasLimit = 1 }, pledgeway.ErrNotAllowed},
	} {
		m := increment("one")
		c.edit(m)
		_, err := f.msg.SendCall(f.ctx, m)
		require.ErrorIs(t, err, c.want, name)
	}
	f.send(increment("one"))
	other := increment("one")
	other.Args = []byte(`{ }`)
	_, err := f.msg.SendCall(f.ctx, other)
	require.ErrorIs(t, err, pledgeway.ErrConflict, "other terms under a used ID")
}

func TestInjectedCommandsAreRejected(t *testing.T) {
	f, counter := toCounter(t)
	caller := types.Caller(types.Runtime_RUNTIME_NATIVE, alice).String()
	sent := f.send(increment("one"))
	inject := func(topic, id, handler string, body pledgeway.Marshaler) topicstypes.Command {
		raw, err := body.Marshal()
		require.NoError(t, err)
		_, err = f.queueMsg.Enqueue(f.ctx, &topicstypes.MsgEnqueue{Publisher: alice, Topic: topic, CommandId: id, Handler: handler, HandlerVersion: 1, Body: raw})
		require.NoError(t, err)
		res, err := f.queueMsg.Execute(f.ctx, &topicstypes.MsgExecute{Executor: worker, Topic: topic, CommandId: id})
		require.NoError(t, err)
		return res.Command
	}
	// A second command for the same call, and one in a queue with other
	// executors, do not deliver it.
	require.Equal(t, rejected, inject(queue, "copy", types.HandlerCall, &types.DeliverCall{Call: sent.Call}).State)
	f.openTopic("acme/other", alice)
	require.Equal(t, rejected, inject("acme/other", sent.Command, types.HandlerCall, &types.DeliverCall{Call: sent.Call}).State)
	require.Equal(t, -1, f.count(counter, caller))

	_, err := f.queueMsg.Enqueue(f.ctx, &topicstypes.MsgEnqueue{Publisher: alice, Topic: queue, CommandId: "none", Handler: types.HandlerCall, HandlerVersion: 1,
		Body: must(&types.DeliverCall{Call: strings.Repeat("ab", 32)})})
	require.ErrorIs(t, err, pledgeway.ErrNotFound)

	require.Equal(t, succeeded, f.run(sent.Command).State)
	require.Equal(t, rejected, inject(queue, "reply", types.HandlerReply, &types.DeliverResult{Call: sent.Call, Receipt: make([]byte, 32)}).State)
	require.Equal(t, 0, f.count(counter, caller))
}

func must(m pledgeway.Marshaler) []byte {
	b, err := m.Marshal()
	if err != nil {
		panic(err)
	}
	return b
}

// TestReplyOfAnotherCall gives the reply handler a true receipt under the
// wrong call, and a wrong receipt under the right one.
func TestReplyOfAnotherCall(t *testing.T) {
	f, contract := fromContract(t, (*fixture).deployOrigin, "on_reply")
	var calls []types.Call
	for _, op := range []string{"one", "two"} {
		m := publish(contract, op)
		m.ReplyMethod, m.ReplyGasLimit = "on_reply", 200_000
		require.NoError(t, f.emit(contract, m))
	}
	res, err := f.query.Calls(f.ctx, &types.QueryCallsRequest{Origin: "acme/contract"})
	require.NoError(t, err)
	for _, c := range res.Calls {
		f.run(c.Command)
		calls = append(calls, f.call(c.Id))
	}
	// The stored command body is what a dishonest publisher would write.
	hash, err := calls[1].Receipt.Hash()
	require.NoError(t, err)
	request := expected.CommandRequest{
		Topic: queue, CommandID: calls[0].ReplyCommand, Executor: worker, Version: 1, Body: must(&types.DeliverResult{Call: calls[0].Id, Receipt: hash}),
	}
	_, err = f.k.ReplyHandler().Handle(f.ctx, request)
	require.True(t, pledgeway.IsTerminal(err))
	require.ErrorIs(t, err, pledgeway.ErrConflict)
	request.Body = must(&types.DeliverResult{Call: calls[1].Id, Receipt: hash})
	_, err = f.k.ReplyHandler().Handle(f.ctx, request)
	require.True(t, pledgeway.IsTerminal(err))
	require.Empty(t, f.raw(contract, "count"))
}

func TestExpiredCallNeverRuns(t *testing.T) {
	f, contract := fromContract(t, (*fixture).deployOrigin, "on_reply")
	m := publish(contract, "one")
	m.Deadline = pledgeway.Deadline{Height: 12}
	m.ReplyMethod, m.ReplyGasLimit = "on_reply", 200_000
	require.NoError(t, f.emit(contract, m))
	call := f.only("acme/contract")
	f.blocks(2)
	require.Equal(t, succeeded, f.run(call.Command).State)
	call = f.call(call.Id)
	require.Equal(t, types.CallState_CALL_STATE_EXPIRED, call.State)
	require.Empty(t, f.journal())
	f.restart()
	require.Equal(t, succeeded, f.run(call.ReplyCommand).State)
	require.Contains(t, f.raw(contract, "reply"), `"succeeded":false`)
	require.Contains(t, f.raw(contract, "reply"), "the deadline has passed")
}

// TestGasIsTheCallersChoice exhausts a call's gas in the compiled cyberpunk
// contract, and shows that a stingy executor cannot cause the same.
func TestGasIsTheCallersChoice(t *testing.T) {
	f, counter := toCounter(t)
	loop := f.deploy(cyberpunkWasm, owner, object{})
	f.register(contractBinding("acme/loop", loop, "loop/1", "cpu_loop", "storage_loop"))
	for _, method := range []string{"cpu_loop", "storage_loop"} {
		m := increment(strings.ReplaceAll(method, "_", "-"))
		m.Target, m.Interface, m.Method = "acme/loop", "loop/1", method
		sent := f.send(m)
		require.Equal(t, succeeded, f.run(sent.Command).State)
		call := f.call(sent.Call)
		require.Equal(t, types.CallState_CALL_STATE_FAILED, call.State)
		require.Contains(t, call.Receipt.Error, "out of gas")
		require.EqualValues(t, gasLimit, call.Receipt.GasUsed)
	}

	sent := f.send(increment("one"))
	ctx := f.ctx.WithGasMeter(storetypes.NewGasMeter(gasLimit))
	res, err := f.queueMsg.Execute(ctx, &topicstypes.MsgExecute{Executor: worker, Topic: queue, CommandId: sent.Command})
	require.NoError(t, err)
	require.Equal(t, pending, res.Command.State)
	require.Equal(t, types.CallState_CALL_STATE_QUEUED, f.call(sent.Call).State)
	require.Equal(t, succeeded, f.run(sent.Command).State)
	require.Equal(t, 0, f.count(counter, types.Caller(types.Runtime_RUNTIME_NATIVE, alice).String()))
}

// TestDeliveryCannotReachMoney lets the compiled reflect contract, which would
// send anything for its owner, try to move coins from inside a delivery.
func TestDeliveryCannotReachMoney(t *testing.T) {
	f, _ := toCounter(t)
	contract := f.deploy(reflectWasm, owner, object{})
	f.register(contractBinding("acme/reflect", contract, "reflect/1", "reflect_msg", "reflect_sub_msg"))
	caller := types.Caller(types.Runtime_RUNTIME_NATIVE, alice).String()
	require.NoError(t, f.execute(contract, owner, object{"change_owner": object{"owner": caller}}))
	coins := sdk.NewCoins(sdk.NewInt64Coin("utusd", 1_000))
	require.NoError(t, f.bank.MintCoins(f.ctx, minter, coins))
	require.NoError(t, f.bank.SendCoinsFromModuleToAccount(f.ctx, minter, sdk.MustAccAddressFromBech32(contract), coins))

	bank := object{"bank": object{"send": object{"to_address": stranger, "amount": []object{{"denom": "utusd", "amount": "1"}}}}}
	inside := f.send(increment("victim"))
	for name, msg := range map[string]object{
		"bank":     bank,
		"bank-any": anyMsg("stargate", &banktypes.MsgSend{FromAddress: contract, ToAddress: stranger, Amount: coins}),
		"contract": {"wasm": object{"execute": object{"contract_addr": contract, "msg": encode(reflect(bank)), "funds": []object{}}}},
		"queue":    anyMsg("stargate", &topicstypes.MsgExecute{Executor: contract, Topic: queue, CommandId: inside.Command}),
		"cancel":   anyMsg("stargate", &types.MsgCancelCall{Sender: contract, Call: inside.Call}),
		"accept":   anyMsg("stargate", &types.MsgAcceptBinding{Signer: contract, Binding: "acme/reflect"}),
	} {
		m := increment(name)
		m.Target, m.Interface, m.Method, m.Args = "acme/reflect", "reflect/1", "reflect_msg", encode(object{"msgs": []object{msg}})
		sent := f.send(m)
		require.Equal(t, succeeded, f.run(sent.Command).State)
		call := f.call(sent.Call)
		require.Equal(t, types.CallState_CALL_STATE_FAILED, call.State, name)
		require.Contains(t, call.Receipt.Error, "the type or handler is not enabled", name)
	}
	require.Equal(t, coins, f.bank.GetAllBalances(f.ctx, sdk.MustAccAddressFromBech32(contract)))
	require.Equal(t, types.CallState_CALL_STATE_QUEUED, f.call(inside.Call).State)

	// Catching the error does not help either.
	m := increment("caught")
	m.Target, m.Interface, m.Method = "acme/reflect", "reflect/1", "reflect_sub_msg"
	m.Args = encode(object{"msgs": []object{{"id": 1, "msg": bank, "gas_limit": nil, "reply_on": "always"}}})
	f.run(f.send(m).Command)
	require.Equal(t, coins, f.bank.GetAllBalances(f.ctx, sdk.MustAccAddressFromBech32(contract)))
}

// TestContractCannotRunDeliveries makes a contract an executor. Halfway
// through its own work it still cannot start another contract that way.
func TestContractCannotRunDeliveries(t *testing.T) {
	f, counter := toCounter(t)
	contract := f.deployOrigin()
	topic, err := f.queueGet.Topic(f.ctx, &topicstypes.QueryTopicRequest{Id: queue})
	require.NoError(t, err)
	topic.Topic.Executors = append(topic.Topic.Executors, contract)
	_, err = f.queueMsg.UpdateTopic(f.ctx, &topicstypes.MsgUpdateTopic{Owner: owner, Topic: topic.Topic})
	require.NoError(t, err)

	sent := f.send(increment("one"))
	require.NoError(t, f.emit(contract, &topicstypes.MsgExecute{Executor: contract, Topic: queue, CommandId: sent.Command}))
	c := f.command(sent.Command)
	require.Equal(t, pending, c.State)
	require.EqualValues(t, 1, c.Attempts)
	require.Equal(t, -1, f.count(counter, types.Caller(types.Runtime_RUNTIME_NATIVE, alice).String()))
}

// TestFollowOnCallsAreBounded nests calls that each send the next one.
func TestFollowOnCallsAreBounded(t *testing.T) {
	f, contract := fromContract(t, (*fixture).deployOrigin, "send")
	m := publish(contract, "last")
	for _, op := range []string{"four", "three", "two", "one"} {
		m = &types.MsgSendCall{
			Sender: contract, OperationId: op, Origin: "acme/contract", Target: "acme/contract", Interface: "origin/1",
			Method: "send", Args: encode(anyMsg("any", m)), Deadline: pledgeway.Deadline{Height: 100}, GasLimit: gasLimit,
		}
	}
	require.NoError(t, f.emit(contract, m))
	for i, want := range []types.CallState{
		types.CallState_CALL_STATE_SUCCEEDED, types.CallState_CALL_STATE_SUCCEEDED, types.CallState_CALL_STATE_SUCCEEDED,
		// max_depth is 3, so the fourth cannot send the fifth.
		types.CallState_CALL_STATE_FAILED,
	} {
		call := f.byOperation([]string{"one", "two", "three", "four"}[i])
		require.EqualValues(t, i, call.Terms.Depth)
		f.run(call.Command)
		require.Equal(t, want, f.call(call.Id).State, i)
	}
	require.Empty(t, f.journal())
	f.restart()
}

func (f *fixture) byOperation(op string) types.Call {
	f.Helper()
	res, err := f.query.Calls(f.ctx, &types.QueryCallsRequest{Origin: "acme/contract"})
	require.NoError(f, err)
	for _, c := range res.Calls {
		if c.Terms.OperationId == op {
			return c
		}
	}
	require.Fail(f, "no call", op)
	return types.Call{}
}

func TestNativeTargetChecksTheOrigin(t *testing.T) {
	f, contract := fromContract(t, (*fixture).deployOrigin, "on_reply")
	m := publish(contract, "one")
	m.Args = publish(alice, "one").Args
	require.ErrorIs(t, f.emit(contract, m), pledgeway.ErrUnauthorized, "a message in someone else's name")

	// The module's own refusal is a durable answer.
	m = publish(contract, "two")
	m.Args = must(&topicstypes.MsgPublishEvent{Publisher: contract, OperationId: "x", Topic: journal, Schema: "other/1"})
	require.NoError(t, f.emit(contract, m))
	call := f.only("acme/contract")
	require.Equal(t, succeeded, f.run(call.Command).State)
	require.Equal(t, types.CallState_CALL_STATE_FAILED, f.call(call.Id).State)
	require.Empty(t, f.journal())
}

func TestContractErrorIsDurable(t *testing.T) {
	f, counter := toCounter(t)
	m := increment("one")
	m.Args = []byte(`{"unexpected":1}`)
	sent := f.send(m)
	require.Equal(t, succeeded, f.run(sent.Command).State)
	call := f.call(sent.Call)
	require.Equal(t, types.CallState_CALL_STATE_FAILED, call.State)
	require.Contains(t, call.Receipt.Error, "wasm/")
	require.Contains(t, call.Receipt.Error, "unexpected")
	require.Equal(t, -1, f.count(counter, types.Caller(types.Runtime_RUNTIME_NATIVE, alice).String()))
}

func TestPolicyHoldsACall(t *testing.T) {
	f, counter := toCounter(t)
	server := policykeeper.NewMsgServerImpl(f.policy)
	_, err := server.SetRules(f.ctx, &policytypes.MsgSetRules{Signer: owner, Rules: policytypes.Rules{Scope: "acme/counter", Admin: owner, Recovery: []string{alice}, RecoveryThreshold: 1, RelaxationDelayBlocks: 1}})
	require.NoError(t, err)
	_, err = server.Pause(f.ctx, &policytypes.MsgPause{Signer: owner, Scope: "acme/counter", Action: types.ActionCall, Reason: "test"})
	require.NoError(t, err)
	sent := f.send(increment("one"))
	c := f.run(sent.Command)
	require.Equal(t, pending, c.State)
	require.Contains(t, c.LastAttempt.Reason, "paused")
	require.Equal(t, -1, f.count(counter, types.Caller(types.Runtime_RUNTIME_NATIVE, alice).String()))
}

func TestOriginListsApplyAtDelivery(t *testing.T) {
	f, _ := toCounter(t)
	sent := f.send(increment("one"))
	listed := true
	f.k.SetPrincipalCheck(func(_ sdk.Context, a sdk.AccAddress) error {
		if listed && a.String() == alice {
			return pledgeway.ErrUnauthorized
		}
		return nil
	})
	require.Equal(t, pending, f.run(sent.Command).State)
	listed = false
	require.Equal(t, succeeded, f.run(sent.Command).State)
}

func TestCancelAndRequeue(t *testing.T) {
	f, counter := toCounter(t)
	caller := types.Caller(types.Runtime_RUNTIME_NATIVE, alice).String()

	sent := f.send(increment("one"))
	_, err := f.msg.CancelCall(f.ctx, &types.MsgCancelCall{Sender: stranger, Call: sent.Call})
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)
	_, err = f.msg.CancelCall(f.ctx, &types.MsgCancelCall{Sender: alice, Call: sent.Call})
	require.NoError(t, err)
	require.Equal(t, rejected, f.run(sent.Command).State)
	f.restart()

	// The topic's owner drops the command. Only the origin can bring it back.
	sent = f.send(increment("two"))
	_, err = f.queueMsg.CancelCommand(f.ctx, &topicstypes.MsgCancelCommand{Signer: owner, Topic: queue, CommandId: sent.Command})
	require.NoError(t, err)
	_, err = f.msg.RequeueCall(f.ctx, &types.MsgRequeueCall{Signer: owner, Call: sent.Call})
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)
	again, err := f.msg.RequeueCall(f.ctx, &types.MsgRequeueCall{Signer: alice, Call: sent.Call})
	require.NoError(t, err)
	require.Equal(t, succeeded, f.run(again.Command).State)
	require.Equal(t, 0, f.count(counter, caller))
	_, err = f.msg.CancelCall(f.ctx, &types.MsgCancelCall{Sender: alice, Call: sent.Call})
	require.ErrorIs(t, err, pledgeway.ErrState, "too late")
	_, err = f.msg.RequeueCall(f.ctx, &types.MsgRequeueCall{Signer: alice, Call: sent.Call})
	require.ErrorIs(t, err, pledgeway.ErrState)
}

func TestEffectStandsWhenTheReplyCannotBeQueued(t *testing.T) {
	f := newFixture(t)
	contract := f.deployOrigin()
	f.openTopic(queue, contract) // the dispatcher is missing
	f.openTopic(journal, contract)
	f.register(nativeBinding())
	f.register(contractBinding("acme/contract", contract, "origin/1", "on_reply"))
	m := publish(contract, "one")
	m.ReplyMethod, m.ReplyGasLimit = "on_reply", 200_000
	require.NoError(t, f.emit(contract, m))
	call := f.only("acme/contract")
	require.Equal(t, succeeded, f.run(call.Command).State)
	call = f.call(call.Id)
	require.Len(t, f.journal(), 1)
	require.Equal(t, types.ReplyState_REPLY_STATE_PENDING, call.ReplyState)
	require.Empty(t, call.ReplyCommand)
	f.restart()

	topic, err := f.queueGet.Topic(f.ctx, &topicstypes.QueryTopicRequest{Id: queue})
	require.NoError(t, err)
	topic.Topic.Publishers = append(topic.Topic.Publishers, types.Replier().String())
	_, err = f.queueMsg.UpdateTopic(f.ctx, &topicstypes.MsgUpdateTopic{Owner: owner, Topic: topic.Topic})
	require.NoError(t, err)
	res, err := f.msg.RequeueCall(f.ctx, &types.MsgRequeueCall{Signer: owner, Call: call.Id})
	require.NoError(t, err)
	require.Equal(t, succeeded, f.run(res.Command).State)
	require.Equal(t, "1", f.raw(contract, "count"))
}

func TestBindings(t *testing.T) {
	f, counter := toCounter(t)
	refuse := func(want error, signer string, edit func(*types.Binding)) {
		t.Helper()
		b := contractBinding("acme/new", counter, "counter/1", "increment")
		b.ChainId = chainID
		edit(&b)
		_, err := f.msg.RegisterBinding(f.ctx, &types.MsgRegisterBinding{Owner: signer, Binding: b})
		require.ErrorIs(t, err, want)
	}
	refuse(pledgeway.ErrUnauthorized, stranger, func(*types.Binding) {})
	refuse(pledgeway.ErrNotAllowed, owner, func(b *types.Binding) { b.ChainId = "columbus-5" })
	refuse(pledgeway.ErrNotFound, owner, func(b *types.Binding) { b.Address = stranger })
	refuse(pledgeway.ErrConflict, owner, func(b *types.Binding) { b.Id = "acme/counter" })
	refuse(pledgeway.ErrLimit, owner, func(b *types.Binding) { b.MaxGas = 2_000_001 })
	native := func(edit func(*types.Binding)) func(*types.Binding) {
		return func(b *types.Binding) { *b = nativeBinding(); b.ChainId = chainID; edit(b) }
	}
	refuse(pledgeway.ErrNotAllowed, owner, native(func(b *types.Binding) { b.Handler = "bank" }))
	refuse(pledgeway.ErrNotAllowed, owner, native(func(b *types.Binding) { b.Methods = []string{"send"} }))

	// A contract nobody accepts for stays unusable.
	other := f.deploy(counterWasm, alice, object{"count": 0})
	require.Equal(t, types.BindingState_BINDING_STATE_PROPOSED, f.register(contractBinding("acme/other", other, "counter/1", "increment")))
	m := increment("one")
	m.Target = "acme/other"
	_, err := f.msg.SendCall(f.ctx, m)
	require.ErrorIs(t, err, pledgeway.ErrState)
	_, err = f.msg.AcceptBinding(f.ctx, &types.MsgAcceptBinding{Signer: owner, Binding: "acme/other"})
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)
	_, err = f.msg.AcceptBinding(f.ctx, &types.MsgAcceptBinding{Signer: alice, Binding: "acme/other"})
	require.NoError(t, err)

	// A contract can accept for itself.
	contract := f.deploy(originWasm, alice, object{})
	f.register(contractBinding("acme/self", contract, "origin/1", "on_reply"))
	require.NoError(t, f.emit(contract, &types.MsgAcceptBinding{Signer: contract, Binding: "acme/self"}))

	// Calls in flight to a disabled binding fail, with a receipt.
	sent := f.send(m)
	_, err = f.msg.DisableBinding(f.ctx, &types.MsgDisableBinding{Signer: stranger, Binding: "acme/other"})
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)
	_, err = f.msg.DisableBinding(f.ctx, &types.MsgDisableBinding{Signer: alice, Binding: "acme/other"})
	require.NoError(t, err)
	require.Equal(t, succeeded, f.run(sent.Command).State)
	require.Equal(t, types.CallState_CALL_STATE_FAILED, f.call(sent.Call).State)
	_, err = f.msg.AcceptBinding(f.ctx, &types.MsgAcceptBinding{Signer: alice, Binding: "acme/other"})
	require.ErrorIs(t, err, pledgeway.ErrState)
	f.restart()
}

// TestMigrationHoldsABinding replaces a contract's code while a call waits.
func TestMigrationHoldsABinding(t *testing.T) {
	f, counter := toCounter(t)
	sent := f.send(increment("one"))
	code, err := os.ReadFile("../../../app/recoverylock/integration/testdata/catalog.wasm")
	require.NoError(t, err)
	admin := sdk.MustAccAddressFromBech32(owner)
	id, _, err := f.contracts.Create(f.ctx, admin, code, nil)
	require.NoError(t, err)
	_, err = f.contracts.Migrate(f.ctx, sdk.MustAccAddressFromBech32(counter), admin, id, []byte(`{}`))
	require.NoError(t, err)

	require.Equal(t, pending, f.run(sent.Command).State)
	res, err := f.query.Binding(f.ctx, &types.QueryBindingRequest{Id: "acme/counter"})
	require.NoError(t, err)
	require.Contains(t, res.Held, "accepted for code")
	_, err = f.msg.AcceptBinding(f.ctx, &types.MsgAcceptBinding{Signer: owner, Binding: "acme/counter"})
	require.NoError(t, err)
	require.Equal(t, succeeded, f.run(sent.Command).State)
}

func TestGenesisRefusesInconsistentState(t *testing.T) {
	f, contract := fromContract(t, (*fixture).deployOrigin, "on_reply")
	m := publish(contract, "one")
	m.ReplyMethod, m.ReplyGasLimit = "on_reply", 200_000
	require.NoError(t, f.emit(contract, m))
	f.run(f.only("acme/contract").Command)
	export := func() types.GenesisState {
		g, err := f.k.ExportGenesis(f.ctx)
		require.NoError(t, err)
		return *g
	}
	require.NoError(t, export().Validate())
	for name, edit := range map[string]func(*types.GenesisState){
		"repeated call":     func(g *types.GenesisState) { g.Calls = append(g.Calls, g.Calls[0]) },
		"repeated binding":  func(g *types.GenesisState) { g.Bindings = append(g.Bindings, g.Bindings[0]) },
		"changed terms":     func(g *types.GenesisState) { g.Calls[0].Terms.GasLimit++ },
		"changed arguments": func(g *types.GenesisState) { g.Calls[0].Args = []byte("x") },
		"lost receipt":      func(g *types.GenesisState) { g.Calls[0].Receipt = nil },
		"queued again":      func(g *types.GenesisState) { g.Calls[0].State = types.CallState_CALL_STATE_QUEUED },
		"reply forgotten":   func(g *types.GenesisState) { g.Calls[0].ReplyState = types.ReplyState_REPLY_STATE_RECEIPT },
		"lost operation":    func(g *types.GenesisState) { g.Operations = nil },
		"EVM binding":       func(g *types.GenesisState) { g.Bindings[0].Runtime = types.Runtime_RUNTIME_EVM },
		"no code":           func(g *types.GenesisState) { g.Bindings[0].CodeId = 0 },
		"zero limit":        func(g *types.GenesisState) { g.Params.MaxGas = 0 },
	} {
		g := export()
		edit(&g)
		require.Error(t, g.Validate(), name)
	}
	require.Error(t, f.k.InitGenesis(f.ctx.WithChainID("other-1"), export()))
}

func TestParams(t *testing.T) {
	f := newFixture(t)
	p := types.DefaultParams()
	p.MaxDepth = 1
	_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: owner, Params: p})
	require.Error(t, err)
	_, err = f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: authority, Params: p})
	require.NoError(t, err)
	res, err := f.query.Params(f.ctx, &types.QueryParamsRequest{})
	require.NoError(t, err)
	require.Equal(t, p, res.Params)
}
