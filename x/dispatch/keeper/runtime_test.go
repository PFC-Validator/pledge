package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/dispatch/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	topicstypes "github.com/terra-money/core/v2/x/topics/types"
)

// toCounter is a native account that calls the compiled counter contract.
func toCounter(t *testing.T) (*fixture, string) {
	f := newFixture(t)
	counter := f.deployCounter()
	f.openTopic(queue, alice, stranger)
	require.Equal(t, types.BindingState_BINDING_STATE_ACTIVE, f.register(contractBinding("acme/counter", counter, "counter/1", "increment", "reset")))
	require.Equal(t, types.BindingState_BINDING_STATE_PROPOSED, f.register(accountBinding("acme/alice", alice)))
	_, err := f.msg.AcceptBinding(f.ctx, &types.MsgAcceptBinding{Signer: alice, Binding: "acme/alice"})
	require.NoError(t, err)
	return f, counter
}

func increment(operation string) *types.MsgSendCall {
	return &types.MsgSendCall{
		Sender: alice, OperationId: operation, Origin: "acme/alice", Target: "acme/counter", Interface: "counter/1",
		Method: "increment", Args: []byte(`{}`), Deadline: pledgeway.Deadline{Height: 100}, GasLimit: gasLimit,
	}
}

func TestNativeCallsContractOnce(t *testing.T) {
	f, counter := toCounter(t)
	caller := types.Caller(types.Runtime_RUNTIME_NATIVE, alice).String()

	sent := f.send(increment("one"))
	require.Equal(t, sent, f.send(increment("one")), "an exact retry changes nothing")
	require.Equal(t, -1, f.count(counter, caller), "sending runs nothing")

	c := f.run(sent.Command)
	require.Equal(t, topicstypes.CommandState_COMMAND_STATE_SUCCEEDED, c.State, c.LastAttempt)
	require.Equal(t, 0, f.count(counter, caller))
	require.Equal(t, -1, f.count(counter, alice), "the contract does not see the account itself")
	require.Equal(t, -1, f.count(counter, worker), "nor the executor")

	f.blocks(1)
	f.restart()
	require.Equal(t, c, f.run(sent.Command), "running it again returns the first result")
	require.Equal(t, 0, f.count(counter, caller))

	call := f.call(sent.Call)
	require.Equal(t, types.CallState_CALL_STATE_SUCCEEDED, call.State)
	require.Equal(t, types.ReplyState_REPLY_STATE_RECEIPT, call.ReplyState)
	require.Equal(t, sent.Command, call.Receipt.Command)
	require.Equal(t, worker, call.Receipt.Executor)
	require.Contains(t, call.Receipt.Authentication, "same-chain state")
	require.Positive(t, call.Receipt.GasUsed)

	f.run(f.send(increment("two")).Command)
	require.Equal(t, 1, f.count(counter, caller), "another call is another effect")
}

func publish(sender, operation string) *types.MsgSendCall {
	args, err := (&topicstypes.MsgPublishEvent{Publisher: sender, OperationId: operation, Topic: journal, Schema: schema, Payload: []byte(operation)}).Marshal()
	if err != nil {
		panic(err)
	}
	return &types.MsgSendCall{
		Sender: sender, OperationId: operation, Origin: "acme/contract", Target: "acme/pledge", Interface: "pledge/1",
		Method: "publish", Args: args, Deadline: pledgeway.Deadline{Height: 100}, GasLimit: gasLimit,
	}
}

// fromContract is a contract that calls a native module.
func fromContract(t *testing.T, deploy func(*fixture) string, methods ...string) (*fixture, string) {
	f := newFixture(t)
	contract := deploy(f)
	f.openTopic(queue, contract, types.Replier().String())
	f.openTopic(journal, contract)
	f.register(nativeBinding())
	f.register(contractBinding("acme/contract", contract, "origin/1", methods...))
	return f, contract
}

// reflect_msg is the message of the compiled reflect contract.
func reflect(msgs ...object) object { return object{"reflect_msg": object{"msgs": msgs}} }

func TestReflectContractCallsNativeModule(t *testing.T) {
	f, contract := fromContract(t, func(f *fixture) string { return f.deploy(reflectWasm, owner, object{}) }, "on_reply")

	require.NoError(t, f.execute(contract, owner, reflect(anyMsg("stargate", publish(contract, "one")))))
	call := f.only("acme/contract")
	require.Equal(t, contract, call.Terms.OriginAddress)
	require.Empty(t, f.journal())

	c := f.run(call.Command)
	require.Equal(t, topicstypes.CommandState_COMMAND_STATE_SUCCEEDED, c.State, c.LastAttempt)
	entries := f.journal()
	require.Len(t, entries, 1)
	require.Equal(t, contract, entries[0].Publisher, "the module sees the contract as the author")
	f.run(call.Command)
	require.Len(t, f.journal(), 1)

	call = f.call(call.Id)
	var res topicstypes.MsgPublishEventResponse
	require.NoError(t, res.Unmarshal(call.Receipt.Result))
	require.Equal(t, entries[0].Sequence, res.Sequence)
	require.Equal(t, "pledge", call.Receipt.Effects[0].Module)

	// The runtime lets a contract sign for itself only.
	forged := publish(alice, "two")
	require.ErrorContains(t, f.execute(contract, owner, reflect(anyMsg("stargate", forged))), "contract doesn't have permission")
}

