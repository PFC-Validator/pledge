# x/marketprivacy

Keeps an order secret until it is too late to trade against it. Trades, fees and
balances stay as public as everywhere else on the chain.

There are two profiles. `Profiles` returns who sees what in each:

- **commit-reveal-batch**: a market of x/marketexecution that takes only sealed
  orders. Each round trades at one price.
- **private-rfq**: a request for quotes to chosen solvers, off the chain. The code
  is in `rfq/` and the relay is `cmd/rfqrelay`.

The cryptography is SHA-256 and HPKE (RFC 9180 with X25519, HKDF-SHA256 and
ChaCha20-Poly1305) from Go's standard library, and secp256k1 from the Cosmos SDK.

## Sealed rounds

Rounds follow each other without a gap, and a height alone says which round and
phase it is.

| Phase | What happens |
| --- | --- |
| Commit | `MsgCommit` stores a hash. The set of a round is final when the phase ends. |
| Reveal | `MsgReveal` brings the order, its salt, its signature and the final set digest. |
| Settle | `MsgAdvance` puts all revealed orders in the book, best price first and then by commitment, and from one block later on settles them at one price. |
| Over | What is left is cancelled and deleted, also with `MsgAdvance`. Anyone can send it. |

A commitment is `SHA-256("pledge.marketprivacy.v1.SealedOrder" || 0x00 || encode(SealedOrder))`
over the chain, market, round, committer, a 32-byte random salt and the exact
intent. The set digest chains all commitments in order. A reveal that differs in
one byte, comes from another round or names another set is refused.

A commitment holds no funds and is never waited for. If it is not revealed, the
round settles without it. An order can trade only in its own round, because its
deadline has to be the end of that round.

### One price for the whole round

A round takes as many batches as it needs. `MsgAdvance` first matches the whole
book in steps, without moving anything, and takes the price from the last pair
that trades and the orders left over. Then every batch settles at that price,
until no two orders accept it. Small orders at a better price go first and
cannot use up the round.

- One `MsgAdvance` handles at most `max_step` orders or one batch, and its sender
  pays for it. Several fit in a block.
- A minimum fill counts in each batch. An order that wants more than one batch
  can bring it does not trade.
- While a round of several steps is settled, its orders cannot be cancelled. The
  lock ends with the last batch, or with the round.
- If an order's own transfer fails before anything traded, the price is found
  again without it.
- Everything has to happen in the settle phase, because the orders expire with
  it. Loading and settling an order that trades costs about four times the gas of
  revealing it. With `settle_blocks` at five times `reveal_blocks`, even blocks
  full of reveals can be settled in time. With less, a round that is flooded may
  end in part. What was not reached keeps its funds.

Market owners register a market that never had an order, and that is for good.
Governance turns it on. A market takes no other orders from then on, and nobody
can settle it before its round is loaded. An order signed by an agent for its
principal cannot be sealed.

## What an observer still sees

Of a sealed order, before the reveal: the committing account, the market, the
round, the time, and that it exists. A reservation that is made early also shows
the denom and at least the size. Send it together with the reveal.

From the first broadcast of a reveal: everything, for good. That includes orders
that did not trade. Reveals are not simultaneous.

## What is not protected

- A trader can read the reveals of others and then not reveal, cancel, or take the
  funds away. This is a free option. Nothing is charged for it, and the public
  record says who did it.
- Validators cannot read or change a sealed order. They can leave commitments or
  reveals out until the phase is over, and a proposer sees reveals first.
- An order of a round with several batches can still fail after the price was
  found, for example when its vault's policy refuses the payment. The others then
  trade at that price or not at all.
- Many commitments can come from one trader. The count proves nothing.
- The market's owner can pause the market, and governance can change the fee, which
  drops orders that were signed for the old one. Such a round ends without a trade
  and the funds stay with their owners.
- Whoever gets the order and its salt can read it, and reveal it in its phase.

Threshold encryption would remove the free option and needs a group of key
holders that is trusted not to decrypt early. It is not built.

## Private requests

The taker signs a request, encrypts it to each solver and sends it through the
relay. A solver answers with a quote that it has signed as an intent. The taker
submits the chosen quote and its own acceptance, and they settle like any quoted
trade.

- Every invited solver learns the whole request, and can trade on it, tell others,
  decline or stay silent.
- The relay sees recipients, sizes, times and network addresses. It cannot read a
  message, and it writes no log. A proxy in front of it may write one.
- Quotes that lose are never on the chain. The two that settle are public from
  their broadcast, and the solver can withdraw its funds until the settlement.
- Encryption keys live as long as the process. Whoever steals one can read the
  messages that were sent to it.
