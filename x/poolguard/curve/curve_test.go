package curve

import (
	"math"
	"math/big"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"
)

func i(v int64) *big.Int { return big.NewInt(v) }

func pcl(amp, gamma, center int64) Curve {
	return Curve{Amp: i(amp), Gamma: i(gamma), Center: new(big.Int).Mul(i(center), i(1_000_000_000_000))}
}

// residual is the published formula in floating point: its left minus its
// right side over D².
func residual(c Curve, d *big.Int, r [2]*big.Int) float64 {
	f := func(n *big.Int) float64 { v, _ := new(big.Float).SetInt(n).Float64(); return v }
	x, y := c.scaled(r)
	X, Y, D := f(x), f(y), f(d)
	k0, g, a := 4*X/D*Y/D, f(c.Gamma)/1e18, f(c.Amp)/100
	k := a * k0 * g * g / (g + 1 - k0) / (g + 1 - k0)
	return k*(X+Y)/D + X/D*Y/D - k - 0.25
}

func random(r *rand.Rand) (Curve, [2]*big.Int) {
	c := ConstantProduct()
	if r.Intn(4) > 0 {
		c = pcl(100+r.Int63n(50_000), int64(math.Pow(10, 11+r.Float64()*5)), 1+r.Int63n(5_000_000))
	}
	a := new(big.Int).Mul(i(1_000+r.Int63n(1_000_000)), i(1+r.Int63n(1_000_000)))
	b := new(big.Int).Quo(new(big.Int).Mul(new(big.Int).Mul(a, c.Center), i(200+r.Int63n(4_000))), new(big.Int).Mul(Unit, i(1_000)))
	return c, [2]*big.Int{a, b.Add(b, i(1_000))}
}

func TestInvariantIsExactAndMatchesTheFormula(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for n := range 2_000 {
		c, v := random(r)
		down, up, err := c.Invariant(v)
		require.NoError(t, err)
		require.True(t, c.Holds(down, v) && !c.Holds(new(big.Int).Add(down, one), v), n)
		// The two are the same just when the statement is an equation.
		x, y := c.scaled(v)
		if c.compare(down, x, y) == 0 {
			require.Equal(t, down, up)
		} else {
			require.Equal(t, int64(1), new(big.Int).Sub(up, down).Int64())
		}
		if c.Amp.Sign() > 0 {
			// The formula loses digits when the reserves are balanced, so the
			// residual is compared with that of a slightly different invariant.
			off := new(big.Int).Add(down, new(big.Int).Quo(down, i(10_000)))
			require.Less(t, math.Abs(residual(c, down, v)), math.Abs(residual(c, off, v)), n)
		}
	}
}

func TestReserveIsTheLeastThatHolds(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	for n := range 2_000 {
		c, v := random(r)
		_, up, err := c.Invariant(v)
		require.NoError(t, err)
		out := r.Intn(2)
		w := v
		w[1-out] = new(big.Int).Add(v[1-out], new(big.Int).Quo(v[1-out], i(1+r.Int63n(1_000))))
		y, err := c.Reserve(up, w, out)
		require.NoError(t, err)
		w[out] = y
		require.True(t, c.Holds(up, w), n)
		w[out] = new(big.Int).Sub(y, one)
		require.False(t, c.Holds(up, w), n)
		require.LessOrEqual(t, y.Cmp(v[out]), 0, "more of one asset never needs more of the other")
	}
}

// The marginal price is what a small trade gets.
func TestPriceIsTheSlope(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	for n := range 2_000 {
		c, v := random(r)
		big1 := pow10(12)
		v[0], v[1] = new(big.Int).Mul(v[0], big1), new(big.Int).Mul(v[1], big1)
		price, err := c.Price(v)
		require.NoError(t, err)
		_, up, err := c.Invariant(v)
		require.NoError(t, err)
		step := new(big.Int).Quo(v[0], pow10(8))
		w := [2]*big.Int{new(big.Int).Add(v[0], step), v[1]}
		y, err := c.Reserve(up, w, 1)
		require.NoError(t, err)
		got, _ := new(big.Float).Quo(new(big.Float).SetInt(new(big.Int).Sub(v[1], y)), new(big.Float).SetInt(step)).Float64()
		want, _ := new(big.Float).Quo(new(big.Float).SetInt(price), new(big.Float).SetInt(Unit)).Float64()
		require.InEpsilon(t, want, got, 1e-3, "%d: %v", n, c)
	}
}

func TestConcentrationAndFees(t *testing.T) {
	c := pcl(4_000, 100_000_000_000_000, 1_000_000)
	v := [2]*big.Int{i(1_000_000_000), i(1_000_000_000)}
	price, err := c.Price(v)
	require.NoError(t, err)
	require.InDelta(t, 1e18, float64(price.Int64()), 1e6)
	out := func(c Curve) int64 {
		_, up, err := c.Invariant(v)
		require.NoError(t, err)
		y, err := c.Reserve(up, [2]*big.Int{i(1_050_000_000), i(0)}, 1)
		require.NoError(t, err)
		return 1_000_000_000 - y.Int64()
	}
	require.Greater(t, out(c), out(ConstantProduct()), "a trade near the center gets a better price")
	require.EqualValues(t, 47_619_047, out(ConstantProduct()))
	require.EqualValues(t, 3, c.Fee(i(1_000), v, 26, 100, 1).Int64())
	far := c.Fee(i(1_000_000), [2]*big.Int{i(1_000), i(1_000_000_000)}, 26, 100, 1).Int64()
	require.InDelta(t, 10_000, far, 1)
	_, _, err = c.Invariant([2]*big.Int{i(0), i(5)})
	require.ErrorIs(t, err, ErrEmpty)
}

