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

## What a minority can do to a price

Prices follow the heights that they were signed at. The time in a report only
decides whether that report is too old or too far ahead to count. So when more
than two thirds report a price and the block shows their votes, there is a new
price, whatever the others say about times or prices. It is a value between
honest reports.

Known limits, for validators with less than a third of the power:

- A proposer among them can hide votes. The last price then stays for its own
  block, or does not count in it (`hidden_move_bps`). Several in a row do this
  for as many blocks.
- When they are absent, the block looks as if votes were hidden. If honest
  reports are further apart than `hidden_move_bps` too, the price is new but does
  not count. Quotes of the same age are not enough against this: the sources must
  agree too.
- Such a pause ends. A validator is absent, and its vote not hidden, when
  proposers with more than a third of the power did not show it, each in its
  latest block. And when the latest blocks of such proposers all left the price
  as open, it counts, whoever was missing. Otherwise the minority could take
  turns at being away and hold the price for ever.
- The longest pause is the blocks of honest proposers with a third of the power
  and the minority's own blocks. These add up when their turns follow each other:
  4 blocks with 7 equal validators, 6 with 10 and 66 with 100. Without that it is
  2 and 33 with 7 and 100. With powers from 1 to 20 it is at most 2 and 29. By
  showing themselves to some proposers they can do this again and again, for about
  a third of all blocks.
- While the latest blocks of proposers with more than a third of the power left
  the price open, a proposer among them can hide votes and the last price still
  counts in its block. For that honest reports must have been that far apart
  within one turn of all proposers. It cannot make a price that is not between
  the last one and the median of all votes.
- Nobody can be liquidated during a pause, and the market moves on. In a test the
  insurance paid 2.8% of a position when the price fell by 12% in it, and 10.7%
  at 20%. The holder of a failing position gains that. Meanwhile people can add
  margin or collateral, repay, and close against someone who closes too. They
  cannot close against a new trader, borrow or withdraw. Set margins for such a
  gap, and raise an alarm at several `PriceHeld` events in a row.
- A price that did not count in its block does not count later either. If more
  than a third then has no quote, there is no price until a new one comes.
- They can move the median within the honest reports, so it can be off by as much
  as those differ. `max_age_seconds` limits how old a quote can be.
- They can make `observed_at` as young as the youngest honest quote.

With a third or more silent, the last price counts until `stale_after_blocks`,
at most 20 for a real feed, or `stale_after_seconds`.

A node does not report an observation that is older than its last one, so a
reader that restarts with old quotes does not bring back an old price. A node
forgets that when it restarts itself. Do not restart it together with a reader
that starts from old quotes.
