package types

import (
	"math/big"
	"slices"

	sdkmath "cosmossdk.io/math"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// Validate checks a reference to one version.
func (r Ref) Validate() error {
	if r.Version == 0 {
		return invalid("%.80q needs a version", r.Id)
	}
	return pledgeway.ValidateID(r.Id, MaxIDLength)
}

// Validate checks a source on its own. What it refers to is the keeper's
// business.
func (s Source) Validate() error {
	if err := (Ref{Id: s.Id, Version: s.Version}).Validate(); err != nil {
		return err
	}
	if err := s.Base.Validate(); err != nil {
		return err
	}
	if err := s.Quote.Validate(); err != nil {
		return err
	}
	if s.Base.Id == s.Quote.Id || s.Decimals > MaxDecimals || s.Height < 0 {
		return invalid("source %s needs two assets and at most %d decimals", s.Id, MaxDecimals)
	}
	if !inRange(s.MinValue) || !inRange(s.MaxValue) || s.MaxValue.IsPositive() && s.MaxValue.LT(s.MinValue) {
		return invalid("source %s has a wrong band", s.Id)
	}
	if (s.Compare == nil) != (s.MaxDivergenceBps == 0) || s.MaxDivergenceBps > Bps {
		return invalid("source %s needs both a comparison and a divergence of 1 to %d, or neither", s.Id, Bps)
	}
	for _, r := range []*Ref{s.Compare, s.Calendar} {
		if r != nil {
			if err := r.Validate(); err != nil {
				return err
			}
		}
	}
	if len(s.Lineage) > MaxLineage || !slices.IsSorted(s.Lineage) || len(slices.Compact(slices.Clone(s.Lineage))) != len(s.Lineage) {
		return invalid("the lineage of %s has at most %d sorted names without repeats", s.Id, MaxLineage)
	}
	for _, name := range s.Lineage {
		if err := text("lineage", name); err != nil {
			return err
		}
		if name == "" {
			return invalid("the lineage of %s has an empty name", s.Id)
		}
	}
	return s.validateInput()
}

func (s Source) validateInput() error {
	named := func(names ...string) error {
		for _, n := range names {
			if err := text("input", n); err != nil {
				return err
			}
			if n == "" {
				return invalid("the input of %s is incomplete", s.Id)
			}
		}
		return nil
	}
	switch in := s.Input.(type) {
	case *Source_Reference:
		if in.Reference == nil || in.Reference.FeedVersion == 0 || s.MaxAgeSeconds == 0 {
			return invalid("reference %s needs a feed, its version and a greatest age", s.Id)
		}
		return named(in.Reference.Feed, in.Reference.Base, in.Reference.Quote)
	case *Source_Redemption:
		if in.Redemption == nil || in.Redemption.MaxAgeBlocks == 0 || s.MaxAgeSeconds == 0 {
			return invalid("redemption %s needs a rate, and the greatest age of it and of the value", s.Id)
		}
		if err := in.Redemption.Underlying.Validate(); err != nil {
			return err
		}
		return named(in.Redemption.Provider)
	case *Source_Executable:
		if in.Executable == nil || in.Executable.MaxImpactBps > Bps {
			return invalid("quote %s needs a venue and an impact of at most %d", s.Id, Bps)
		}
		if s.Compare != nil || s.MaxAgeSeconds != 0 || s.Decimals != 0 || s.MinValue.IsPositive() || s.MaxValue.IsPositive() {
			return invalid("quote %s is made when it is asked for: it has no value, age, band or comparison", s.Id)
		}
		return named(in.Executable.Provider, in.Executable.Pool)
	}
	return invalid("source %s has no input", s.Id)
}

// Needs are the sources that this one reads.
func (s Source) Needs() (out []Ref) {
	if r := s.GetRedemption(); r != nil {
		out = append(out, r.Underlying)
	}
	if s.Compare != nil {
		out = append(out, *s.Compare)
	}
	return out
}

// Fits checks a source against what it refers to.
func (s Source) Fits(underlying, compare *Source) error {
	if r := s.GetRedemption(); r != nil {
		switch {
		case underlying == nil || underlying.GetExecutable() != nil:
			return invalid("redemption %s needs a value to rest on", s.Id)
		case underlying.Quote != s.Quote || underlying.Decimals != s.Decimals || underlying.Base.Id == s.Base.Id:
			return invalid("redemption %s and what it rests on need the same quote and decimals, and another base", s.Id)
		}
	}
	if s.Compare != nil {
		switch {
		case compare == nil || compare.GetReference() == nil || compare.Compare != nil:
			return invalid("source %s can be compared to a reference that has no comparison of its own", s.Id)
		case compare.Id == s.Id || compare.Base != s.Base || compare.Quote != s.Quote:
			return invalid("source %s and its comparison are different sources of one pair", s.Id)
		}
	}
	return nil
}

func ten(n uint32) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), new(big.Int).SetUint64(uint64(n)), nil)
}

