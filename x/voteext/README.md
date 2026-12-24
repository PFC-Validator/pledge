# x/voteext

Carries what validators observe into blocks. Each validator attaches one
envelope to its precommit for height H. The proposer of H+1 puts all of them,
with their signatures, in front of the transactions. Every validator checks
them, and the block's first step hands each module its slot.

| Slot | Module | Bytes |
| --- | --- | --- |
| 1 | x/priceoracle | 1,024 |
| 2 | x/listoracle | 2,048 |
| 3 | x/randomness | 320 |

## What is refused, and what only counts for nothing

| Case | Effect |
| --- | --- |
| Extension over 4,096 bytes | The precommit is refused. If it came after the decision, the proposer leaves the extension out |
| Malformed envelope, wrong height or version | Accepted and counted as malformed |
| No envelope, or no data in a slot | Abstention |
| Slot of another version or over its limit | That slot counts for nothing |
| Stale, out-of-range or unknown data in a slot | The module ignores it |
| A module fails or panics | Its writes are dropped, and the others go on |
| Proposal with a changed, moved, repeated or replayed extension | The proposal is refused |
| Proposal with a payload that validators did not agree on before | The proposal is refused |
| Proposal without any extensions | Accepted and counted in `Query/Status`. Lists and prices do not count in that block |
| Proposal without some of them | Accepted. A list does not count in that block if those left out could make it out of date, nor a price if they could have moved it by more than the feed's `hidden_move_bps`. A new price is never past the median of all votes, seen from the last price |

A malformed envelope is not refused, because that would refuse the precommit
too. If a third of the validators ran one broken reader, the chain would stop.

Powers come from CometBFT's commit for H, so they are those of the validator
set that signed. Whoever is absent, omitted or silent still counts in the
total, and more than two thirds of the total must agree.

## Oversized extensions

CometBFT asks a node's own application about its own extension before it
signs. A node whose application refuses it stops its own consensus, and the
others go on. Votes that get past that, from changed software, end here:

- Up to about 1 MB, CometBFT delivers the vote. In time, it is refused. After
  the decision, it joins the last commit without a question to the application,
  and the proposer leaves the extension out. It is never in a block, and the
  stored commits do not have it.
- Above 1 MB, no node takes the message. The receiver closes the connection
  after the first megabyte.

`voteexttest/oversized_test.go` does all of this with real CometBFT nodes.

## Payloads

A list of 10,000 wallets does not fit into extensions. So validators first
agree on the hash of the changes, more than two thirds as always, and then each
proposer brings the next part of them (`types.Carrier`). Every validator checks
the part against the agreed hash and refuses a block with anything else. A
proposer without the data brings nothing, and the next one goes on.

All payloads of a block have at most 128 KiB, and at most half of the room that
the extensions leave. x/listoracle stores at most 2,048 changes in a block. A
new list of 10,000 wallets takes 10 blocks from the first signature until it is
complete. One such block took 0.3 s of work at most in the test, on a busy
4-core machine with its state in memory.

## When a wallet list is current

A list is complete only while it is known to equal what is published. It stops
being so in the block in which more than two thirds say that something newer is
published, whether or not they agree on what. It is complete again when more
than two thirds have compared the whole stored list. In between, and after
`stale_after_blocks` or `stale_after_seconds`, no match means "not known", and
x/policy holds. A match counts at all times.

A publication is ordered by the source's version first. If a publisher once
used a number that is too high, `MsgSetSource` with the next version makes the
source accept the right one.

## Sources

`cmd/observerd` reads the sources and serves them on a unix socket or a loopback
address. The node polls it in the background (`x/voteext/observe`) and votes
from its cache. Nothing in a block handler waits for it. The readers here use
local files: made-up prices and lists, and OFAC's sdn.xml format. Everything
made up is marked `simulated` and reaches only feeds and sources that allow it.
A live provider needs a new `observe.Reader`.

`voteexttest` runs several validators in one process, over ABCI or as real
CometBFT nodes.

## Known limit

Validators with less than a third of the power who report false observation
times can hold a price still for up to three blocks. They cannot move it past
the median of all votes, and the price goes on when the times agree again.
