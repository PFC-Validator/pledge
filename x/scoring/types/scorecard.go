package types

import (
	"math/big"
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

const (
	maxIDLength = 64
	maxEvidence = 256
	maxRating   = 5
	maxExponent = 18
	maxName     = 64
	maxFeed     = 160
)

// maxValue bounds every number that governance writes.
var maxValue = sdkmath.LegacyNewDecFromInt(sdkmath.NewIntWithDecimal(1, 30))

func invalid(format string, args ...any) error {
	return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, format, args...)
}

func over(format string, args ...any) error {
	return errorsmod.Wrapf(pledgeway.ErrLimit, format, args...)
}

// Measures reports whether a kind of subject has a metric.
func (k Kind) Measures(m Metric) bool {
	switch {
	case m == Metric_METRIC_RATING:
		return k == Kind_KIND_VALIDATORS || k == Kind_KIND_POOLS
	case m >= Metric_METRIC_SIGNING && m <= Metric_METRIC_SLASHES:
		return k == Kind_KIND_VALIDATORS
	case m >= Metric_METRIC_DEPTH && m <= Metric_METRIC_FEE_RETURN:
		return k == Kind_KIND_POOLS
	}
	return false
}

// Validate checks a scorecard by itself.
func (c Scorecard) Validate(limits Params) error {
	if err := pledgeway.ValidateID(c.Id, maxIDLength); err != nil {
		return err
	}
	if len(c.Criteria) == 0 {
		return invalid("scorecard %s has no criteria", c.Id)
	}
	for i, x := range c.Criteria {
		if !c.Kind.Measures(x.Metric) {
			return invalid("scorecard %s cannot use %s", c.Id, x.Metric)
		}
		if i > 0 && c.Criteria[i-1].Metric >= x.Metric {
			return invalid("the criteria must be in ascending order of their metrics")
		}
		if err := x.validate(); err != nil {
			return err
		}
	}
	if err := c.CheckWeights(c.Weights()); err != nil {
		return err
	}
	if c.LookbackPeriods == 0 || c.LookbackPeriods > limits.MaxLookbackPeriods {
		return invalid("lookback_periods must be 1 to %d", limits.MaxLookbackPeriods)
	}
	if c.MinPeriods == 0 || c.MinPeriods > c.LookbackPeriods {
		return invalid("min_periods must be 1 to lookback_periods")
	}
	if c.NeutralBps > BasisPoints {
		return invalid("neutral_bps must be at most %d", BasisPoints)
	}
	if c.NoticeBlocks > maxBlocks {
		return invalid("notice_blocks must be at most %d", maxBlocks)
	}
	if (c.Steward == "") != (c.StewardUntilHeight == 0) || c.StewardUntilHeight < 0 {
		return invalid("a steward needs a height at which its authority ends")
	}
	if c.Steward != "" {
		if _, err := pledgeway.Address("steward", c.Steward); err != nil {
			return err
		}
	}
	if c.NextWeights != nil {
		return c.CheckWeights(c.NextWeights.Weights)
	}
	return nil
}

func (x Criterion) validate() error {
	for _, v := range []*sdkmath.LegacyDec{&x.Floor, &x.Target, x.AtLeast, x.AtMost} {
		if v != nil && (v.IsNil() || v.IsNegative() || v.GT(maxValue)) {
			return invalid("the numbers of %s must be 0 to 10^30", x.Metric)
		}
	}
	if x.Floor.Equal(x.Target) {
		return invalid("floor and target of %s must differ", x.Metric)
	}
	if x.AtLeast != nil && x.AtMost != nil && x.AtLeast.GT(*x.AtMost) {
		return invalid("nothing can be within the limits of %s", x.Metric)
	}
	if x.MinWeightBps > x.MaxWeightBps || x.MaxWeightBps > BasisPoints {
		return invalid("%s has no valid range of weights", x.Metric)
	}
	return nil
}

