package types

import (
	"math"
	"math/big"
	"slices"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

const (
	maxPeriodBlocks = 1 << 32
	maxParts        = 1_000_000
	maxLimits       = 32
	// MaxStatements bounds the denoms of one close.
	MaxStatements = 64
)

// maxNet bounds the carry in both directions.
var maxNet = sdkmath.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 160))

// Validate checks the calendar.
func (c Calendar) Validate() error {
	if c.AnchorHeight <= 0 || c.AnchorHeight > maxHeight || c.PeriodBlocks == 0 || c.PeriodBlocks > maxPeriodBlocks {
		return invalid("a calendar needs a positive anchor and 1 to %d blocks in a period", uint64(maxPeriodBlocks))
	}
	return nil
}

// Start returns the first height of a period.
func (c Calendar) Start(period uint64) (int64, error) {
	if period > uint64(maxHeight)/c.PeriodBlocks {
		return 0, invalid("period %d is out of range", period)
	}
	return c.AnchorHeight + int64(period*c.PeriodBlocks), nil
}

// Period returns the period of a height, or false before the first one.
func (c Calendar) Period(height int64) (uint64, bool) {
	if height < c.AnchorHeight {
		return 0, false
	}
	return uint64(height-c.AnchorHeight) / c.PeriodBlocks, true
}

// Validate checks a policy.
func (p AllocationPolicy) Validate() error {
	if p.Revision == 0 || p.Predecessor >= p.Revision {
		return invalid("policy %d cannot follow %d", p.Revision, p.Predecessor)
	}
	if err := checkReference(p.Reference); err != nil {
		return err
	}
	if p.BurnBps > Bps || p.PolBps > Bps || p.ReserveBps > Bps || p.BurnBps+p.PolBps+p.ReserveBps != Bps {
		return invalid("burn_bps, pol_bps and reserve_bps must add up to %d", Bps)
	}
	if p.BtcParts > maxParts || p.UsdParts > maxParts || p.ReserveBps > 0 && p.BtcParts+p.UsdParts == 0 {
		return invalid("a reserve needs btc_parts or usd_parts, each at most %d", maxParts)
	}
	if p.NoticeBlocks == 0 || p.NoticeBlocks > maxNotice {
		return invalid("notice_blocks must be 1 to %d", uint64(maxNotice))
	}
	if err := CheckAmount("drift_alert", p.DriftAlert); err != nil {
		return err
	}
	if len(p.Limits) > maxLimits {
		return invalid("a policy limits at most %d denoms", maxLimits)
	}
	for i, l := range p.Limits {
		if err := sdk.ValidateDenom(l.Denom); err != nil {
			return invalid("limits: %v", err)
		}
		if i > 0 && l.Denom <= p.Limits[i-1].Denom {
			return invalid("the limits are repeated or out of order")
		}
		if err := CheckAmount("floor", l.Floor); err != nil {
			return err
		}
		if err := CheckAmount("period_cap", l.PeriodCap); err != nil {
			return err
		}
		if err := CheckAmount("min_batch", l.MinBatch); err != nil {
			return err
		}
		if l.PeriodCap.IsPositive() && (!l.MinBatch.IsPositive() || l.MinBatch.GT(l.PeriodCap)) {
			return invalid("min_batch of %s must be 1 to period_cap", l.Denom)
		}
	}
	return nil
}

// Limit returns the limits of a denom. Without any, nothing is allocated.
func (p AllocationPolicy) Limit(denom string) DenomLimit {
	if i := slices.IndexFunc(p.Limits, func(l DenomLimit) bool { return l.Denom == denom }); i >= 0 {
		return p.Limits[i]
	}
	zero := sdkmath.ZeroInt()
	return DenomLimit{Denom: denom, Floor: zero, PeriodCap: zero, MinBatch: zero}
}

// Outer and Inner are the weights of the two splits.
func (p AllocationPolicy) Outer() []uint64 {
	return []uint64{uint64(p.BurnBps), uint64(p.PolBps), uint64(p.ReserveBps)}
}

func (p AllocationPolicy) Inner() []uint64 { return []uint64{uint64(p.BtcParts), uint64(p.UsdParts)} }

