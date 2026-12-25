package types

import (
	"math/big"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// A pool's shares are priced as if there were always VirtualShares more of
// them, which own VirtualAssets more. Raising the price of a share by a unit
// then costs about VirtualShares units while the pool is nearly empty, so the
// first depositor cannot make the next one's shares round to nothing at a
// profit. The virtual shares are nobody's: what falls to them, and what is
// lost to rounding, stays with the pool.
var (
	VirtualShares = sdkmath.NewInt(1_000_000)
	VirtualAssets = sdkmath.OneInt()
)

// interestScale is the denominator of Pool.Interest. Interest in this unit is
// a product of whole numbers and has no rounding, so it does not matter how
// often it is counted.
var interestScale = sdkmath.NewInt(BasisPoints * SecondsPerYear)

// mulDiv returns a*b/c in whole units, rounded down or up. The product can be
// larger than an Int. A result above 2^200 is refused.
func mulDiv(a, b, c sdkmath.Int, up bool) (sdkmath.Int, error) {
	q, r := new(big.Int).QuoRem(new(big.Int).Mul(a.BigInt(), b.BigInt()), c.BigInt(), new(big.Int))
	if up && r.Sign() != 0 {
		q.Add(q, big.NewInt(1))
	}
	if q.BitLen() > 200 {
		return sdkmath.Int{}, errorsmod.Wrap(pledgeway.ErrLimit, "an amount is out of range")
	}
	return sdkmath.NewIntFromBigInt(q), nil
}

// Value is what a pool's shares own together, in its denom.
type Value struct {
	// Low rounds every part down and prices what leaves. High rounds them up and
	// prices what comes in.
	Low, High sdkmath.Int
}

// Worth is what an amount of a priced asset is worth, rounded down and up.
func Worth(amount sdkmath.Int, price expected.ReferencePrice) (Value, error) {
	unit := sdkmath.NewIntFromBigInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(price.Scale)), nil))
	low, err := mulDiv(amount, price.Mantissa, unit, false)
	if err != nil {
		return Value{}, err
	}
	high, err := mulDiv(amount, price.Mantissa, unit, true)
	return Value{low, high}, err
}

// Value adds up the pool's assets. prices has one entry for each holding, in
// their order. An empty holding needs no price.
func (p Pool) Value(prices []expected.ReferencePrice) (Value, error) {
	book := p.Book()
	v := Value{book.Add(p.Interest.Quo(interestScale)), book.Add(ceilQuo(p.Interest, interestScale))}
	for i, h := range p.Holdings {
		if h.Amount.IsZero() {
			continue
		}
		w, err := Worth(h.Amount, prices[i])
		if err != nil {
			return Value{}, err
		}
		v.Low, v.High = v.Low.Add(w.Low), v.High.Add(w.High)
	}
	return v, nil
}

func ceilQuo(a, b sdkmath.Int) sdkmath.Int {
	return a.Add(b).SubRaw(1).Quo(b)
}

// Book is cash and loans, which need no valuation.
func (p Pool) Book() sdkmath.Int { return p.Cash.Add(p.Principal) }

// Liabilities is what custody holds besides the shares' cash.
func (p Pool) Liabilities() sdkmath.Int {
	return p.PendingDeposits.Add(p.Payable).Add(p.Reserve).Add(p.Recovering)
}

// IsPriced reports whether the pool holds anything that needs a price.
func (p Pool) IsPriced() bool {
	for _, h := range p.Holdings {
		if h.Amount.IsPositive() {
			return true
		}
	}
	return false
}

// SharesFor is what a deposit buys, rounded down.
func (p Pool) SharesFor(amount sdkmath.Int, v Value) (sdkmath.Int, error) {
	return mulDiv(amount, p.TotalShares.Add(VirtualShares), v.High.Add(VirtualAssets), false)
}

// AmountFor is what shares are paid, rounded down.
func (p Pool) AmountFor(shares sdkmath.Int, v Value) (sdkmath.Int, error) {
	return mulDiv(shares, v.Low.Add(VirtualAssets), p.TotalShares.Add(VirtualShares), false)
}

// SharesToPay is how many shares an amount costs, rounded up.
func (p Pool) SharesToPay(amount sdkmath.Int, v Value) (sdkmath.Int, error) {
	return mulDiv(amount, p.TotalShares.Add(VirtualShares), v.Low.Add(VirtualAssets), true)
}

// PartOf is the shares' part of one of the pool's assets, rounded down.
func (p Pool) PartOf(shares, asset sdkmath.Int) (sdkmath.Int, error) {
	return mulDiv(shares, asset, p.TotalShares.Add(VirtualShares), false)
}

