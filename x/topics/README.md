# x/topics

Ordered logs of events, commands and results. A consumer keeps its own cursor and replays from it. A command is queued in one transaction and run in a later one, and its result is recorded together with what it did.

## Log

- Each topic numbers its entries from 1 without holes. An event, a command and a command's final result each take one number, so any two consumers see the same order and the same outcomes.
- `Query/Entries` returns the entries after a cursor, at most `max_page_size` of them. A cursor at or past the end returns nothing and stays where it is.
- When entries after the cursor were pruned the answer has `gap`, `first_available` and `archive`, and no entries. Read the missing ones from the archive, or ask after `first_available - 1` to skip them.
- An exact retry of `PublishEvent` or `Enqueue` returns the first sequence, whatever has changed since. Different content under the same ID fails for ever. Event IDs belong to the publisher, command IDs to the topic.

## Commands

| Outcome of `Execute` | Command | Handler's writes and events | Entry |
| --- | --- | --- | --- |
| The handler succeeds | `SUCCEEDED`, with effects | Kept | Result |
| The handler returns a `Terminal` error | `REJECTED` | Discarded | Result |
| Any other error, or a panic | `PENDING`, with `attempts` and `last_attempt` | Discarded | None |
| The topic or the binary no longer has the handler | `PENDING`, as above | None | None |
| The deadline is reached | `EXPIRED`, not run | None | Result |
| The command has already ended | Unchanged, not run | None | None |
| The executor is not allowed now | The transaction fails | None | None |
| Out of gas | The transaction fails | None | None |

The transaction succeeds in every other row, so read the returned command. Discarded work is still paid for in gas.

A recorded reason is the error's registered code and fixed text, such as `pledgeway/7: held by policy`. Handlers may put anything in the rest of the message, and a reason must be equal on every node, so the full text goes only to the node's log.

The publisher or the topic owner can cancel a pending command. Anyone can expire one whose deadline is reached.

A handler is added with `RegisterHandler` when the application is wired. The handler from `TestHandler` belongs on test networks only.

## Access

A topic lists its publishers, executors and readers. An account in `denied` is refused even when it is also listed. An empty list admits nobody. The rules in force are those of the moment of the action. A topic keeps its owner when its namespace is transferred.

## Retention

`retain_entries` keeps at least that many of the latest entries. Each block removes at most `prune_per_block` older ones, taking topics in turn. Pruning stops before the oldest pending command. Command records and used IDs are never removed.

## Restricted topics

An event on a restricted topic has no payload, only a 32-byte commitment: the SHA-256 of a random 32-byte salt followed by the payload. Without the salt, a guessable payload could be found by trying values.

**Never send clear text to a restricted topic.** The module refuses the message, but by then the transaction is in a block, where everyone can read it.

Anyone who can read the chain sees:

- the topic, its owner, its full access lists, schemas, handlers and archive pointer
- each entry's publisher, schema, commitment, operation or command ID, height and time
- how many entries there are and how often they come
- **every command in full**: body, handler, deadline, executors, attempts, reason and effects. The chain runs it, so it cannot be hidden. The log leaves the body out, but `Query/Command` returns it
- the fees and accounts of every transaction, including failed ones

Choose IDs, schemas and archive pointers that say nothing private.

### Payload service

`cmd/payloadd` keeps restricted payloads and serves them to readers. Run it behind a TLS proxy, with a node you trust.

    payloadd -chain-id Pledgeway-1 -dir /var/lib/payloadd -key-file key.hex -retain 720h

- `POST /v1/topics/{namespace}/{name}/payloads` with `{"salt","payload"}` in base64 stores a publisher's payload and returns the commitment to publish.
- `GET /v1/topics/{namespace}/{name}/payloads/{commitment}` returns it to a reader.
- The caller signs each request with its account's secp256k1 key, as `requestBytes` in `server.go` lays out. A signature is good for one minute either way.
- The topic's rules are read from the node on every request. A revoked reader is refused every payload from then on, but keeps what it already has. If the node does not answer, nobody is served.
- After `-retain` the payload is erased and the answer is 410 with `"gap": true` and the topic's archive pointer.