// bounded returns false for a value that is out of range.
func bounded(v *big.Int) (sdkmath.Int, bool) {
	if v.Cmp(MaxAmount.BigInt()) > 0 {
		return sdkmath.ZeroInt(), false
	}
	return sdkmath.NewIntFromBigInt(v), true
}

// Redeem is the value of a receipt: the rate times the underlying's value,
// rounded down.
func Redeem(value sdkmath.Int, r Rate) (sdkmath.Int, bool) {
	v := new(big.Int).Mul(value.BigInt(), r.Value.BigInt())
	return bounded(v.Quo(v, ten(r.Decimals)))
}

// Diverge reports whether two values are more than bps of the second apart.
func Diverge(a sdkmath.Int, aDecimals uint32, b sdkmath.Int, bDecimals uint32, bps uint32) bool {
	x, y := new(big.Int).Mul(a.BigInt(), ten(bDecimals)), new(big.Int).Mul(b.BigInt(), ten(aDecimals))
	diff := new(big.Int).Sub(x, y)
	diff.Abs(diff).Mul(diff, big.NewInt(Bps))
	return diff.Cmp(y.Mul(y, big.NewInt(int64(bps)))) > 0
}

// PerBaseUnit turns a value for whole units into one for the smallest units of
// two assets: mantissa / 10^scale.
func PerBaseUnit(value sdkmath.Int, decimals, base, quote uint32) (mantissa sdkmath.Int, scale uint32, ok bool) {
	if quote <= decimals+base {
		return value, decimals + base - quote, true
	}
	mantissa, ok = bounded(new(big.Int).Mul(value.BigInt(), ten(quote-decimals-base)))
	return mantissa, 0, ok
}

// Impact is how much worse than the marginal price a quote is, rounded up.
func (q VenueQuote) Impact() uint32 {
	if !q.Marginal.IsPositive() || q.Out.GTE(q.Marginal) {
		return 0
	}
	lost := new(big.Int).Sub(q.Marginal.BigInt(), q.Out.BigInt())
	lost.Mul(lost, big.NewInt(Bps)).Add(lost, q.Marginal.SubRaw(1).BigInt())
	return uint32(lost.Quo(lost, q.Marginal.BigInt()).Uint64())
}

// Validate checks a pool.
func (p SimulatedPool) Validate() error {
	if !inRange(p.BaseReserve) || !inRange(p.QuoteReserve) || !p.BaseReserve.IsPositive() || !p.QuoteReserve.IsPositive() || p.FeeBps >= Bps {
		return invalid("pool %.80q needs two reserves and a fee under %d", p.Id, Bps)
	}
	return pledgeway.ValidateID(p.Id, MaxIDLength)
}

// Quote prices a trade on the curve x·y = k.
func (p SimulatedPool) Quote(sellBase bool, amountIn sdkmath.Int) VenueQuote {
	from, to := p.QuoteReserve.BigInt(), p.BaseReserve.BigInt()
	if sellBase {
		from, to = to, from
	}
	// The fee is rounded up, against the trader.
	fee := new(big.Int).Mul(amountIn.BigInt(), big.NewInt(int64(p.FeeBps)))
	fee.Add(fee, big.NewInt(Bps-1)).Quo(fee, big.NewInt(Bps))
	in := new(big.Int).Sub(amountIn.BigInt(), fee)
	gross := new(big.Int).Mul(in, to)
	return VenueQuote{
		Fee:       sdkmath.NewIntFromBigInt(fee),
		Out:       sdkmath.NewIntFromBigInt(new(big.Int).Quo(gross, new(big.Int).Add(from, in))),
		Marginal:  sdkmath.NewIntFromBigInt(new(big.Int).Quo(gross, from)),
		Simulated: true,
	}
}
