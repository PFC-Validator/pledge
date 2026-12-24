package types

import (
	"math/big"
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/exact"
	"github.com/terra-money/core/v2/x/poolguard/curve"
)

// Validate checks a curve's parameters.
func (c Curve) Validate() error {
	if c.FeeBps >= BasisPoints/2 {
		return invalid("fee_bps must be below %d", BasisPoints/2)
	}
	switch c.Kind {
	case CurveKind_CURVE_KIND_CONSTANT_PRODUCT:
		if c != (Curve{Kind: c.Kind, FeeBps: c.FeeBps, RetainedFeeBps: c.RetainedFeeBps}) {
			return invalid("a constant product only has fee_bps and retained_fee_bps")
		}
	case CurveKind_CURVE_KIND_PCL:
		if c.MaxFeeBps < c.FeeBps || c.MaxFeeBps >= BasisPoints/2 || c.FeeGamma == 0 || c.FeeGamma > 1e18 {
			return invalid("max_fee_bps must be fee_bps to %d and fee_gamma 1 to 10^18", BasisPoints/2-1)
		}
		if c.Amp < 100 || c.Amp > 1_000_000 || c.Gamma < 1e10 || c.Gamma > 1e17 {
			return invalid("amp must be 100 to 10^6 and gamma 10^10 to 10^17")
		}
		if c.HalfTimeSeconds <= 0 || c.HalfTimeSeconds > MaxHalfTimeSeconds || c.MinStepBps == 0 || c.MinStepBps > 1_000 || c.MaxStepBps == 0 || c.MaxStepBps > 1_000 {
			return invalid("half_time_seconds must be 1 to %d, and min_step_bps and max_step_bps 1 to 1000", MaxHalfTimeSeconds)
		}
	default:
		return invalid("unknown curve %s", c.Kind)
	}
	if c.RetainedFeeBps > BasisPoints {
		return invalid("retained_fee_bps must be at most %d", BasisPoints)
	}
	return nil
}

// At is the curve around a center.
func (c Curve) At(center sdkmath.Int) curve.Curve {
	if c.Kind != CurveKind_CURVE_KIND_PCL {
		return curve.ConstantProduct()
	}
	return curve.Curve{Amp: new(big.Int).SetUint64(c.Amp), Gamma: new(big.Int).SetUint64(c.Gamma), Center: center.BigInt()}
}

// Validate checks that no limit is left out.
func (b Bounds) Validate(p Params) error {
	if len(b.MinReserves) != 2 || !exact.Positive(b.MinReserves[0]) || !exact.Positive(b.MinReserves[1]) {
		return invalid("min_reserves must be two positive amounts")
	}
	if b.MaxOutflowBps == 0 || b.MaxOutflowBps > BasisPoints || b.MaxPriceMoveBps == 0 || b.MaxPriceMoveBps >= BasisPoints {
		return invalid("max_outflow_bps and max_price_move_bps must be positive and below one")
	}
	if b.NoReferenceReason != "" {
		if len(b.NoReferenceReason) > int(p.MaxReasonLength) || b.MaxDivergenceBps != 0 || b.MaxPriceAgeSeconds != 0 {
			return invalid("no_reference_reason must be at most %d bytes and goes without the limits of a reference", p.MaxReasonLength)
		}
		return nil
	}
	if b.MaxDivergenceBps == 0 || b.MaxDivergenceBps >= BasisPoints || b.MaxPriceAgeSeconds <= 0 || b.MaxPriceAgeSeconds > MaxPriceAgeSeconds {
		return invalid("max_divergence_bps and max_price_age_seconds are needed, or a no_reference_reason")
	}
	return nil
}

// Validate checks a guard.
func (g Guard) Validate(p Params) error {
	if err := g.Curve.Validate(); err != nil {
		return err
	}
	return g.Bounds.Validate(p)
}

// Digest identifies an exact guard of a pool.
func (g Guard) Digest(chainID, pool string) ([]byte, error) {
	return digest(pledgeway.PoolGuardDomain, &GuardBinding{ChainId: chainID, Pool: pool, Guard: g})
}

// Digest identifies a pool's exact state.
func (p Pool) Digest(chainID string) ([]byte, error) {
	return digest(pledgeway.PoolStateDomain, &StateBinding{ChainId: chainID, Pool: p})
}

