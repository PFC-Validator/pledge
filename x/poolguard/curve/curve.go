// Package curve has the invariants of two-asset pools in exact integers.
//
// Every invariant is a statement about whole numbers that is true or false for
// a pair of reserves. A result is found by bisection on that statement, so
// there is no approximation that could end on the wrong side, and the work is
// bounded by the number of bits.
//
// The concentrated curve follows the published two-asset CryptoSwap invariant
//
//	K·D·(x+y) + x·y = K·D² + D²/4,  K = A·K0·γ²/(γ+1−K0)²,  K0 = 4xy/D²
//
// It is this module's own implementation and has not been compared with any
// deployed contract.
package curve

import (
	"errors"
	"math/big"
)

// Unit is one, for prices, gamma and every other fraction.
var Unit = pow10(18)

var (
	one         = big.NewInt(1)
	four        = big.NewInt(4)
	hundred     = big.NewInt(100)
	basisPoints = big.NewInt(10_000)
	// valueUnit scales the value of a share.
	valueUnit = pow10(27)
)

// ErrEmpty means that a reserve is not positive, so there is no price.
var ErrEmpty = errors.New("a curve needs two positive reserves")

func pow10(n int64) *big.Int { return new(big.Int).Exp(big.NewInt(10), big.NewInt(n), nil) }

func mul(a *big.Int, rest ...*big.Int) *big.Int {
	r := new(big.Int).Set(a)
	for _, b := range rest {
		r.Mul(r, b)
	}
	return r
}

func add(a, b *big.Int) *big.Int { return new(big.Int).Add(a, b) }
func sub(a, b *big.Int) *big.Int { return new(big.Int).Sub(a, b) }

// Up divides two positive numbers and rounds up.
func Up(a, b *big.Int) *big.Int {
	r := add(a, b)
	return r.Quo(r.Sub(r, one), b)
}

// Curve is an invariant. Amp zero is a constant product, for which Center has
// to be Unit.
type Curve struct {
	Amp    *big.Int // times 100
	Gamma  *big.Int
	Center *big.Int
}

// ConstantProduct is the curve x·y.
func ConstantProduct() Curve { return Curve{Amp: new(big.Int), Gamma: new(big.Int), Center: Unit} }

func (c Curve) scaled(r [2]*big.Int) (x, y *big.Int) { return mul(r[0], c.Center), mul(r[1], Unit) }

// Holds reports whether reserves are worth at least the invariant d.
func (c Curve) Holds(d *big.Int, r [2]*big.Int) bool {
	x, y := c.scaled(r)
	return c.holds(d, x, y)
}

func (c Curve) holds(d, x, y *big.Int) bool {
	p, q := mul(four, x, y), mul(d, d)
	if p.Cmp(q) >= 0 {
		return true
	}
	if c.Amp.Sign() == 0 {
		return false
	}
	s := add(x, y)
	if s.Cmp(d) < 0 {
		return false
	}
	// (P−Q)·(G·Q−W·P)² + 4·A·γ²·P·Q·D·(S−D) ≥ 0
	w := c.width(p, q)
	left := mul(hundred, sub(q, p), w, w)
	right := mul(four, c.Amp, c.Gamma, c.Gamma, p, q, d, sub(s, d))
	return right.Cmp(left) >= 0
}

func (c Curve) width(p, q *big.Int) *big.Int {
	return sub(mul(add(c.Gamma, Unit), q), mul(Unit, p))
}

// least returns the smallest number in (lo, hi] for which ok holds. It must
// hold for hi, and for every number above one for which it holds.
func least(lo, hi *big.Int, ok func(*big.Int) bool) *big.Int {
	lo, hi = new(big.Int).Set(lo), new(big.Int).Set(hi)
	for {
		mid := add(lo, hi)
		mid.Rsh(mid, 1)
		if mid.Cmp(lo) == 0 {
			return hi
		}
		if ok(mid) {
			hi = mid
		} else {
			lo = mid
		}
	}
}

// Invariant returns the largest invariant that the reserves hold, and the
// smallest number that is not below the exact one.
func (c Curve) Invariant(r [2]*big.Int) (down, up *big.Int, err error) {
	if r[0].Sign() <= 0 || r[1].Sign() <= 0 {
		return nil, nil, ErrEmpty
	}
	x, y := c.scaled(r)
	root := new(big.Int).Sqrt(mul(four, x, y))
	// The invariant is between twice the geometric mean and the sum.
	above := add(root, one)
	if c.holds(above, x, y) {
		above = least(above, add(add(x, y), one), func(d *big.Int) bool { return !c.holds(d, x, y) })
	}
	return sub(above, one), above, nil
}

// Reserve returns the least reserve of asset out that holds d together with
// the other reserve.
func (c Curve) Reserve(d *big.Int, r [2]*big.Int, out int) (*big.Int, error) {
	if r[1-out].Sign() <= 0 {
		return nil, ErrEmpty
	}
	r[out] = new(big.Int)
	x, y := c.scaled(r)
	unit, other := c.Center, y
	if out == 1 {
		unit, other = Unit, x
	}
	// At this reserve the geometric mean alone is enough.
	hi := Up(mul(d, d), mul(four, unit, other))
	return least(new(big.Int), hi, func(n *big.Int) bool {
		v := r
		v[out] = n
		return c.Holds(d, v)
	}), nil
}

// Price is the marginal price of the first asset in the second, times Unit and
// rounded down.
func (c Curve) Price(r [2]*big.Int) (*big.Int, error) {
	d, _, err := c.Invariant(r)
	if err != nil {
		return nil, err
	}
	x, y := c.scaled(r)
	if c.Amp.Sign() == 0 {
		return new(big.Int).Quo(mul(y, Unit), x), nil
	}
	// The two partial derivatives of the statement in holds.
	p, q := mul(four, x, y), mul(d, d)
	w := c.width(p, q)
	k := mul(four, c.Amp, c.Gamma, c.Gamma, q, d)
	m := add(mul(w, w), mul(big.NewInt(2), Unit, sub(q, p), w))
	m = add(m.Mul(m, hundred), mul(k, sub(add(x, y), d)))
	n := mul(k, x, y)
	return new(big.Int).Quo(mul(c.Center, add(mul(y, m), n)), add(mul(x, m), n)), nil
}

// Value is the geometric mean of a balanced pool with invariant d for each
// share. Unlike d itself it can be compared across centers.
func (c Curve) Value(d, shares *big.Int) *big.Int {
	v := mul(d, valueUnit)
	v = new(big.Int).Sqrt(v.Mul(v, v).Quo(v, mul(four, c.Center, Unit)))
	return v.Quo(v, shares)
}

// Fee is the part of an amount that a trade costs, rounded up. It goes from
// base to max hundredths of a percent as the reserves leave balance.
func (c Curve) Fee(amount *big.Int, r [2]*big.Int, base, max uint32, gamma uint64) *big.Int {
	num, den := big.NewInt(int64(base)), new(big.Int).Set(one)
	if c.Amp.Sign() > 0 {
		x, y := c.scaled(r)
		s := add(x, y)
		s.Mul(s, s)
		// off is one minus how balanced the reserves are.
		off := sub(Unit, new(big.Int).Quo(mul(four, x, y, Unit), s))
		g := new(big.Int).SetUint64(gamma)
		den = add(g, off)
		num = add(num.Mul(num, g), mul(big.NewInt(int64(max)), off))
	}
	return Up(mul(amount, num), mul(den, basisPoints))
}
