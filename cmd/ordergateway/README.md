# ordergateway

Takes signed orders, cancels and settlements for one market, answers with a
signed receipt, and brings them to the chain in the order of its queues. It has
no rights over client funds. It could still harm a client by what it leaves out
or does late, so each receipt says what will happen and by which block.
`ordergateway audit` compares the receipts with the chain.

## What a receipt says

| Receipt | Says |
| --- | --- |
| `received` | The position in the gateway's log, the hash of that entry, and a promise |
| `queued` | The offset in the broker's partition, and the promise that goes with it |
| `stepped_aside` | The queue goes on without the request, because the chain would refuse it for the reason given. The refusal is on the chain by a second height |
| `outcome` | The end: its height, its transaction and the chain's own code |

A promise has the last block that the gateway had seen (`height`) and the last
one in which the chain first has the request (`by_height`). That is 10 blocks
(`-promise-blocks`) and up to three more for each transaction ahead of it. When a
matcher's settlements are ahead, `hold_blocks` of it are there because they can
keep the queue waiting: 50, and one more for each block of the work ahead. The
promise names these settlements. For a batch settlement `by_height` is the block
in which the command is on the topic.

A client can set the last block that it takes, in `latest`. It signs
`LatestTerms` for that, with the key of the request: the chain, the market, the
request's digest and the height. A gateway that cannot promise that block refuses
the request with 503 and keeps nothing of it, and so does one whose queue gets its
order from brokers or a committee, because it can promise nothing when it answers.
The receipt repeats the height. Without `latest` a gateway still refuses what it
could only bring after more than `-max-promise` blocks (1,000).

The order in which the chain runs requests is the order of the positions, across
blocks, across the transactions of a block and inside a transaction. Only the
cancel queue makes no promise about order, because the accounts are independent.

## What is proved, and what is excused

Heights count and not time, so a halted chain breaks no promise. An honest gateway
must never be convicted, so proof is only for what cannot have another reason:

- **What the gateway signed contradicts itself:** two receipts, a receipt and the
  log up to a signed head, an outcome that the request cannot have, a promise that
  ends before it starts, starts after the receipt or is later than its own `latest`.
- **The bytes of a block contradict an outcome:** the transaction that it names is
  not there, or does not have what was signed. Or the outcomes of two orders name
  transactions that the blocks have the wrong way round.
- **An order was left out for no reason:** the state before and after each promised
  block has the order's market open, with its fee and lot size, and its reservation
  active. The blocks have room, and nothing but coins sent between others. The
  gateway shows its receipts and gives no reason. An order under a mandate, a quote,
  an acceptance, a settlement and a cancel depend on more than that, so they are
  never proved to be left out.

Transactions can change something inside a block and back again, and the states
before and after do not show it. So one transaction that names the market, or that
the audit does not know, is enough to leave the question open.

Everything else is a finding with `proof: false` and has an entry in `excuses`. A
request without either was on the chain as promised, or its promise is not over.

The audit lists these under `excuses`, with the blocks from and to:

| Excuse | What the audit shows |
| --- | --- |
| `full block`: more than half of its bytes or gas is taken, so the transaction may have had to wait | Each block, how full it was, and who paid for the transactions in it |
| `account not ready`: the cancel's account misses an earlier transaction or money for the fee | For how many blocks |
| `stepped aside`: the gateway signed that the chain would refuse the request, and it did | The gateway's reason, and the chain's |
| `false excuse`: the same without a refusal for that reason in the promised blocks | The gateway's reason, and what the chain shows. An honest reason can have changed in the meantime |
| `unknown`: nothing explains it and nothing proves it | The finding, or what the auditor's node does not have and what would settle it |

A request that comes late with an excuse is `late` without proof. A request that
is on time but used blocks of `hold_blocks` is no finding. It is listed as
`settlement ahead`, with the matcher, the settlement, its blocks and whether it
settled.

`totals` adds this up for the gateway, for each sender in the full blocks and for
each matcher, and counts `unknown` and `false_excuses`. A block or a settlement
counts once however many requests it delayed. One excuse means little. The same sender or matcher in most of them is a
pattern, also when no single case is proof.

An outage or an operator's pause excuses nothing, nor does a transaction that
failed because of its sender: whoever signs a promise has to keep it.

## What a gateway can do to a client, and what shows it

*Proof* is what the part above calls so. Everything else that is found is a
question for the gateway.

