# x/voteext

Carries what validators observe into blocks. Each validator attaches one
envelope to its precommit for height H. The proposer of H+1 puts all of them,
with their signatures, in front of the transactions. Every validator checks
them, and the block's first step hands each module its slot.

| Slot | Module | Bytes |
| --- | --- | --- |
| 1 | x/priceoracle | 1,024 |
| 2 | x/listoracle | 2,048 |
| 3 | kept for randomness | |

## What is refused, and what only counts for nothing

| Case | Effect |
| --- | --- |
| Extension over 4,096 bytes | The precommit is refused, or left out by the proposer if it came late |
| Malformed envelope, wrong height or version | Accepted and counted as malformed |
| No envelope, or no data in a slot | Abstention |
| Slot of another version or over its limit | That slot counts for nothing |
| Stale, out-of-range or unknown data in a slot | The module ignores it |
| A module fails or panics | Its writes are dropped, and the others go on |
| Proposal with a changed, moved, repeated or replayed extension | The proposal is refused |
| Proposal without any extensions | Accepted and counted in `Query/Status` |

A malformed envelope is not refused, because that would refuse the precommit
too. If a third of the validators ran one broken reader, the chain would stop.

Powers come from CometBFT's commit for H, so they are those of the validator
set that signed. Whoever is absent, omitted or silent still counts in the
total, and more than two thirds of the total must agree.

## Sources

`cmd/observerd` reads the sources and serves them on a unix socket or a loopback
address. The node polls it in the background (`x/voteext/observe`) and votes
from its cache. Nothing in a block handler waits for it. The readers here use
local files: made-up prices and lists, and OFAC's sdn.xml format. Everything
made up is marked `simulated` and reaches only feeds and sources that allow it.
A live provider needs a new `observe.Reader`.

`voteexttest` runs several validators in one process, over ABCI or as real
CometBFT nodes.
