# x/scoring

The chain scores validators and liquidity pools by criteria that governance
writes. Liquid staking, rewards for LPs, the treasury's liquidity and Alliance
reward weights can then follow the scores.

Who does what:

| | Governance | Steward | Chain |
| --- | --- | --- | --- |
| Criteria, marks, limits, ranges for the weights | writes | | |
| Weights | any within the ranges, at once | within the ranges, after a notice | |
| Ratings from 1 to 5 | gives, and overrules the steward | gives, with a link to the evidence | |
| Everything else that is measured | | | measures |
| Scores | | | publishes once a period |
| Which program follows which scorecard | decides, or the program's owner | | |

The steward is an account that governance names in a scorecard, such as a
multisig. Its authority ends at a height, and governance can end it sooner. It
moves no money and can do nothing else.

Nothing is scored, and no program changes, until governance writes a scorecard.
The chain counts what validators do from the upgrade on.

## A score

A scorecard has criteria. Each has a `floor` that earns nothing, a `target` that
earns the full mark, and a straight line in between. The score is the weighted
average of the marks, from 0 to 10,000. Limits (`at_least`, `at_most`) are
separate: a subject outside one has no score, however good the rest is. So has a
validator that is not in the active set, a subject that the chain has watched for
fewer than `min_periods`, and a pool that could not be read in half of its
samples or more often.

A metric with nothing to measure, such as votes in a window without proposals,
gets the card's `neutral_bps`. A subject without a rating is rated 0.

| Validators | |
| --- | --- |
| `SIGNING` | share of the blocks that it signed |
| `GOVERNANCE` | share of the proposals that it voted on, out of those it was active for from start to end |
| `COMMISSION` | average commission rate, block by block |
| `ACTIVE` | share of all blocks that it was in the active set for |
| `SLASHES` | how many times it was slashed |

| Pools | |
| --- | --- |
| `DEPTH` | what the liquidity is worth at the oracle's prices, without the treasury's own |
| `STEADINESS` | the poorest period as a share of the average one |
| `PRICE_GAP` | how far the pool's price is from the oracle's |
| `AVAILABILITY` | share of the samples in which the pool could be read and priced |
| `FEE_RETURN` | growth of one LP share through trading fees |

`RATING` works for both. It is for what the chain cannot see: relayers, public
nodes, tools, support.

`Preview` answers what the scores would be with other weights.

## Pools

Governance lists the pools: venues of the Alliance LP book, and contracts that
answer `{"pair":{}}` and `{"pool":{}}` as Astroport and Terraswap pairs do. Both
assets need a price from x/priceoracle, or be the unit itself.

Each pool is read about once in `sample_blocks`, at blocks that nobody knows in
advance. Only the maker of the block before can influence it, by trying several.
A sample is therefore the worse of two readings that follow blocks of different
makers, so liquidity that comes for one block gains nothing, and neither does a
single validator that picks its moment. Validators who work together can still
gain a little; the lower `sample_blocks` is, the less.

A contract that fails, hangs or answers with nonsense costs at most `sample_gas`
and lowers its own availability.

## What follows the scores

| | Set in | Effect |
| --- | --- | --- |
| Liquid staking | `scorecard` of a policy revision | Each epoch the best `max_scored_validators` share the stake by score, and none gets more than one part in `min_scored_validators`. A newcomer has to be 500 points better than the one it replaces. Scores move a tenth of the stake in an epoch at most. All other limits of the pool stay. |
| Rewards for LPs | `scorecard` of a plan in x/incentives | Each epoch's rewards are divided by score, inside every gauge's range. |
| Treasury liquidity | `scorecard` of a mandate in x/liquidity | Each epoch gets its targets from the scores, inside every position's range, with `score_idle_bps` left idle. A strategist cannot plan as well. |
| Alliance | `AllianceGauge` here | `total_weight` is divided over the listed denoms by score, inside each asset's `reward_weight_range`. |

