package keeper

import (
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/scoring/types"
)

// closePeriod fixes what the period measured, publishes the scores and drops
// what is too old to matter.
func (k *Keeper) closePeriod(ctx sdk.Context) error {
	state, err := k.State.Get(ctx)
	if err != nil || ctx.BlockHeight() < state.NextHeight {
		return err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	closed := types.Period{Period: state.Period, Height: ctx.BlockHeight(), UnixTime: ctx.BlockTime().Unix(), Blocks: state.Blocks}
	if err := k.Periods.Set(ctx, closed.Period, closed); err != nil {
		return err
	}
	if err := k.snapshot(ctx, closed); err != nil {
		return err
	}
	state.Period++
	state.NextHeight = ctx.BlockHeight() + int64(params.PeriodBlocks)
	if err := k.State.Set(ctx, state); err != nil {
		return err
	}
	cards, err := k.scorecards(ctx)
	if err != nil {
		return err
	}
	for _, card := range cards {
		if err := limited(ctx, 0, func(ctx sdk.Context) error { return k.publish(ctx, card, closed) }); err != nil {
			codespace, code, _ := errorsmod.ABCIInfo(err, false)
			emit(ctx, types.EventPublishFailed, card.Id, "period", number(closed.Period), "codespace", codespace, "code", number(uint64(code)))
			k.log(ctx).Error("scores were not published", "scorecard", card.Id, "error", err)
		}
	}
	k.contained(ctx, "alliance", func(ctx sdk.Context) error { return k.weighAlliance(ctx, closed) })
	k.contained(ctx, "ballots", k.forgetBallots)
	k.contained(ctx, "prune", func(ctx sdk.Context) error { return k.prune(ctx, params, closed) })
	return nil
}

func number(n uint64) string { return strconv.FormatUint(n, 10) }

func (k *Keeper) scorecards(ctx sdk.Context) ([]types.Scorecard, error) {
	it, err := k.Scorecards.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	ids, err := it.Keys()
	if err != nil {
		return nil, err
	}
	out := make([]types.Scorecard, len(ids))
	for i, id := range ids {
		if out[i], err = k.GetScorecard(ctx, id); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (k *Keeper) snapshot(ctx sdk.Context, closed types.Period) error {
	records, err := k.validators(ctx)
	if err != nil {
		return err
	}
	for _, r := range records {
		k.credit(ctx, &r, closed.Blocks)
		if err := k.Validators.Set(ctx, r.Validator, r); err != nil {
			return err
		}
		if err := k.ValidatorSnapshots.Set(ctx, collections.Join(closed.Period, r.Validator), r); err != nil {
			return err
		}
	}
	return k.PoolRecords.Walk(ctx, nil, func(id string, r types.PoolRecord) (bool, error) {
		return false, k.PoolSnapshots.Set(ctx, collections.Join(closed.Period, id), r)
	})
}

// publish writes a scorecard's scores for a period that has closed.
func (k *Keeper) publish(ctx sdk.Context, card types.Scorecard, closed types.Period) error {
	scores, err := k.evaluate(ctx, card, closed)
	if err != nil {
		return err
	}
	p := types.Publication{
		Scorecard: card.Id, Period: closed.Period, Height: closed.Height, Kind: card.Kind,
		Revision: card.Revision, Weights: card.Weights(),
	}
	for _, s := range scores {
		if s.Score > 0 {
			p.Scored++
		}
		if err := k.Scores.Set(ctx, collections.Join3(card.Id, closed.Period, s.Subject), s); err != nil {
			return err
		}
	}
	if err := k.Publications.Set(ctx, collections.Join(card.Id, closed.Period), p); err != nil {
		return err
	}
	emit(ctx, types.EventPublished, card.Id, "period", number(closed.Period), "revision", number(card.Revision), "scored", number(uint64(p.Scored)))
	return k.Scorecards.Set(ctx, card.Id, card)
}

// window is the part of the history that a scorecard looks at. from is the
// period whose end it starts at. It is zero when that is before the first.
type window struct {
	from, to types.Period
}

func (k *Keeper) window(ctx sdk.Context, lookback uint32, closed types.Period) (window, error) {
	w := window{to: closed}
	if closed.Period <= uint64(lookback) {
		return w, nil
	}
	// The history can be shorter than the window after a change of the
	// parameters. The oldest period that is left has to do then.
	it, err := k.Periods.Iterate(ctx, new(collections.Range[uint64]).StartInclusive(closed.Period-uint64(lookback)))
	if err != nil {
		return w, err
	}
	defer it.Close()
	if !it.Valid() {
		return w, nil
	}
	w.from, err = it.Value()
	return w, err
}

// evaluate gives every subject its score, in the order of their names.
func (k *Keeper) evaluate(ctx sdk.Context, card types.Scorecard, closed types.Period) ([]types.Score, error) {
	w, err := k.window(ctx, card.LookbackPeriods, closed)
	if err != nil {
		return nil, err
	}
	if card.Kind == types.Kind_KIND_VALIDATORS {
		return k.scoreValidators(ctx, card, w)
	}
	return k.scorePools(ctx, card, w)
}

// ratio is a/b, or nil when b is zero.
func ratio(a, b uint64) *sdkmath.LegacyDec {
	if b == 0 {
		return nil
	}
	v := sdkmath.LegacyNewDecFromInt(sdkmath.NewIntFromUint64(a)).QuoInt(sdkmath.NewIntFromUint64(b))
	return &v
}

func whole(n uint64) *sdkmath.LegacyDec {
	v := sdkmath.LegacyNewDecFromInt(sdkmath.NewIntFromUint64(n))
	return &v
}

// before is a snapshot's value at the end of a period, or the zero record of a
// subject that was first seen later.
func before[R any](ctx sdk.Context, m collections.Map[snapshotKey, R], period, first uint64, id string, zero R) (R, error) {
	if period == 0 || first > period {
		return zero, nil
	}
	r, err := m.Get(ctx, collections.Join(period, id))
	if errors.Is(err, collections.ErrNotFound) {
		return zero, nil
	}
	return r, err
}

func short(card types.Scorecard, w window, first uint64) string {
	if w.to.Period-first+1 < uint64(card.MinPeriods) {
		return "watched for too short a time"
	}
	return ""
}

func (k *Keeper) rating(ctx sdk.Context, card types.Scorecard, subject string, height int64) (*sdkmath.LegacyDec, error) {
	r, err := k.Ratings.Get(ctx, collections.Join(card.Id, subject))
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return nil, err
	}
	if err != nil || height >= r.ExpiresHeight {
		return whole(0), nil
	}
	return whole(uint64(r.Rating)), nil
}

func (k *Keeper) scoreValidators(ctx sdk.Context, card types.Scorecard, w window) ([]types.Score, error) {
	var out []types.Score
	err := k.ValidatorSnapshots.Walk(ctx, collections.NewPrefixedPairRange[uint64, string](w.to.Period), func(key snapshotKey, r types.ValidatorRecord) (bool, error) {
		old, err := before(ctx, k.ValidatorSnapshots, w.from.Period, r.FirstPeriod, r.Validator, types.NewValidatorRecord(r.Validator, r.FirstPeriod))
		if err != nil {
			return true, err
		}
		rating, err := k.rating(ctx, card, r.Validator, w.to.Height)
		if err != nil {
			return true, err
		}
		refused := short(card, w, r.FirstPeriod)
		if !r.Active {
			refused = "not in the active set"
		}
		blocks := r.Blocks - old.Blocks
		out = append(out, card.Evaluate(r.Validator, refused, func(m types.Metric) *sdkmath.LegacyDec {
			switch m {
			case types.Metric_METRIC_SIGNING:
				return ratio(blocks-min(blocks, r.Missed-old.Missed), blocks)
			case types.Metric_METRIC_GOVERNANCE:
				return ratio(r.Votes-old.Votes, r.Proposals-old.Proposals)
			case types.Metric_METRIC_COMMISSION:
				if blocks == 0 {
					return nil
				}
				v := r.Commission.Sub(old.Commission).QuoInt(sdkmath.NewIntFromUint64(blocks))
				return &v
			case types.Metric_METRIC_ACTIVE:
				return ratio(blocks, w.to.Blocks-w.from.Blocks)
			case types.Metric_METRIC_SLASHES:
				return whole(r.Slashes - old.Slashes)
			case types.Metric_METRIC_RATING:
				return rating
			}
			return nil
		}))
		return false, nil
	})
	return out, err
}

func (k *Keeper) scorePools(ctx sdk.Context, card types.Scorecard, w window) ([]types.Score, error) {
	set, err := k.PoolSet.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []types.Score
	for _, pool := range set.Pools {
		r, err := k.PoolSnapshots.Get(ctx, collections.Join(w.to.Period, pool.Id))
		if errors.Is(err, collections.ErrNotFound) {
			continue // The pool was added after the period closed.
		}
		if err != nil {
			return nil, err
		}
		old, err := before(ctx, k.PoolSnapshots, w.from.Period, r.FirstPeriod, pool.Id, types.NewPoolRecord(pool.Id, r.FirstPeriod))
		if err != nil {
			return nil, err
		}
		rating, err := k.rating(ctx, card, pool.Id, w.to.Height)
		if err != nil {
			return nil, err
		}
		var steadiness *sdkmath.LegacyDec
		if card.Has(types.Metric_METRIC_STEADINESS) {
			if steadiness, err = k.steadiness(ctx, r, w, average(r, old)); err != nil {
				return nil, err
			}
		}
		readable, samples := r.Readable-old.Readable, r.Samples-old.Samples
		refused := short(card, w, r.FirstPeriod)
		if 2*readable < samples {
			// Nothing measured is not a neutral mark for a pool that does not
			// answer, or only when it looks good.
			refused = "could not be read most of the time"
		}
		s := card.Evaluate(pool.Id, refused, func(m types.Metric) *sdkmath.LegacyDec {
			switch m {
			case types.Metric_METRIC_DEPTH:
				v := average(r, old)
				if v != nil {
					units := v.Quo(sdkmath.LegacyNewDec(10).Power(uint64(set.UnitExponent)))
					v = &units
				}
				return v
			case types.Metric_METRIC_STEADINESS:
				return steadiness
			case types.Metric_METRIC_PRICE_GAP:
				return ratio(r.GapBps-old.GapBps, readable*types.BasisPoints)
			case types.Metric_METRIC_AVAILABILITY:
				return ratio(readable, samples)
			case types.Metric_METRIC_FEE_RETURN:
				return feeReturn(r, old)
			case types.Metric_METRIC_RATING:
				return rating
			}
			return nil
		})
		s.LpDenom = pool.LpDenom
		out = append(out, s)
	}
	return out, nil
}

// average is the mean depth between two records, or nil without a sample.
func average(r, old types.PoolRecord) *sdkmath.LegacyDec {
	n := r.Readable - old.Readable
	if n == 0 {
		return nil
	}
	v := sdkmath.LegacyNewDecFromInt(r.Depth.Sub(old.Depth)).QuoInt(sdkmath.NewIntFromUint64(n))
	return &v
}

// steadiness is the lowest average of one period over that of the window.
func (k *Keeper) steadiness(ctx sdk.Context, r types.PoolRecord, w window, mean *sdkmath.LegacyDec) (*sdkmath.LegacyDec, error) {
	if mean == nil || !mean.IsPositive() {
		return nil, nil
	}
	zero := types.NewPoolRecord(r.Pool, r.FirstPeriod)
	old, err := before(ctx, k.PoolSnapshots, w.from.Period, r.FirstPeriod, r.Pool, zero)
	if err != nil {
		return nil, err
	}
	lowest := *mean
	for p := max(w.from.Period+1, r.FirstPeriod); p <= w.to.Period; p++ {
		now, err := before(ctx, k.PoolSnapshots, p, r.FirstPeriod, r.Pool, old)
		if err != nil {
			return nil, err
		}
		if v := average(now, old); v != nil {
			lowest = sdkmath.LegacyMinDec(lowest, *v)
		}
		old = now
	}
	v := lowest.Quo(*mean)
	return &v, nil
}

// feeReturn is how much a share's value grew. A value that fell is no return.
func feeReturn(r, old types.PoolRecord) *sdkmath.LegacyDec {
	start := old.ShareValue
	if !start.IsPositive() {
		start = r.FirstShareValue
	}
	if !start.IsPositive() {
		return nil
	}
	grown := sdkmath.MaxInt(r.ShareValue.Sub(start), sdkmath.ZeroInt())
	v := sdkmath.LegacyNewDecFromInt(grown).QuoInt(start)
	return &v
}

// weighAlliance divides the gauge's weight among its x/alliance assets by the
// scores of their pools, and each stays in the range that governance gave it.
// Without scores for them the weights stay as they are.
func (k *Keeper) weighAlliance(ctx sdk.Context, closed types.Period) error {
	g, err := k.AllianceGauge.Get(ctx)
	if err != nil || g.Scorecard == "" || g.ChangedPeriod > 0 && closed.Period < g.ChangedPeriod+uint64(g.EveryPeriods) {
		return err
	}
	p, scores, err := k.ScoresAt(ctx, g.Scorecard, closed.Height)
	if err != nil {
		return err
	}
	if p.Period != closed.Period {
		return nil
	}
	byDenom := make(map[string]uint32, len(scores))
	for _, s := range scores {
		if s.LpDenom != "" {
			byDenom[s.LpDenom] = s.Score
		}
	}
	units := func(v sdkmath.LegacyDec) sdkmath.Int { return sdkmath.NewIntFromBigInt(v.BigInt()) }
	parts := make([]types.Part, len(g.Denoms))
	var present []string
	for i, denom := range g.Denoms {
		asset, ok := k.Alliance.GetAssetByDenom(ctx, denom)
		if !ok {
			// Governance removed it. The others share its part.
			parts[i] = types.Part{Min: sdkmath.ZeroInt(), Max: sdkmath.ZeroInt()}
			continue
		}
		present = append(present, denom)
		parts[i] = types.Part{Score: byDenom[denom], Min: units(asset.RewardWeightRange.Min), Max: units(asset.RewardWeightRange.Max)}
	}
	if err := types.Usable(byDenom, present); err != nil {
		return err
	}
	for i, weight := range types.Divide(units(g.TotalWeight), parts) {
		asset, ok := k.Alliance.GetAssetByDenom(ctx, g.Denoms[i])
		if !ok {
			continue
		}
		before := asset.RewardWeight
		asset.RewardWeight = sdkmath.LegacyNewDecFromBigIntWithPrec(weight.BigInt(), sdkmath.LegacyPrecision)
		if before.Equal(asset.RewardWeight) {
			continue
		}
		if err := k.Alliance.UpdateAllianceAsset(ctx, asset); err != nil {
			return err
		}
		emit(ctx, types.EventAllianceWeights, g.Scorecard, "period", number(closed.Period), "denom", asset.Denom,
			"before", before.String(), "after", asset.RewardWeight.String())
	}
	g.ChangedPeriod = closed.Period
	return k.AllianceGauge.Set(ctx, g)
}

// prune drops the history that no window can reach, publications whose time is
// over, ratings that expired and validators that did nothing in all of it.
func (k *Keeper) prune(ctx sdk.Context, params types.Params, closed types.Period) error {
	if err := k.pruneRatings(ctx, closed.Height); err != nil {
		return err
	}
	if closed.Period > uint64(params.KeepPeriods) {
		if err := k.forgetPublications(ctx, closed.Period-uint64(params.KeepPeriods)); err != nil {
			return err
		}
	}
	// The longest window up to this period still has to be there for Preview.
	if closed.Period <= uint64(params.MaxLookbackPeriods) {
		return nil
	}
	oldest := closed.Period - uint64(params.MaxLookbackPeriods) - 1
	it, err := k.Periods.Iterate(ctx, new(collections.Range[uint64]).EndInclusive(oldest))
	if err != nil {
		return err
	}
	gone, err := it.Keys()
	if err != nil {
		return err
	}
	// After a cut of the parameters the rest goes with the next periods.
	for _, period := range gone[:min(len(gone), pruneAtOnce)] {
		if err := errors.Join(
			k.Periods.Remove(ctx, period),
			k.ValidatorSnapshots.Clear(ctx, collections.NewPrefixedPairRange[uint64, string](period)),
			k.PoolSnapshots.Clear(ctx, collections.NewPrefixedPairRange[uint64, string](period)),
		); err != nil {
			return err
		}
	}
	records, err := k.validators(ctx)
	if err != nil {
		return err
	}
	for _, r := range records {
		if r.Active || r.FirstPeriod > oldest+1 {
			continue
		}
		old, err := k.ValidatorSnapshots.Get(ctx, collections.Join(oldest+1, r.Validator))
		if err != nil || old.Active || old.Blocks != r.Blocks {
			continue
		}
		if err := k.Validators.Remove(ctx, r.Validator); err != nil {
			return err
		}
	}
	return nil
}

func (k *Keeper) pruneRatings(ctx sdk.Context, height int64) error {
	var gone []pairKey
	if err := k.Ratings.Walk(ctx, nil, func(key pairKey, r types.Rating) (bool, error) {
		if height >= r.ExpiresHeight {
			gone = append(gone, key)
		}
		return false, nil
	}); err != nil {
		return err
	}
	for _, key := range gone {
		if err := k.Ratings.Remove(ctx, key); err != nil {
			return err
		}
	}
	return nil
}

// pruneAtOnce is how much of the history the end of a period drops at most.
const pruneAtOnce = 10

// forgetPublications drops the publications of a period and those before, also
// of scorecards that are gone.
func (k *Keeper) forgetPublications(ctx sdk.Context, last uint64) error {
	it, err := k.Publications.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	keys, err := it.Keys()
	if err != nil {
		return err
	}
	card, dropped := "", 0
	for _, key := range keys {
		if key.K1() != card {
			card, dropped = key.K1(), 0
		}
		if key.K2() > last || dropped == pruneAtOnce {
			continue
		}
		dropped++
		if err := errors.Join(k.Publications.Remove(ctx, key),
			k.Scores.Clear(ctx, collections.NewSuperPrefixedTripleRange[string, uint64, string](card, key.K2()))); err != nil {
			return err
		}
	}
	return nil
}