| Harm | Evidence |
| --- | --- |
| Keeps an order, a trade or a cancel past the promise | `late`. Proof for an order that was left out for no reason |
| Never sends a request | `late` from the promised block on, `dropped` after the deadline. Proof as above |
| Sends it when its deadline has passed | The same |
| Keeps a settlement until its quote or acceptance ran out | `dropped`, with what was still good when it was taken |
| Keeps a request with a deadline that is before the promised block | `dropped`. The receipt shows both heights at once, so do not rely on such a receipt |
| Lets a later request go first, in a later block, in the same one or in the same transaction | `overtaken`. Proof when its own receipts name both transactions of two orders |
| Lets one go first and says that the chain would have refused the other | `stepped_aside` is signed. Without the refusal, `false excuse` and `overtaken` |
| Lets go of a settlement that the book still agreed with | `overtaken`, and `false excuse` when it had less than its 50 blocks |
| Delays with full blocks or a matcher's settlements | `late`, or nothing when `hold_blocks` covers it. `excuses` and `totals` in both cases |
| Puts a settlement on the topic and executes it late | `late`. Every executor of the topic can do it |
| Changes the request | `false`, proof when its receipt names the transaction |
| Bundles it with a bad one, or gives it too little gas | `spoiled` |
| Gives it up for a reason that could have passed | `given up` |
| Names a transaction that is not in its block | `false`, proof |
| Claims another outcome, height or reason that the chain does not have | `false`. For a refusal without a transaction, `unproven` |
| Says that a request expired at a height before its deadline | `false`, proof |
| Says nothing about the outcome | None needed: the promise and the chain decide |
| Puts another command on the topic under the settlement's ID | `swapped`. Every publisher of the topic can do it |
| Gives two requests one position, or one request two | `conflict`, proof, when the two clients compare their receipts |
| Tells two clients two promises, reasons or outcomes for one request | `conflict`, proof. The audit also compares the client's receipts with those that the gateway shows |
| Changes its log or leaves something out | `rewritten`, proof when the position has something else. A head that is too short is no proof |
| Runs twice with one key | `conflict` or `rewritten`, proof |
| Does not show its log or a request's receipts | `silent`. Then no order counts as left out for no reason |
| Signs with a key that it does not publish | `forged`. The client has to check this at once, as it has nothing against the gateway |
| Signs a promise that starts in the future or ends before it starts | `malformed`, proof. A client should refuse a receipt with a time or height that is ahead of the chain |
| Promises a block that is far away, or later than the client takes | `far`. Proof when the receipt itself repeats an earlier `latest`. Treat it as a refusal and send the request elsewhere |
| Promises no block | `unproven` or `unknown` |

## Known limits

None of this can be proved from receipts and the chain.

- **Refusals and silence:** without a receipt nothing is owed, so send the request elsewhere.
- **No answer, but sent later:** a signature is good until its deadline, so keep deadlines short.
- **A better position for somebody else:** a position shows the order in this log and not who knocked first.
- **Front-running and leaks:** orders are not encrypted here. x/marketprivacy has sealed rounds.
- **Blocks that the gateway fills itself:** listed with their senders, but nothing ties an address to the gateway.
- **Friendly matchers:** each settlement can cost others up to 50 blocks, and the audit lists it by matcher.
- **All of the promised time used:** a request in the last promised block is on time.
- **Blocks with other trades:** a late order in a busy market is listed and not proved. `totals` over many requests show the pattern.
- **Brokers, a committee or a validator that helps:** an offset, a certificate and a proposer's choice are theirs, and the time between `received` and `queued` has no promise.
- **A gateway that does not answer for its receipts:** no omission and no order of two is proved until it answers.
- **Keys:** a receipt is not dated before the last block. Let a new key start a minute before the old one ends, or a chain clock that is ahead leaves receipts without a key.
- **The auditor's node:** it has to be trusted for state, and for the codespace and log of a failure, which no block hash covers.
- **Pruned nodes:** old blocks and state are gone after a while, so audit soon or ask an archive node.
- **Settlements that have not ended after 50 blocks at the front:** the queue goes on whatever the market does, and an order that crosses can then change the batch for good.
- **Two limits for one request:** the first one that the gateway took is the one that counts.
- **Very small blocks:** the promise needs blocks of at least 1 MB, with gas for at least twice `-base-gas` and `-order-gas`.

## An audit

```
ordergateway audit -node … -gateway https://gateway.example -keys keys.json -receipts mine.json \
  -chain-id … -market … -topic … -orders … -quotes … -accepts …
```

The answer starts with the height, hash and time of the last block of the node,
so that others can see how far it had come. Everybody with a node that is at
least there gets the same proofs.

The node has to be the auditor's own or a trusted one. It needs a transaction
index, and the blocks and state from the receipt on. What it does not have leads
to `unknown`, which is no finding against the gateway: ask again with a node that
has come further or that keeps more. A missing transaction counts only when the
block itself does not have it, and missing state only at the height that the
statement is about.

A client keeps its requests and all receipts. The audit also asks the gateway
for the receipts that the client did not show, because one of them can explain a
delay.

## Keeping the promise

- `-promise-blocks` has to cover the poll, a lost broadcast (`-resend`) and a
  restart. The longest pause (`-max-retry`) has to be well below it.
- The node has to serve `Simulate`. Without it each bad order of a batch costs a
  transaction, and the promises of the others do not have those.
- A settlement goes on the topic at its turn even when it cannot end yet, so the
  chain shows that it was not kept back.
- Only settlements of the addresses in `-matchers` keep the queue waiting. When
  everybody may ask for settlements, none does, and any later order can spoil
  one. The gateway says so when it starts without `-matchers`.
- While the book gives the result that a matcher signed and only the market's
  owner or clock is in the way, the queue waits for up to 50 blocks, in all
  markets, and across restarts. For any other reason it waits for `-hold-blocks`
  at most. Then it goes on, and no settlement can hold it again for as long.
- The settlement keeps its rights. It stays on the topic until its deadline, and
  goes before all others as soon as the market takes it and the book still gives
  its result.
- A transaction asks for no more than half of the gas of a block. The gateway
  reads the limit from the chain at each block, so it can always fit into a block
  that counts.
