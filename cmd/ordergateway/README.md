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
must never be convicted, so only three things are proof:

- **An altered order:** the gateway's outcome names a transaction, and its bytes in
  the block do not have what was signed.
- **Two signed records that conflict:** two receipts, or a receipt and the log up to
  a signed head.
- **A malformed promise:** it ends before it starts, starts after the receipt was
  made, or is later than its own `latest`.

A receipt counts only for the exact request that it was given for. It has the
digest of all that the client signed (`signed_digest`), because the ID of an order
does not say under which mandate it was signed. For a cancel it is the digest of the
whole transaction with its signature, so a cancel that is signed twice is two
requests. A client can sign, encode and send a request in as many ways as it likes.
None of these differences is a proof, also when a gateway names the transaction with
the client's other signature. Each proof compares only what the
gateway signed with other things that it signed, or with bytes of a block:

| Proof | Signed by the gateway | Compared with |
| --- | --- | --- |
| Altered order | Chain, market, queue, signer, request ID, both digests, and the outcome's transaction hash or the refused one's | The transaction's bytes in the block: the signer, and the order with its mandate, the trade's quote and acceptance, or the cancel without its signature. A batch's settlement never gives this proof |
| Conflict | Gateway, chain, market, queue, position, signer, request ID, both digests, and what the receipt says | The same fields of another receipt |
| Conflict with the log | The receipt's position and the hash of its log entry | The entry at that position, whose hash leads to a signed head |
| Malformed promise | The promise's heights, its `latest`, and the time of the receipt | Each other, and the time in the block's header |

A record signed in the millisecond in which a key's window begins or ends proves
nothing, because either key can have signed then.

A request that the chain does not have is never proof. The proposers of the blocks
can have left it out, and the receipts and the chain do not show which it was.
Everything else is a finding with `proof: false` too, and has an entry in `excuses`.

The list starts from the requests that the client shows, and not from what the
gateway says. Each one that the chain has not done by the first block that any
receipt promises is in `excuses`, also when it was refused or expired. A receipt can
add to that and takes nothing away. The order is that of the positions in the
gateway's receipts, whatever a broker's offset says, or the committee's.

The audit lists these under `excuses`, with the blocks from and to:

| Excuse | What the audit shows |
| --- | --- |
| `unexplained`: as many blocks with room as were promised went by without the request. The gateway kept it, or the proposers left it out. This is the strongest line below proof | Each block, how full it was, who proposed it and who paid for the transactions in it |
| `full block`: more than half of its bytes or gas is taken, so the transaction may have had to wait | Each block, how full it was, and who paid for the transactions in it |
| `account not ready`: the cancel's account misses an earlier transaction or money for the fee | For how many blocks |
| `stepped aside`: the gateway signed that the chain would refuse the request, and it did | The gateway's reason, and the chain's |
| `false excuse`: the same without a refusal for that reason in the promised blocks | The gateway's reason, and what the chain shows. An honest reason can have changed in the meantime |
| `open`: the chain has not done it, and the promise is not over or the settlement is still on the topic | The promised block |
| `unknown`: the chain has not done it in time, or nothing explains a finding and nothing proves it | The finding, or what the auditor's node does not have and what would settle it |

A request that is on time but used blocks of `hold_blocks` is no finding. It is listed as
`settlement ahead`, with the matcher, the settlement, its blocks and whether it
settled.

`totals` adds this up for the gateway, for each sender in the full blocks and for
each matcher, and counts `unexplained`, `unknown` and `false_excuses`. A block or a
settlement counts once however many requests it delayed. One line means little. The
same sender or matcher in most of them is a pattern.

For the unexplained ones `totals` has the number of `quiet_blocks` and how many of
them each of the `proposers` made. A few proposers among many point to them. When
the blocks are spread like those of the whole chain, and requests through other
gateways came in, that points to the gateway.

An outage or an operator's pause excuses nothing, nor does a transaction that
failed because of its sender: whoever signs a promise has to keep it.

## What a gateway can do to a client, and what shows it

*Proof* is what the part above calls so. Everything else that is found is a
question for the gateway.

| Harm | Evidence |
| --- | --- |
| Keeps an order, a trade or a cancel past the promise | `late`, and `unexplained` when blocks with room went by |
| Never sends a request | `late` from the promised block on, `dropped` after the deadline, and `unexplained` as above |
| Sends it when its deadline has passed | The same |
| Keeps a settlement until its quote or acceptance ran out | `dropped`, with what was still good when it was taken |
| Keeps a request with a deadline that is before the promised block | `dropped`. The receipt shows both heights at once, so do not rely on such a receipt |
| Lets a later request go first, in a later block, in the same one or in the same transaction | `overtaken` |
| Lets one go first and says that the chain would have refused the other | `stepped_aside` is signed. Without the refusal, `false excuse` and `overtaken` |
| Lets go of a settlement that the book still agreed with | `overtaken`, and `false excuse` when it had less than its 50 blocks |
| Delays with full blocks or a matcher's settlements | `late`, or nothing when `hold_blocks` covers it. `excuses` and `totals` in both cases |
| Puts a settlement on the topic and executes it late | `late`. Every executor of the topic can do it |
| Changes the request | `false`, proof when its receipt names the transaction |
| Bundles it with a bad one, or gives it too little gas | `spoiled` |
| Gives it up for a reason that could have passed | `given up` |
| Names a transaction that is not in its block | `false` |
| Claims another outcome, height or reason that the chain does not have | `false`. For a refusal without a transaction, `unproven` |
| Says that a request expired at a height before its deadline | `false` |
| Says nothing about the outcome | None needed: the promise and the chain decide |
| Puts another command on the topic under the settlement's ID | `swapped`. Every publisher of the topic can do it |
| Gives two requests one position, or one request two | `conflict`, proof, when the two clients compare their receipts |
| Tells two clients two promises, reasons or outcomes for one request | `conflict`, proof. The audit also compares the client's receipts with those that the gateway shows |
| Changes its log or leaves something out | `rewritten`, proof when the position has something else. A head that is too short is no proof |
| Runs twice with one key | `conflict` or `rewritten`, proof |
| Does not show its log or a request's receipts | `silent`, or a late request says that a receipt could explain it |
| Signs with a key that it does not publish | `forged`. The client has to check this at once, as it has nothing against the gateway |
| Signs a promise that starts in the future, ends before it starts, or is later than the `latest` that it repeats | `malformed`, proof. A client should refuse a receipt with a time or height that is ahead of the chain |
| Promises a block that is far away, or later than the client takes | `far`. Treat it as a refusal and send the request elsewhere |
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
- **Proposers that leave out the gateway's transactions:** that looks like a gateway that sends nothing, so neither is proved. `unexplained` and the `proposers` in `totals` show how often and in whose blocks.
- **Brokers, a committee or a validator that helps:** an offset, a certificate and a proposer's choice are theirs, and the time between `received` and `queued` has no promise.
- **Keys:** a receipt is not dated before the last block. Let a new key start a minute before the old one ends, or a chain clock that is ahead leaves receipts without a key.
- **The auditor's node:** it has to be trusted for state, and for the codespace and log of a failure, which no block hash covers.
- **Pruned nodes:** old blocks and state are gone after a while, so audit soon or ask an archive node.
- **Settlements that have not ended after 50 blocks at the front:** the queue goes on whatever the market does, and an order that crosses can then change the batch for good.
- **An older gateway.db:** the program refuses it. Finish its requests with the program that wrote it, then begin with an empty `-dir` and a new gateway name. Under the old name the new positions would contradict the old receipts.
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
