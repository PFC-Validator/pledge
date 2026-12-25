# x/dispatch

Calls between the chain's runtimes. A call is recorded and queued in one transaction, runs once in a later one, and its result goes back in a third. Sending a call runs nothing, so code that is halfway through moving money never hands control to a contract.

## Runtimes

| Runtime | Can call | Can be called |
| --- | --- | --- |
| Native | An account, through its own signed message | A handler the application registered |
| CosmWasm | A contract, through a message it emits | A contract, with an execute message without funds |
| EVM | No: this chain has no EVM | No |

`Query/Runtimes` says the same. A binding for the EVM is refused, and nothing imitates one. To add a runtime, implement `keeper.Runtime`. The calls, receipts and rules stay as they are.

## Bindings

A binding names a runtime, an address or native handler, an interface, the permitted methods, limits, and the topic in which deliveries to it are queued. Its terms never change. Register another binding instead.

- The owner of the namespace registers it. It is unusable until the target accepts: an account for itself, a contract for itself or through its admin.
- Acceptance pins the contract's code. After a migration the binding is held, and its calls wait, until someone accepts again.
- `DisableBinding` is final. Waiting calls to or from the binding then fail with a receipt.
- The topic decides who may send (publishers) and who may deliver (executors), and must list the handlers `dispatch.call` and `dispatch.reply`. The publishers of an origin's topic must include the replier address for replies to arrive.
- The binding ID is also a scope in x/policy. The action `dispatch.call`, with the call's gas limit as an amount of `dispatch/gas`, can be granted, budgeted and paused there.

## A call

| State | Meaning |
| --- | --- |
| `QUEUED` | Nothing has happened at the target. The origin can still cancel |
| `SUCCEEDED` | The target's effect and the receipt were written together |
| `FAILED` | The target refused, ran out of the call's gas or was disabled. Nothing it did was kept |
| `EXPIRED` | The deadline was reached first. The call never ran |
| `CANCELLED` | The origin withdrew it first |

- The call ID is the hash of all the terms, with the arguments as a hash. The queued command holds the call ID and nothing else, so no publisher or executor can change the origin or the content.
- An exact retry of `SendCall` returns the first call. Other terms under the same operation ID fail for ever.
- The outcome of a call never depends on the executor. A transaction with less gas left than the call's limit changes nothing, and the command stays queued.
- A hold or denial by a policy, a migration, or a listed origin leaves the call queued.
- An origin with a reply method gets `{"version","call","operation","target","succeeded","result","error"}`, with `result` in base64. An account reads the receipt instead.
- A failed callback stays queued and can be retried for ever. The target is not touched again.
- `RequeueCall` makes a new command when the last one was cancelled, or a reply could not be queued.
- `awaiting_confirmation` in `Query/Call` says that a reply has been waiting for `stall_blocks`.

**A late reply says nothing about the target.** Before releasing anything, read the call. Only `FAILED`, `EXPIRED` and `CANCELLED` mean that it had no effect.

## Trust

Both runtimes share one state machine. The origin is authenticated by that state: the chain verified the account's signature, or the wasm runtime let the contract emit a message signed by itself, and the delivery reads the call from committed state. No relayer, proof or finality assumption is involved. Every receipt records this. A binding on another chain is refused, because nothing here could authenticate it.

A contract sees neither the executor nor the origin's own address as the sender. It sees an address without a key that is derived from the runtime and the origin, given by `Query/Caller`. A contract therefore cannot mistake a delivered call for a transaction signed by the origin, and must grant rights to the derived address. Replies always come from the one replier address. **A contract must check the sender of its reply method.**

A native handler made with `MessageHandler` runs only messages signed by the origin alone, so a call can do nothing that the origin could not do directly.

## What a delivery cannot do

- Carry coins. No message of this module has funds.
- Send any contract message except `MsgSendCall`. Payments, token transfers, calls to other contracts and every other module are refused, also in submessages. `GuardMessenger` enforces this.
- Start inside another delivery or inside a contract. An executor that is a contract leaves the command queued.
- Use more than its own gas limit, or return more than the binding's `max_result_bytes`.
- Nest without end. A call sent during a delivery is one deeper than its parent, up to `max_depth`, and brings its own gas limit.

Native handlers are part of the binary and are not restricted by the guard. Register none that pays somebody.
