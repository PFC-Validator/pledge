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
(`-promise-blocks`) and up to three more for each transaction ahead of it. For a
batch settlement it is the block in which the command is on the topic.

The order in which the chain runs requests is the order of the positions, across
blocks, across the transactions of a block and inside a transaction. Only the
cancel queue makes no promise about order, because the accounts are independent.

## Which blocks count

Heights count and not time, so a halted chain breaks no promise. An audit counts
the blocks after `height` and leaves out those in which the gateway may have had
no choice:

| Block | Why it does not count |
| --- | --- |
| More than half of the bytes or gas of a block is taken | The transaction may have had to wait for room |
| An earlier settlement is open on the topic | The queue waits for it, `hold_blocks` at most |
| The same, while the market is paused or its batch is not due | A later order could spoil a settlement that is right |
| The account's sequence is lower than the cancel's, or it cannot pay the fee | The chain would refuse the cancel |

A promise is broken when as many blocks counted as it has, and none has the
request or the chain's own refusal of it. A transaction that failed because of
its sender does not help the gateway. An outage or an operator's pause does not
either: whoever signs a promise has to keep it.

## What a gateway can do to a client, and what shows it

*Proof* means that signed statements and committed blocks show it to anybody.
Everything else that is found is a question for the gateway.

| Harm | Evidence |
| --- | --- |
| Keeps an order, a trade or a cancel past the promise | `late`, proof |
| Keeps a settlement until its quote or acceptance ran out | `dropped`, with what was still good when it was taken. Proof when the promise was over |
| Never sends a request | `late` from the promised block on, `dropped` after the deadline. Proof |
| Sends it when its deadline has passed | The same |
| Keeps a request with a deadline that is before the promised block | `dropped`, no proof. The receipt shows both heights at once, so do not rely on such a receipt |
| Lets a later request go first, in a later block, in the same one or in the same transaction | `overtaken`. Proof when its own receipt names the transaction |
| Lets one go first and says that the chain would have refused the other | `stepped_aside` is signed. Without the refusal on the chain by its height, `late` with proof. Before that, running the request on the state of that height shows whether it is true |
| Lets go of a settlement that the book still agreed with | `overtaken`, no proof |
| Puts a settlement on the topic and executes it late | `late`, no proof, because every executor of the topic can do it |
| Changes the request, bundles it with a bad one, or gives it too little gas | `false` or `spoiled`, proof |
| Gives it up for a reason that could have passed | `given up`. Proof when it says that this is final |
| Claims an outcome, a height or a reason that the chain does not have | `false`, proof. For a refusal without a transaction, `unproven` |
| Says nothing about the outcome | None needed: the promise and the chain decide |
| Puts another command on the topic under the settlement's ID | `swapped`. Proof only when it also says that it settled, because every publisher of the topic can do it |
| Gives two requests one position, or one request two | `conflict`, proof, when the two clients compare their receipts |
| Tells two clients two promises, reasons or outcomes for one request | `conflict`, proof |
| Changes its log or leaves something out | `rewritten`, proof. Two signed heads of one length that differ are proof too, for whoever has both |
| Runs twice with one key | `conflict` or `rewritten`, proof |
| Does not show its log or a request's receipts | `silent`. What the missing receipt could explain is then no proof |
| Signs with a key that it does not publish | `forged`. The client has to check this at once, as it has nothing against the gateway |
| Promises a block that is far away, or none | The receipt itself, `unproven` when there is none and the chain does not have the request. Treat it as a refusal and send the request elsewhere |

### What leaves no evidence

- **It refuses a request, or answers nothing.** There is no receipt, so nothing
  is owed. The client can send an order to the chain or to another gateway, and
  has to when no receipt comes.
- **It answers nothing and sends the request anyway, perhaps later.** The
  signature is good until its deadline. Only a short deadline, or a cancel,
  limits this.
- **It gives somebody else the better position.** A position proves what was
  received before what by this log, and not who knocked first. The time in a
  receipt is the gateway's own.
- **It shows a request to others, or trades on it first.** Orders are not
  encrypted here. x/marketprivacy has sealed rounds.
- **It fills blocks itself, so that they do not count.** Its fees and its
  transactions are on the chain, and nothing ties them to its name.
- **It uses all of its time.** A request that comes in the last promised block is
  on time. `-promise-blocks` is the most that a client can lose this way.
- **It works with the brokers.** An offset is what the brokers say, and the time
  between `received` and `queued` has no promise. A committee's certificate shows
  the order that three of four members signed. Whatever delays a request before
  that is the members' doing, and anybody can bring a certified batch to the
  chain.
- **It works with a validator.** A proposer can leave out or turn around
  transactions. That looks like the gateway's fault when the gateway sent each
  request alone, and the gateway has to answer for the way it takes.

## An audit

```
ordergateway audit -node … -gateway https://gateway.example -keys keys.json -receipts mine.json \
  -chain-id … -market … -topic … -orders … -quotes … -accepts …
```

The answer starts with the height, hash and time of the last block of the node,
so that others can see how far it had come. Everybody with a node that is at
least there gets the same proofs.

The node has to be the auditor's own or a trusted one. It needs a transaction
index, the blocks from the receipt on, and the state of the blocks in which a
settlement was ahead or a cancel waited. What it does not have leads to
`unknown`, which is no finding against the gateway: ask again with a node that
has come further or that keeps more. A missing transaction counts only when the
block itself does not have it, and missing state only when the state is as new as
the last block.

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
  everybody may ask for settlements, none does.
- While the book gives the result that a matcher signed and only the market's
  owner or clock is in the way, the queue waits as long as that takes. A later
  order would change the book, and the settlement could never run again.