// Weights are the ones in force.
func (c Scorecard) Weights() []MetricWeight {
	out := make([]MetricWeight, len(c.Criteria))
	for i, x := range c.Criteria {
		out[i] = MetricWeight{Metric: x.Metric, Bps: x.WeightBps}
	}
	return out
}

// CheckWeights accepts weights that name every criterion in order, are within
// their ranges and add up to the whole.
func (c Scorecard) CheckWeights(weights []MetricWeight) error {
	if len(weights) != len(c.Criteria) {
		return invalid("name a weight for each of the %d criteria", len(c.Criteria))
	}
	total := uint64(0)
	for i, w := range weights {
		x := c.Criteria[i]
		if w.Metric != x.Metric {
			return invalid("weight %d must be for %s", i, x.Metric)
		}
		if w.Bps < x.MinWeightBps || w.Bps > x.MaxWeightBps {
			return invalid("the weight of %s must be %d to %d", x.Metric, x.MinWeightBps, x.MaxWeightBps)
		}
		total += uint64(w.Bps)
	}
	if total != BasisPoints {
		return invalid("the weights add up to %d, not %d", total, BasisPoints)
	}
	return nil
}

// WithWeights returns the scorecard with other weights in force.
func (c Scorecard) WithWeights(weights []MetricWeight) Scorecard {
	c.Criteria = slices.Clone(c.Criteria)
	for i, w := range weights {
		c.Criteria[i].WeightBps = w.Bps
	}
	return c
}

// Has reports whether a metric is one of the criteria.
func (c Scorecard) Has(m Metric) bool {
	return slices.ContainsFunc(c.Criteria, func(x Criterion) bool { return x.Metric == m })
}

// StewardAt is the address that may act as the steward at a height, or "".
func (c Scorecard) StewardAt(height int64) string {
	if height >= c.StewardUntilHeight {
		return ""
	}
	return c.Steward
}

// Bps is the mark for a value: nothing at the floor, everything at the target,
// a straight line between them, rounded down.
func (x Criterion) Bps(value sdkmath.LegacyDec) uint32 {
	above, span := value.Sub(x.Floor).BigInt(), x.Target.Sub(x.Floor).BigInt()
	if span.Sign() < 0 {
		above, span = above.Neg(above), span.Neg(span)
	}
	if above.Sign() <= 0 {
		return 0
	}
	if above.Cmp(span) >= 0 {
		return BasisPoints
	}
	return uint32(above.Mul(above, big.NewInt(BasisPoints)).Quo(above, span).Uint64())
}

// refuse says which limit a value breaks. A limit on a metric that had nothing
// to measure is broken.
func (x Criterion) refuse(value *sdkmath.LegacyDec) string {
	switch {
	case x.AtLeast == nil && x.AtMost == nil:
		return ""
	case value == nil:
		return "no history for " + x.Metric.String()
	case x.AtLeast != nil && value.LT(*x.AtLeast):
		return x.Metric.String() + " is below its limit"
	case x.AtMost != nil && value.GT(*x.AtMost):
		return x.Metric.String() + " is above its limit"
	}
	return ""
}

// Evaluate gives a subject its score. value returns nil for a metric that had
// nothing to measure. refused is a reason that is known already.
func (c Scorecard) Evaluate(subject, refused string, value func(Metric) *sdkmath.LegacyDec) Score {
	s := Score{Subject: subject, Refused: refused}
	total := uint64(0)
	for _, x := range c.Criteria {
		m := Mark{Metric: x.Metric, Value: value(x.Metric), Bps: c.NeutralBps}
		if m.Value != nil {
			m.Bps = x.Bps(*m.Value)
		}
		if s.Refused == "" {
			s.Refused = x.refuse(m.Value)
		}
		total += uint64(x.WeightBps) * uint64(m.Bps)
		s.Marks = append(s.Marks, m)
	}
	if s.Refused == "" {
		s.Score = uint32(total / BasisPoints)
	}
	return s
}