// Allocate splits a budget into the four legs. They add up to it.
func (p AllocationPolicy) Allocate(budget sdkmath.Int) (burn, pol, btc, usd sdkmath.Int) {
	outer := Apportion(budget, p.Outer())
	btc, usd = sdkmath.ZeroInt(), sdkmath.ZeroInt()
	if outer[2].IsPositive() {
		inner := Apportion(outer[2], p.Inner())
		btc, usd = inner[0], inner[1]
	}
	return outer[0], outer[1], btc, usd
}

// Validate checks a statement's amounts.
func (s Statement) Validate() error {
	if err := sdk.ValidateDenom(s.Denom); err != nil {
		return invalid("statement: %v", err)
	}
	for _, a := range []struct {
		field  string
		amount sdkmath.Int
	}{
		{"pool_earnings", s.PoolEarnings}, {"expenses", s.Expenses}, {"corrections", s.Corrections}, {"spendable", s.Spendable},
		{"commitments", s.Commitments}, {"other_awards", s.OtherAwards}, {"restricted", s.Restricted},
	} {
		if err := CheckAmount(a.field, a.amount); err != nil {
			return err
		}
	}
	return nil
}

// Inputs are what the chain itself knows about a denom at a cutoff.
type Inputs struct{ Carry, Fees, Releases, OpenAwards sdkmath.Int }

// Compute closes one denom. held is the balance after every claim on it.
// The budget is still zero, because it depends on every other denom's floor.
func Compute(s Statement, in Inputs, limit DenomLimit) (e CloseEntry, belowFloor bool, err error) {
	zero := sdkmath.ZeroInt()
	e = CloseEntry{Statement: s, Fees: in.Fees, Releases: in.Releases, OpenAwards: in.OpenAwards, Budget: zero, Burn: zero, Pol: zero, Btc: zero, Usd: zero}
	e.Net = in.Carry.Add(in.Fees).Add(s.PoolEarnings).Add(in.Releases).Sub(s.Expenses).Sub(s.Corrections)
	if e.Net.Abs().GT(maxNet) {
		return e, false, invalid("the net amount of %s is out of range", s.Denom)
	}
	left := s.Spendable.Sub(s.Commitments).Sub(in.OpenAwards).Sub(s.OtherAwards).Sub(s.Restricted)
	e.Free, e.Carry = sdkmath.MaxInt(zero, left.Sub(limit.Floor)), e.Net
	return e, limit.Floor.IsPositive() && left.LT(limit.Floor), nil
}

// Budget earmarks what a closed denom allows and splits it.
func (e *CloseEntry) Allot(p AllocationPolicy) {
	limit := p.Limit(e.Statement.Denom)
	budget := sdkmath.MinInt(sdkmath.MinInt(sdkmath.MaxInt(sdkmath.ZeroInt(), e.Net), e.Free), limit.PeriodCap)
	if !budget.IsPositive() || budget.LT(limit.MinBatch) {
		return
	}
	e.Budget, e.Carry = budget, e.Net.Sub(budget)
	e.Burn, e.Pol, e.Btc, e.Usd = p.Allocate(budget)
}

// Amount returns the entry's part for a leg.
func (e CloseEntry) Amount(leg Leg) sdkmath.Int {
	switch leg {
	case Leg_LEG_BURN:
		return e.Burn
	case Leg_LEG_POL:
		return e.Pol
	case Leg_LEG_BTC:
		return e.Btc
	case Leg_LEG_USD:
		return e.Usd
	case Leg_LEG_RESERVE:
		return e.Btc.Add(e.Usd)
	}
	return sdkmath.ZeroInt()
}

// AwardLegs are the legs that get awards, in order.
var AwardLegs = []Leg{Leg_LEG_BURN, Leg_LEG_POL, Leg_LEG_BTC, Leg_LEG_USD}

// Open is what is left of an award.
func (a Award) Open() sdkmath.Int { return a.Amount.Sub(a.Released) }

// Exceeds reports whether the rounding is more than threshold atoms.
func (d Drift) Exceeds(threshold sdkmath.Int) bool {
	divisor := sdkmath.NewIntFromUint64(d.Divisor)
	return d.Assigned.Mul(divisor).Sub(d.Target).Abs().GT(threshold.Mul(divisor))
}

// NextRevision is one above the highest that was ever used.
func NextRevision(last uint64) (uint64, error) {
	if last == math.MaxUint64 {
		return 0, invalid("there are no revisions left")
	}
	return last + 1, nil
}