// fine multiplies reserves by a power of ten, which makes an invariant that
// much more precise.
func fine(v [2]*big.Int) [2]*big.Int { return [2]*big.Int{mul(v[0], pow10(24)), mul(v[1], pow10(24))} }

// A trade never leaves less than the exact invariant. It pays the exact amount
// when that is a whole number, and else the next one below, except that a
// concentrated curve may leave one unit more.
func TestExactTradesAreExactAndNoneTakesFromThePool(t *testing.T) {
	r := rand.New(rand.NewSource(4))
	exact, spare, concentrated := 0, 0, 0
	for n := range 4_000 {
		c, was := random(r)
		in, out := n%2, 1-n%2
		den := i(1 + r.Int63n(1_000_000))
		num := new(big.Int).Set(den)
		if n%3 == 0 {
			num.Sub(den, i(r.Int63n(den.Int64())))
		}
		now := was
		if num.Cmp(den) == 0 {
			now[in] = add(was[in], i(1+r.Int63n(1_000_000_000)))
		}
		got, err := c.Keep(was, now, out, num, den)
		require.NoError(t, err)
		now[out] = got
		kept, err := c.Keeps(was, now, den, num)
		require.NoError(t, err)
		require.True(t, kept, n)

		if c.Amp.Sign() == 0 {
			// now·den² is at least was·num², and one unit less is not enough.
			target := mul(was[0], was[1], num, num)
			require.True(t, mul(now[0], now[1], den, den).Cmp(target) >= 0, n)
			require.True(t, mul(now[in], sub(got, one), den, den).Cmp(target) < 0, n)
			continue
		}
		concentrated++
		down, up, err := c.Invariant(fine(was))
		require.NoError(t, err)
		enough := Up(mul(up, num), den)
		require.True(t, c.Holds(new(big.Int).Quo(mul(down, num), den), fine(now)), "%d: the trade takes from the pool", n)
		now[out] = sub(got, one)
		if c.Holds(enough, fine(now)) {
			spare++
			now[out] = sub(now[out], one)
			require.False(t, c.Holds(enough, fine(now)), n)
		}
	}
	require.Less(t, spare*100, concentrated, "a unit too much is left only by chance")

	// Trades whose exact result is a whole number, most with an invariant that
	// is not one.
	for range 4_000 {
		a, b, k := 1+r.Int63n(1_000_000), 1+r.Int63n(1_000_000), 2+r.Int63n(1_000)
		was := [2]*big.Int{i(a), i(b * k)}
		if _, up, err := ConstantProduct().Invariant(was); err == nil && ConstantProduct().Holds(up, was) {
			exact++
		}
		got, err := ConstantProduct().Keep(was, [2]*big.Int{i(a * k), nil}, 1, one, one)
		require.NoError(t, err)
		require.Equal(t, i(b), got, "%d of %d for %d times the other reserve", a, b*k, k)
		// A part of the shares takes the square of it out of one reserve, and
		// puts it back for as many shares.
		was = [2]*big.Int{i(a * k * k), i(b)}
		got, err = ConstantProduct().Keep(was, was, 0, one, i(k))
		require.NoError(t, err)
		require.Equal(t, i(a), got)
		shares, err := ConstantProduct().Grow([2]*big.Int{got, was[1]}, was, i(b))
		require.NoError(t, err)
		require.Equal(t, i(b*k), shares)

		// Reserves that change places on a concentrated curve.
		c := pcl(100+r.Int63n(50_000), int64(math.Pow(10, 11+r.Float64()*5)), 1_000_000)
		low := i(1_000_000 + r.Int63n(1_000_000_000))
		high := add(low, i(1+r.Int63n(1_000_000_000)))
		got, err = c.Keep([2]*big.Int{low, high}, [2]*big.Int{high, nil}, 1, one, one)
		require.NoError(t, err)
		require.Equal(t, low, got)
	}
	require.Less(t, exact, 2_000)
}

func TestSharesNeverGainFromNewOnes(t *testing.T) {
	r := rand.New(rand.NewSource(5))
	for n := range 2_000 {
		c, was := random(r)
		now, in, shares := was, n%2, i(1_000+r.Int63n(1_000_000_000_000))
		now[in] = add(was[in], i(1+r.Int63n(1_000_000_000)))
		got, err := c.Grow(was, now, shares)
		require.NoError(t, err)
		kept, err := c.Keeps(was, now, shares, got)
		require.NoError(t, err)
		require.True(t, kept, n)
		if c.Amp.Sign() == 0 {
			kept, err = c.Keeps(was, now, shares, add(got, one))
			require.NoError(t, err)
			require.False(t, kept, n)
		}
	}
}
