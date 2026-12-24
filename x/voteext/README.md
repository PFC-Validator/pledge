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
| Proposal without any extensions | Accepted and counted in `Query/Status`. A list may not count in that block, and prices stay as they were |
| Proposal without some of them | Accepted. A list does not count in that block if those left out could make it out of date. A price goes no further than the median of all votes, seen from the last price |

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

## What a minority can do to a price

Prices follow the heights that they were signed at. The time in a report only
decides whether that report is too old or too far ahead to count.

A block does not tell whether a missing validator was away or its vote was left
out, so every missing vote may be any. When more than two thirds report a price,
the median of all votes is in a known range, and the new price is the value in it
that is closest to the last price. So a price is always between the last one and
the median of all votes, whoever is missing, and it counts at once.

If the last price is too old, after a halt for example, or there is none, the new
price is the median of the votes in the block. That is between honest reports,
but hidden votes can choose among them.

Known limits, for validators with less than a third of the power. The numbers
are from TestHowFarThePriceTrails and from a market with an initial margin of
10%, a maintenance margin of 5% and loans of at most 60%:

- When they are absent or lie, the price can stay behind by as much as honest
  reports differ, for as long as they do: 0.6% or 3.1% when half of the sources
  are 0.6% or 3% lower. With quotes of the same age and one source it is not
  behind at all. When the market falls by 20% in a minute and each node reads only
  every 30 seconds, the market is up to 8% below the price with everybody honest,
  and up to 11% with them. Read often: `max_age_seconds` limits how old a quote
  can be.
- A proposer among them can hide votes and so keep the last price, which still
  counts, in its own block. In that fall it costs 1.7% of the price for a block.
  Several blocks of theirs in a row add up: 2 with 7 equal validators, and up to
  33 with 100 if their turns follow each other. The next honest proposer ends it.
- While the price stands still, nobody can be liquidated at the real one. A
  position with the initial margin cost the insurance 10.7% of its value when the
  price stood still during the whole fall.
- People can also open, borrow and withdraw at the old price. When the market is
  more than 10% below it, someone who trades with themselves can leave what is
  above 10% to the insurance: 2% of the position at 11.1%, 10.8% at 20%. In that
  fall this takes 7 of the minority's own blocks in a row with new quotes, but
  only one when readers read every 30 seconds. A new loan of 60% loses nothing
  until the market is 32% to 39% below the price, by the discount of the bids.
  Limits on open positions and the size of the insurance bound the loss.
- With a third or more silent, the last price counts until `stale_after_blocks`,
  at most 20 for a real feed, or `stale_after_seconds`. If just less than a third
  is silent on purpose, one honest reader that fails is enough. The price can
  then be as wrong as the market moves in that time, 20% in the fall above. A
  market with small margins needs a feed with a smaller `stale_after_blocks`.
- They can make `observed_at` as young as the youngest honest quote.

A node does not report an observation that is older than its last one, so a
reader that restarts with old quotes does not bring back an old price. A node
forgets that when it restarts itself. Do not restart it together with a reader
that starts from old quotes.
