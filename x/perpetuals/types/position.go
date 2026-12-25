package types

import (
	"math/big"

	sdkmath "cosmossdk.io/math"
)

// NewPosition is an account without anything in it.
func NewPosition(m Market, trader string) Position {
	zero := sdkmath.ZeroInt()
	return Position{Market: m.Id, Trader: trader, Cost: zero, Margin: zero, Claim: zero, FundingIndex: m.FundingIndex, Realized: zero, Funding: zero, Fees: zero}
}

// Empty reports whether nothing is left in a position.
func (p Position) Empty() bool { return p.Lots == 0 && p.Margin.IsZero() && p.Claim.IsZero() }

// AbsLots is the number of lots, whatever the direction.
func (p Position) AbsLots() uint64 { return size(p.Lots) }

func size(lots int64) uint64 {
	if lots < 0 {
		return uint64(-lots)
	}
	return uint64(lots)
}

// Funds is what a loss can be taken from.
func (p Position) Funds() sdkmath.Int { return p.Margin.Add(p.Claim) }

// OutstandingFunding is what the position has to pay since it was settled, or
// gets when it is negative.
func (p Position) OutstandingFunding(m Market) sdkmath.Int {
	return m.FundingIndex.Sub(p.FundingIndex).MulRaw(p.Lots)
}

// SettleFunding adds the outstanding funding to the cost. It is a loss or a
// profit like any other until the lots are closed.
func (p *Position) SettleFunding(m Market) {
	due := p.OutstandingFunding(m)
	p.Cost, p.Funding, p.FundingIndex = p.Cost.Add(due), p.Funding.Add(due), m.FundingIndex
}

// Trade adds lots, negative ones for a sale, at an exact value per lot. Lots
// against the position close it first, and realize their part of the cost. That
// part is rounded up, so the lots that stay never cost more than before. What
// rounding moves stays in the position, and nothing is lost between them.
func (p *Position) Trade(lots int64, each sdkmath.Int) (closed, opened uint64, realized sdkmath.Int) {
	realized = sdkmath.ZeroInt()
	if p.Lots != 0 && (p.Lots > 0) != (lots > 0) {
		part := lots
		if size(lots) > p.AbsLots() {
			part = -p.Lots
		}
		closed = size(part)
		released := ceilQuo(p.Cost.Mul(sdkmath.NewIntFromUint64(closed)), sdkmath.NewIntFromUint64(p.AbsLots()))
		realized = released.Add(each.MulRaw(part)).Neg()
		p.Cost, p.Lots, lots = p.Cost.Sub(released), p.Lots+part, lots-part
	}
	p.Cost, p.Lots = p.Cost.Add(each.MulRaw(lots)), p.Lots+lots
	return closed, size(lots), realized
}

// ceilQuo is a / b rounded up, also for a negative a.
func ceilQuo(a, b sdkmath.Int) sdkmath.Int {
	q, r := new(big.Int).QuoRem(a.BigInt(), b.BigInt(), new(big.Int))
	if r.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	return sdkmath.NewIntFromBigInt(q)
}

// Risk is a position measured at a price, with its funding settled.
type Risk struct {
	// Value is the size at the price.
	Value sdkmath.Int
	// Unrealized is what closing at the price would realize.
	Unrealized sdkmath.Int
	// Equity counts every claim and unrealized profit, and Funded none of
	// them: it is the coins less what the position is short of.
	Equity, Funded sdkmath.Int
}

// Risk measures a position.
func (p Position) Risk(t Terms, price uint64) Risk { return p.risk(t.Value(1, price)) }

// risk measures a position with an exact value for each lot.
func (p Position) risk(each sdkmath.Int) Risk {
	r := Risk{Value: each.Mul(sdkmath.NewIntFromUint64(p.AbsLots()))}
	r.Unrealized = each.MulRaw(p.Lots).Sub(p.Cost)
	gain := p.Claim.Add(r.Unrealized)
	r.Equity = p.Margin.Add(gain)
	r.Funded = p.Margin.Add(sdkmath.MinInt(sdkmath.ZeroInt(), gain))
	return r
}

// Required is a part of the value, rounded up.
func (r Risk) Required(bps uint32) sdkmath.Int {
	return ceilQuo(r.Value.MulRaw(int64(bps)), sdkmath.NewInt(BasisPoints))
}

// Lacking is what a position is short of its maintenance margin, and the value
// that needs it. It is measured at the index or the mark, whichever is better
// for the position, and not positive for one that is safe there.
func (p Position) Lacking(m Market, index uint64) (missing, value sdkmath.Int) {
	each := m.Terms.Value(1, index)
	if above := m.above(index); above.IsPositive() == (p.Lots > 0) {
		each = each.Add(above)
	}
	r := p.risk(each)
	return r.Required(m.Config.MaintenanceMarginBps).Sub(r.Equity), r.Value
}

// Withdrawable is the margin that the position does not need.
func (p Position) Withdrawable(r Risk, initialBps uint32) sdkmath.Int {
	return sdkmath.MaxInt(sdkmath.ZeroInt(), sdkmath.MinInt(p.Margin, r.Funded.Sub(r.Required(initialBps))))
}

// Improved reports whether a position has at least as much equity for its value
// as before.
func (r Risk) Improved(before Risk) bool {
	after := new(big.Int).Mul(r.Equity.BigInt(), before.Value.BigInt())
	return after.Cmp(new(big.Int).Mul(before.Equity.BigInt(), r.Value.BigInt())) >= 0
}

// KeptShare reports whether the lots that stay have at least the funds for each
// that they had before. It needs no price: at any price they are then as safe
// as before.
func (p Position) KeptShare(before Position) bool {
	return p.Funds().Mul(sdkmath.NewIntFromUint64(before.AbsLots())).GTE(before.Funds().Mul(sdkmath.NewIntFromUint64(p.AbsLots())))
}