// Usable says why a publication cannot divide funds among some subjects. A
// subject without a line was not watched, which is not the same as a score of
// zero, and scores of zero for all of them do not say where the funds belong.
func Usable(lines map[string]uint32, subjects []string) error {
	scored := false
	for _, s := range subjects {
		score, ok := lines[s]
		if !ok {
			return errorsmod.Wrapf(pledgeway.ErrHeld, "%.160q was not scored", s)
		}
		scored = scored || score > 0
	}
	if !scored {
		return errorsmod.Wrap(pledgeway.ErrHeld, "none of them has a score")
	}
	return nil
}

// Validate checks a rating by itself.
func (r Rating) Validate() error {
	if r.Rating == 0 || r.Rating > maxRating {
		return invalid("a rating is 1 to %d", maxRating)
	}
	if r.Evidence == "" || len(r.Evidence) > maxEvidence {
		return invalid("a rating needs evidence of at most %d characters", maxEvidence)
	}
	if r.Height < 0 || r.ExpiresHeight <= r.Height {
		return invalid("the rating of %.80q has no valid term", r.Subject)
	}
	_, err := pledgeway.Address("rater", r.Rater)
	return err
}

// Validate checks a set of pools by itself.
func (s PoolSet) Validate(limits Params) error {
	if len(s.Pools) == 0 && len(s.Assets) == 0 && s.Unit == "" && s.UnitExponent == 0 {
		return nil
	}
	if s.Unit == "" || len(s.Unit) > maxName || s.UnitExponent > maxExponent {
		return invalid("the unit needs a name and at most %d decimals", maxExponent)
	}
	if len(s.Pools) > int(limits.MaxPools) || len(s.Assets) > 2*int(limits.MaxPools) {
		return over("name at most %d pools", limits.MaxPools)
	}
	for i, a := range s.Assets {
		if sdk.ValidateDenom(a.Denom) != nil || i > 0 && s.Assets[i-1].Denom >= a.Denom {
			return invalid("the assets must have valid denoms in ascending order")
		}
		if a.Exponent > maxExponent || a.Base == "" || len(a.Base) > maxName || len(a.Feed) > maxFeed {
			return invalid("asset %s needs a name and at most %d decimals", a.Denom, maxExponent)
		}
		if (a.Feed == "") != (a.Base == s.Unit) {
			return invalid("asset %s needs a feed, unless it is the unit", a.Denom)
		}
	}
	shares := map[string]bool{}
	for i, p := range s.Pools {
		if _, _, err := pledgeway.ParseRef(p.Id, maxIDLength); err != nil {
			return err
		}
		if i > 0 && s.Pools[i-1].Id >= p.Id {
			return invalid("the pools must be in ascending order")
		}
		if p.Contract != "" {
			if _, err := pledgeway.Address("contract", p.Contract); err != nil {
				return err
			}
		}
		if p.LpDenom == "" {
			continue
		}
		if sdk.ValidateDenom(p.LpDenom) != nil || shares[p.LpDenom] {
			return invalid("the LP denom of %s is not valid or is there twice", p.Id)
		}
		shares[p.LpDenom] = true
	}
	return nil
}

// Validate checks a gauge by itself.
func (g AllianceGauge) Validate() error {
	if g.Scorecard == "" {
		if len(g.Denoms) > 0 || g.EveryPeriods != 0 || !g.TotalWeight.IsNil() && !g.TotalWeight.IsZero() {
			return invalid("a gauge without a scorecard has no other terms")
		}
		return nil
	}
	if len(g.Denoms) == 0 {
		return invalid("name the assets that follow the scores")
	}
	for i, d := range g.Denoms {
		if sdk.ValidateDenom(d) != nil || i > 0 && g.Denoms[i-1] >= d {
			return invalid("the denoms must be valid and in ascending order")
		}
	}
	if g.TotalWeight.IsNil() || !g.TotalWeight.IsPositive() || g.TotalWeight.GT(maxValue) {
		return invalid("total_weight must be positive")
	}
	if g.EveryPeriods == 0 || g.EveryPeriods > maxPeriods {
		return invalid("every_periods must be 1 to %d", maxPeriods)
	}
	return nil
}