func digest(domain string, m pledgeway.Marshaler) ([]byte, error) {
	b, err := pledgeway.SigningBytes(domain, m)
	if err != nil {
		return nil, err
	}
	return pledgeway.Hash(b), nil
}

// Copy returns a pool whose amounts can change without the original's.
func (p Pool) Copy() Pool {
	p.Reserves, p.Fees, p.FeeIndex, p.Losses = slices.Clone(p.Reserves), slices.Clone(p.Fees), slices.Clone(p.FeeIndex), slices.Clone(p.Losses)
	return p
}

// Index returns a denom's place in the pool.
func (p Pool) Index(denom string) (int, error) {
	i := slices.Index(p.Denoms, denom)
	if i < 0 {
		return 0, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "pool %s does not have %.80q", p.Id, denom)
	}
	return i, nil
}

// Coin is an amount of the pool's asset i.
func (p Pool) Coin(i int, amount sdkmath.Int) sdk.Coin {
	return sdk.Coin{Denom: p.Denoms[i], Amount: amount}
}

// Owed is what custody must hold of asset i.
func (p Pool) Owed(i int) sdkmath.Int { return p.Reserves[i].Add(p.Fees[i]) }

// Big returns the reserves as plain numbers.
func (p Pool) Big() [2]*big.Int { return [2]*big.Int{p.Reserves[0].BigInt(), p.Reserves[1].BigInt()} }

// At is the pool's curve now.
func (p Pool) At() curve.Curve { return p.Guard.Curve.At(p.Center) }

// Price is the marginal price of the first asset in the second.
func (p Pool) Price() (sdkmath.Int, error) {
	price, err := p.At().Price(p.Big())
	if err != nil {
		return sdkmath.Int{}, errorsmod.Wrap(pledgeway.ErrState, err.Error())
	}
	if price.Sign() == 0 || price.BitLen() > 200 {
		return sdkmath.Int{}, errorsmod.Wrap(pledgeway.ErrLimit, "the pool's price is out of range")
	}
	return sdkmath.NewIntFromBigInt(price), nil
}

// Credit gives fees to the present shares.
func (p *Pool) Credit(i int, amount sdkmath.Int) error {
	if amount.IsZero() {
		return nil
	}
	index := new(big.Int).Mul(amount.BigInt(), IndexUnit.BigInt())
	index.Quo(index, p.Shares.BigInt()).Add(index, p.FeeIndex[i].BigInt())
	if index.BitLen() > 250 {
		return errorsmod.Wrap(pledgeway.ErrLimit, "the pool has too few shares for this fee")
	}
	p.Fees[i], p.FeeIndex[i] = p.Fees[i].Add(amount), sdkmath.NewIntFromBigInt(index)
	return nil
}

// NewShare is an account that starts to earn now.
func NewShare(p Pool, owner string) Share {
	zero := sdkmath.ZeroInt()
	return Share{Pool: p.Id, Owner: owner, Shares: zero, FeeIndex: slices.Clone(p.FeeIndex), Owed: []sdkmath.Int{zero, zero}}
}

// Settle counts the fees that the shares have earned up to now, once.
func (s *Share) Settle(p Pool) {
	s.Owed, s.FeeIndex = s.Earned(p), slices.Clone(p.FeeIndex)
}

// Earned is what the shares have earned and nobody has paid out.
func (s Share) Earned(p Pool) []sdkmath.Int {
	owed := make([]sdkmath.Int, 2)
	for i := range owed {
		owed[i] = s.Owed[i].Add(exact.MulDiv(s.Shares, p.FeeIndex[i].Sub(s.FeeIndex[i]), IndexUnit))
	}
	return owed
}

// Burn takes shares out of an account.
func (s *Share) Burn(shares sdkmath.Int) error {
	if shares.GT(s.Shares) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "the account has %s shares", s.Shares)
	}
	s.Shares = s.Shares.Sub(shares)
	return nil
}

// Empty reports whether nothing is left in an account.
func (s Share) Empty() bool { return s.Shares.IsZero() && s.Owed[0].IsZero() && s.Owed[1].IsZero() }

// Distance is how far a price is from another one, in hundredths of a percent
// and rounded up.
func Distance(price, from sdkmath.Int) sdkmath.Int {
	return sdkmath.NewIntFromBigInt(curve.Up(new(big.Int).Mul(price.Sub(from).Abs().BigInt(), big.NewInt(BasisPoints)), from.BigInt()))
}