func TestReplyIsDeliveredOnceAfterFailures(t *testing.T) {
	f, contract := fromContract(t, (*fixture).deployOrigin, "on_reply")
	m := publish(contract, "one")
	m.ReplyMethod, m.ReplyGasLimit = "on_reply", 200_000
	require.NoError(t, f.emit(contract, m))
	call := f.only("acme/contract")
	require.Equal(t, topicstypes.CommandState_COMMAND_STATE_SUCCEEDED, f.run(call.Command).State)
	call = f.call(call.Id)
	require.Equal(t, types.ReplyState_REPLY_STATE_PENDING, call.ReplyState)
	require.NotEmpty(t, call.ReplyCommand)

	// The callback fails. The destination keeps its single effect.
	require.NoError(t, f.execute(contract, stranger, object{"jam": object{}}))
	for range 3 {
		require.Equal(t, topicstypes.CommandState_COMMAND_STATE_PENDING, f.run(call.ReplyCommand).State)
	}
	require.Equal(t, call, f.call(call.Id))
	require.Empty(t, f.raw(contract, "count"))
	f.blocks(20)
	res, err := f.query.Call(f.ctx, &types.QueryCallRequest{Id: call.Id})
	require.NoError(t, err)
	require.True(t, res.AwaitingConfirmation)

	// The queue loses the reply, and a new command recovers it.
	_, err = f.msg.RequeueCall(f.ctx, &types.MsgRequeueCall{Signer: owner, Call: call.Id})
	require.ErrorIs(t, err, pledgeway.ErrState, "the first command is still there")
	_, err = f.queueMsg.CancelCommand(f.ctx, &topicstypes.MsgCancelCommand{Signer: owner, Topic: queue, CommandId: call.ReplyCommand})
	require.NoError(t, err)
	_, err = f.msg.RequeueCall(f.ctx, &types.MsgRequeueCall{Signer: stranger, Call: call.Id})
	require.ErrorIs(t, err, pledgeway.ErrUnauthorized)
	again, err := f.msg.RequeueCall(f.ctx, &types.MsgRequeueCall{Signer: owner, Call: call.Id})
	require.NoError(t, err)
	require.NotEqual(t, call.ReplyCommand, again.Command)

	f.restart()
	require.NoError(t, f.execute(contract, stranger, object{"unjam": object{}}))
	require.Equal(t, topicstypes.CommandState_COMMAND_STATE_SUCCEEDED, f.run(again.Command).State)
	f.run(again.Command)
	require.Equal(t, "1", f.raw(contract, "count"))
	require.Contains(t, f.raw(contract, "reply"), call.Id)
	require.Contains(t, f.raw(contract, "reply"), `"succeeded":true`)
	require.Len(t, f.journal(), 1)
	call = f.call(call.Id)
	require.Equal(t, types.ReplyState_REPLY_STATE_DELIVERED, call.ReplyState)
	_, err = f.msg.RequeueCall(f.ctx, &types.MsgRequeueCall{Signer: owner, Call: call.Id})
	require.ErrorIs(t, err, pledgeway.ErrState)

	// Nobody else can pose as the dispatcher.
	require.ErrorContains(t, f.execute(contract, stranger, object{"on_reply": object{"call": call.Id}}), "not the dispatcher")
}

func TestEVMIsRefused(t *testing.T) {
	f := newFixture(t)
	b := contractBinding("acme/solidity", "0x00000000000000000000000000000000000000aa", "vault/1", "reserve")
	b.Runtime, b.ChainId = types.Runtime_RUNTIME_EVM, chainID
	_, err := f.msg.RegisterBinding(f.ctx, &types.MsgRegisterBinding{Owner: owner, Binding: b})
	require.ErrorIs(t, err, pledgeway.ErrNotAllowed)
	require.ErrorContains(t, err, "this chain has no EVM")

	res, err := f.query.Runtimes(f.ctx, &types.QueryRuntimesRequest{})
	require.NoError(t, err)
	require.Len(t, res.Runtimes, 3)
	require.True(t, res.Runtimes[0].Available)
	require.True(t, res.Runtimes[1].Available)
	require.Equal(t, types.RuntimeInfo{Runtime: types.Runtime_RUNTIME_EVM, Unavailable: "this chain has no EVM"}, res.Runtimes[2])
	_, err = f.query.Caller(f.ctx, &types.QueryCallerRequest{Runtime: types.Runtime_RUNTIME_EVM, Address: alice})
	require.Error(t, err)
}