Without usable scores nothing is guessed. That is so when nobody has a score, when
one of the pools that a program names was not scored at all, and after the
scorecard was removed. Then rewards use the plan's own weights, and the treasury
and the Alliance stay as they are. Liquid staking uses its last scored table, then
the revision's own weights, whichever has `min_scored_validators` that are fit,
and otherwise the one with the most, so deposits never lose their target while a
validator is fit.

`MsgRemoveValidator` on a roster that follows scores keeps a validator out whatever
its score is, and `MsgAddValidator` lets it back in.

## Turning it on

1. Vote for scorecards. [examples/proposal.json](examples/proposal.json) has one for
   validators and one for pools. Fill in the words in capitals and choose the
   numbers yourself: they are an example and not advice. Pools also need
   `MsgSetPools`.
2. Read the scores for some weeks: `/pledge/scoring/v1/scores?scorecard=validators`.
   `preview` answers for other weights.
3. The steward changes weights and gives ratings. The weights name every
   criterion once, in the scorecard's order, and add up to 10,000. A multisig
   adds `--generate-only` and signs the result.

   ```bash
   pledged tx scoring set-weights --from STEWARD --scorecard validators \
     --weights '{"metric":"METRIC_SIGNING","bps":3500}' \
     --weights '{"metric":"METRIC_GOVERNANCE","bps":2500}' \
     --weights '{"metric":"METRIC_COMMISSION","bps":1000}' \
     --weights '{"metric":"METRIC_SLASHES","bps":1000}' \
     --weights '{"metric":"METRIC_RATING","bps":2000}'
   ```

   ```bash
   pledged tx scoring rate --from STEWARD --scorecard validators \
     --subject VALIDATOR_ADDRESS --rating 4 --evidence LINK --blocks 432000
   ```
4. Vote for a liquid staking revision, a rewards plan, a mandate or an
   `AllianceGauge` that names the scorecard, one at a time.

## Choosing the numbers

- Two or more criteria with real weight, and limits for what must never happen,
  leave little to gain from pushing a single number.
- Give `FEE_RETURN` little weight. Whoever owns most of a pool can trade with it
  at almost no cost.
- `SLASHES` and `ACTIVE` are the past. A limit on them keeps a validator out until
  the window has moved on.
- Set `min_scored_validators` to the number of validators that you would want to
  hold the stake on a bad day, and a `max_commission_rate` in the same revision:
  `COMMISSION` is an average, so a sudden rise lowers the score only slowly.
- `min_scored_validators` and the fallback weights of a plan or a revision matter
  even when scores work. They are what is used when scores do not.
- `keep_periods` has to be longer than the longest epoch of a rewards program that
  follows scores.
- Alliance weights change what every staker earns. Weekly or slower is enough:
  set `every_periods` to 7 with daily periods.
- Two weeks or more for `lookback_periods` keeps one bad day from moving much
  stake.
- Scores only say how to divide. How much there is to divide stays with the
  program, the mandate and governance.

## What to know before relying on it

- Votes on proposals that fail or are rejected count like all others.
- One operator with several validators has several scores.
- The weights that a steward sent before its authority ended still take effect
  after their notice, and its ratings last until they expire. Governance can
  replace the weights at once and withdraw each rating.
- With an `at_least` on `RATING`, the steward can keep any subject out by not
  rating it.
- `SetScorecard` writes the whole scorecard, so it also replaces the weights that
  the steward set while the proposal was voted on.
- A subject without a score gets no more than its minimum. The minimum of a gauge,
  a position or an Alliance range still goes to it.
- Published scores have no maximum age. If the end of a period fails to publish,
  the last scores stay in use, and an event says so.
- The Alliance gauge overwrites weights that were set by hand.
- The treasury's plans from scores have no notice period, since anyone can see
  the scores. The owner and the mandate's limits still bind each epoch.