// Accrue brings the pool up to a consensus time. It returns the subsidy that
// the reserve paid.
//
// Interest is simple: it grows on the principal only. The subsidy grows on
// cash and loans, so that no price can change it, and stops with the reserve:
// what the reserve could not pay is not owed. Neither can be earned by a
// deposit that did not stay, because both follow time.
func (p *Pool) Accrue(now int64) sdkmath.Int {
	seconds := now - p.AccruedUnixTime
	if seconds <= 0 {
		return sdkmath.ZeroInt()
	}
	index := sdkmath.NewInt(seconds).MulRaw(int64(p.Terms.RateBps))
	p.DebtIndex = p.DebtIndex.Add(index)
	p.Interest = p.Interest.Add(p.Principal.Mul(index))

	subsidy := sdkmath.ZeroInt()
	if p.TotalShares.IsPositive() && p.Reserve.IsPositive() {
		due := p.Book().MulRaw(int64(p.Terms.SubsidyBps)).MulRaw(seconds).Add(p.SubsidyRemainder)
		subsidy, p.SubsidyRemainder = due.Quo(interestScale), due.Mod(interestScale)
		if subsidy.GTE(p.Reserve) {
			subsidy, p.SubsidyRemainder = p.Reserve, sdkmath.ZeroInt()
		}
	}
	released := p.Recovering
	if left := p.RecoveredUnixTime - p.AccruedUnixTime; seconds < left {
		released = p.Recovering.MulRaw(seconds).QuoRaw(left)
	}
	p.Reserve, p.SubsidyPaid = p.Reserve.Sub(subsidy), p.SubsidyPaid.Add(subsidy)
	p.Recovering = p.Recovering.Sub(released)
	p.Cash = p.Cash.Add(subsidy).Add(released)
	p.AccruedUnixTime = now
	return subsidy
}

// Accrue counts the interest of a line up to the pool's.
func (l *Line) Accrue(p Pool) {
	l.Interest = l.Interest.Add(l.Principal.Mul(p.DebtIndex.Sub(l.DebtIndex)))
	l.DebtIndex = p.DebtIndex
}

// Owed is the line's debt, rounded up to whole units.
func (l Line) Owed() sdkmath.Int { return l.Principal.Add(ceilQuo(l.Interest, interestScale)) }

// Overdue reports whether a debt is left at the end of the line.
func (l Line) Overdue(now int64) bool { return l.Principal.IsPositive() && now >= l.RepayByUnixTime }

// Draw lends an amount.
func (p *Pool) Draw(l *Line, amount sdkmath.Int) {
	l.Principal, p.Principal = l.Principal.Add(amount), p.Principal.Add(amount)
	p.Cash = p.Cash.Sub(amount)
}

// Repay takes back at most what is owed, interest first.
func (p *Pool) Repay(l *Line, amount sdkmath.Int) {
	interest := sdkmath.MinInt(amount, l.Owed().Sub(l.Principal))
	// The last unit of interest can pay for less than a whole one.
	settled := sdkmath.MinInt(l.Interest, interest.Mul(interestScale))
	l.Interest, p.Interest = l.Interest.Sub(settled), p.Interest.Sub(settled)
	principal := amount.Sub(interest)
	l.Principal, p.Principal = l.Principal.Sub(principal), p.Principal.Sub(principal)
	p.Cash = p.Cash.Add(amount)
}

// WriteOff takes a loan out of the pool's assets and returns the loss.
func (p *Pool) WriteOff(l *Line) sdkmath.Int {
	loss := l.Owed()
	p.Interest, p.Principal = p.Interest.Sub(l.Interest), p.Principal.Sub(l.Principal)
	p.WrittenOff = p.WrittenOff.Add(loss)
	l.WrittenOff = l.WrittenOff.Add(loss)
	l.Principal, l.Interest, l.Ceiling = sdkmath.ZeroInt(), sdkmath.ZeroInt(), sdkmath.ZeroInt()
	return loss
}

// Recover takes a payment towards a recognized loss. It reaches the shares
// evenly over the pool's recovery period, because otherwise a deposit just
// before it would take a part of it. The period of a later payment is mixed
// in by weight, so that a small one cannot hold a large one back.
func (p *Pool) Recover(l *Line, amount sdkmath.Int) {
	l.WrittenOff, p.Recovered = l.WrittenOff.Sub(amount), p.Recovered.Add(amount)
	left := max(p.RecoveredUnixTime-p.AccruedUnixTime, 0)
	total := p.Recovering.Add(amount)
	seconds := ceilQuo(p.Recovering.MulRaw(left).Add(amount.MulRaw(p.Terms.RecoverySeconds)), total)
	p.Recovering, p.RecoveredUnixTime = total, p.AccruedUnixTime+seconds.Int64()
}

// Borrowable is the cash that may still be lent.
func (p Pool) Borrowable() sdkmath.Int {
	most := p.Book().MulRaw(int64(p.Terms.MaxUtilizationBps)).QuoRaw(BasisPoints).Sub(p.Principal)
	return sdkmath.MaxInt(sdkmath.MinInt(most, p.Cash), sdkmath.ZeroInt())
}

// Trade counts the value of a trade towards the day's limit.
func (p *Pool) Trade(now int64, value sdkmath.Int) error {
	if day := now / SecondsPerDay; day != p.TradeDay {
		p.TradeDay, p.Traded = day, sdkmath.ZeroInt()
	}
	p.Traded = p.Traded.Add(value)
	if p.Traded.GT(p.Terms.MaxDailyTrade) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "pool %s may trade %s in a day", p.Id, p.Terms.MaxDailyTrade)
	}
	return nil
}
