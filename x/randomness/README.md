# x/randomness

Draws that nobody can steer and anyone can check. The first use is audit
sampling: commit the funded obligations of a month, and let the validators'
threshold signature pick the ones to audit.

1. The owner of a namespace commits a draw. The chain assigns the first round
   whose cutoff height is still ahead. Nothing in the draw changes after that.
2. Above the cutoff, each holder of a key share signs the round. The shares
   travel in vote extensions (slot 3 of x/voteext).
3. When enough valid shares are in blocks, the module combines them. Every
   large enough subset gives the same 48 bytes, so it does not matter who
   answered or in which order.
4. The seed and the sample follow from the signature and the request. `Proof`
   returns everything that `cmd/draw-verify` needs to repeat this offline.

A round without enough shares stays pending while blocks go on. It is never
replaced by another round. Governance can only close it, after `min_stall_blocks`,
and its draws then have no result for ever.

## Encodings

`encode` is canonical protobuf as in x/pledgeway: fields in ascending order,
empty ones left out. `H(domain, x)` is `SHA-256(domain || 0x00 || x)`, and every
domain starts with `pledge.randomness.v1.`. The messages are in
`proto/pledge/randomness/v1/randomness.proto`.

| Value | Definition |
| --- | --- |
| Key ID | `H(GroupKey, encode(GroupKey))` |
| Signed by each holder at registration | `pledge.randomness.v1.KeyConfirmation \|\| 0x00 \|\| encode(KeyConfirmation)` |
| Signed for a round | `pledge.randomness.v1.Round \|\| 0x00 \|\| encode(RoundMessage)`: chain ID, epoch, key ID, round |
| Input commitment of an audit | `H(Population, encode(Population))` |
| Request commitment | `H(DrawRequest, encode(DrawRequest))` |
| Output | `H(Output, signature)` |
| Seed | `H(Seed, output \|\| request commitment)` |

Signatures are `BLS_SIG_BLS12381G1_XMD:SHA-256_SSWU_RO_NUL_`: 48 bytes on G1,
public keys 96 bytes on G2. Index `i` holds the key polynomial at `i+1`.

**Sampling rule 1.** The members are in ascending byte order. Word `c` is the first
8 bytes, big endian, of `H(Sample, seed || c as 8 bytes)`, with `c` counting up
from 0 over the whole draw. For `i` from 0 to `sample_size - 1`, let `m = n - i`.
Take the next word `w`, and skip it while `w >= floor(2^64 / m) * m`. Swap
members `i` and `i + w mod m`. The sample is the first `sample_size` members.

`types/testdata/proof.json` is a complete proof and `vectors.json` has every
value on the way. A change to any of them needs a new version of the domains.

## Epochs

An epoch is one key, its holders and a schedule. The cutoff of round `r` is
`activation_height + r * round_interval`. Governance registers epochs, and each
needs the signature of every holder with its new share. The next epoch starts at
a cutoff of the one before. Rounds that are pending then keep their old key, and
old epochs are never deleted, so old proofs stay valid.

`cmd/beacon-dkg` makes the key. It runs the distributed key generation of the
library below over a shared directory. A contributor that is silent, sends bad
shares or signs badly is left out, as long as a threshold remains.

The threshold must be more than half of the holders. Two choices are the
owner's:

- **Anyone with a threshold of shares knows every result in advance.** Pick
  independent holders.
- **If more holders fail than the threshold allows, draws stop.** Shares count per
  holder and not by stake.

A key marked `simulated` was made by one operator. Queries, proofs and
`draw-verify` all say so.

## What counts for nothing

Shares that were signed at or below the cutoff, by a validator outside the
epoch's committee, under another holder's index, for another chain, epoch, key or
round, for a round nobody asked for, or for the second time. At most 64 shares are
checked in a block, the first share of every validator before anyone's second. A
check takes about 1.7 ms (measured here).

## Audits

There is one audit for each namespace, funder and month, and a month cannot be
drawn before it is over by block time. Every obligation must have been funded by that funder, in
that namespace and in that month (UTC). So an obligation fits one audit only, and
no other name gives its list a second draw. The same message again returns the
first request. Any other message for the same month is refused.

A rehearsal that cannot wait for a month to end can use `RequestRandomness` with
the commitment that `draw-verify commit` prints, and sampling rule 1.

An obligation stores the height of its funding and not the time. The begin blocker
therefore records the first height of every month, and must run in every block.
A chain exported before its first epoch loses this record, and what was funded
before the export can then not be audited.

A proof does **not** show that the list was complete: the chain cannot know what
was left out. Whoever reads the audit must compare the population with the
namespace's obligations. A proof also does not show the height of the request.
`GetDraw` does.

## Delivery

A command for handler `randomness.result` in x/topics stays pending while the draw
does, and then succeeds with the seed. It is rejected if the round was closed.
The draw does not queue the command itself: a publisher of the topic does.

## The library

`github.com/drand/kyber v1.3.2` with `github.com/drand/kyber-bls12381 v0.3.4`. No
cryptography is written here.

- They do exactly this job: threshold BLS with this ciphersuite, and its key
  generation. The drand network runs on the same code.
- drand v2.1.10 pins v1.3.3 and v0.3.5. Those have the same Go source, compared
  file by file. The older pair is used because the newer one would also move
  `cloudflare/circl`, on which CometBFT's signature checks depend.
- The tests check group signatures with `circl` as a second implementation.

Before real decisions depend on it, know that the curve arithmetic is in
`kilic/bls12-381 v0.1.0`, which has had no release since 2021, that kyber leaves
an audit to its users, and that nobody has searched the vulnerability databases
for these versions yet.

## For operators

- `beacon-dkg` writes the share with mode 0600. The node refuses a file that others
  can read, and one for another chain. Set the directory in `app.toml`:

      [randomness]
      keys = "/var/lib/terrad/beacon"

- Restart the node after adding a share and before the epoch starts.
- Never start a copy of the chain with real shares. A fork with the same chain ID
  signs the same rounds, and could show their results early.
