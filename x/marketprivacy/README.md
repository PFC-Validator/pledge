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
book in steps and takes the price from the last pair that trades and the orders
left over. Then every batch settles at that price, until no two orders accept it.
Small orders at a better price go first and cannot use up the round.

Only money makes a price. Before an order counts in the search, all that it can
cost goes from its vault to the clearing account. The vault's policy, budgets and
the transfer have judged it then. An order that does not pay leaves the book as
`payment_failed`, and the search goes on as if it had never been there. Nothing
that happens to an order later changes the price:

- What an order did not spend goes back to its vault when it is filled, or else
  with the `MsgAdvance` that ends it after the round.
- If a vault or a beneficiary cannot receive, the round goes on and the coins stay
  on record in the order. `MsgCancelOrder` on the closed order hands them out.
- An order that the search left out or did not need keeps its money in the vault.

- One `MsgAdvance` handles at most `max_step` orders or one batch, and its sender
  pays for it. Several fit in a block.
- A minimum fill counts in each batch. An order that wants more than one batch
  can bring it does not trade.
- While a round of several steps is settled, its orders cannot be cancelled. The
  lock ends with the last batch, or with the round. An order that has paid stays
  until the round is over.
- The payment counts in full against the budgets of the vault and of an app, also
  when less is spent. It may use 300,000 gas. A vault with rules so long that they
  take more cannot trade here.
- Everything has to happen in the settle phase, because the orders expire with
  it. To load an order, take its money, trade it and pay it back costs up to 4.6
  times the gas of revealing it, and each step a little more. `MsgRegisterVenue`
  works out from `reveal_blocks`, `max_step` and `max_batch_orders` how many blocks
  a round needs whose reveal phase was full, and refuses a shorter
  `settle_blocks`. With the default limits, 4 blocks of reveals need 20, and more
  if the commit phase is too short to close the round before. The check is
  repeated when governance turns the market on, but not when it changes the limits
  later. A block must have room for one whole batch.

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
  funds away before the search reaches the order. This is a free option. The round
  is then the same as if that trader had never been there, so nothing is charged
  for it. The public record says who did it.
- Validators cannot read or change a sealed order. They can leave commitments or
  reveals out until the phase is over, and a proposer sees reveals first.
- Many commitments can come from one trader. The count proves nothing.
- The market's owner can pause the market, and governance can change the fee, which
  drops orders that were signed for the old one. Such a round ends without a trade
  and the funds go back to their owners.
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
