package types

import (
	"math/big"
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

func rat(i sdkmath.Int) *big.Rat { return new(big.Rat).SetInt(i.BigInt()) }

func ratio(a, b int64) *big.Rat { return big.NewRat(a, b) }

func plus(a, b *big.Rat) *big.Rat  { return new(big.Rat).Add(a, b) }
func minus(a, b *big.Rat) *big.Rat { return new(big.Rat).Sub(a, b) }
func times(a, b *big.Rat) *big.Rat { return new(big.Rat).Mul(a, b) }
func over(a, b *big.Rat) *big.Rat  { return new(big.Rat).Quo(a, b) }

// model is the pool in fractions, without any rounding of its own. Only whole
// units move, so it takes the amounts that the pool moved and works out for
// itself what they should have been.
type model struct {
	cash, principal, interest, reserve, recovering, holding, price, writtenOff *big.Rat
	remainder                                                                  *big.Rat
	recoveryEnds, now                                                          int64
}

func (m *model) worth() *big.Rat {
	return plus(plus(m.cash, m.principal), plus(m.interest, times(m.holding, m.price)))
}

// pass lets time go by. It returns the recovery and subsidy that whole units
// allow, and what is left of them.
func (m *model) pass(seconds int64, t Terms, hasShares bool) {
	year := ratio(BasisPoints*SecondsPerYear, 1)
	m.interest = plus(m.interest, over(times(m.principal, ratio(seconds*int64(t.RateBps), 1)), year))
	subsidy := new(big.Rat)
	if hasShares && m.reserve.Sign() > 0 {
		due := plus(m.remainder, over(times(plus(m.cash, m.principal), ratio(seconds*int64(t.SubsidyBps), 1)), year))
		whole := new(big.Rat).SetInt(new(big.Int).Quo(due.Num(), due.Denom()))
		subsidy, m.remainder = whole, minus(due, whole)
		if whole.Cmp(m.reserve) >= 0 {
			subsidy, m.remainder = m.reserve, new(big.Rat)
		}
	}
	released := m.recovering
	if left := m.recoveryEnds - m.now; seconds < left {
		part := times(m.recovering, ratio(seconds, left))
		released = new(big.Rat).SetInt(new(big.Int).Quo(part.Num(), part.Denom()))
	}
	m.reserve, m.recovering = minus(m.reserve, subsidy), minus(m.recovering, released)
	m.cash = plus(m.cash, plus(subsidy, released))
	m.now += seconds
}

// TestLongRunsAgainstFractions runs long random histories and compares every
// step with the same pool in fractions.
func TestLongRunsAgainstFractions(t *testing.T) {
	runs, steps := 60, 5_000
	if testing.Short() {
		runs = 6
	}
	for seed := range runs {
		run(t, rand.New(rand.NewSource(int64(seed))), steps)
	}
}

func run(t *testing.T, r *rand.Rand, steps int) {
	terms := Terms{
		RateBps: uint32(r.Intn(MaxRateBps)), SubsidyBps: uint32(r.Intn(3_000)), MaxUtilizationBps: uint32(1 + r.Intn(BasisPoints)),
		RecoverySeconds: 1 + r.Int63n(100_000), Holdings: []HoldingTerms{{Denom: "b"}}, Denom: "a", MinDeposit: sdkmath.OneInt(),
	}
	p := NewPool("a/b", "", "", terms, 0, 1)
	line := Line{Principal: sdkmath.ZeroInt(), Interest: sdkmath.ZeroInt(), DebtIndex: sdkmath.ZeroInt(), WrittenOff: sdkmath.ZeroInt()}
	price := expected.ReferencePrice{Mantissa: sdkmath.NewInt(1 + r.Int63n(1_000_000)), Scale: uint32(r.Intn(8))}
	unit := func() *big.Rat {
		return over(rat(price.Mantissa), new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(price.Scale)), nil)))
	}
	z := func() *big.Rat { return new(big.Rat) }
	m := &model{z(), z(), z(), z(), z(), z(), unit(), z(), z(), 1, 1}
	owners := make([]sdkmath.Int, 5)
	for i := range owners {
		owners[i] = sdkmath.ZeroInt()
	}
	virtual, one := rat(VirtualShares), ratio(1, 1)
	size := func() sdkmath.Int {
		// Sizes from a unit up to 2^100, so that extremes meet.
		return sdkmath.NewIntFromBigInt(new(big.Int).Rand(r, new(big.Int).Lsh(big.NewInt(1), uint(1+r.Intn(1+r.Intn(100)))))).AddRaw(1)
	}
	perShare := func() *big.Rat { return over(plus(m.worth(), one), plus(rat(p.TotalShares), virtual)) }
	equal := func(want *big.Rat, got sdkmath.Int, what string, step int) {
		if want.Cmp(rat(got)) != 0 {
			t.Fatalf("step %d: %s is %s, not %s", step, what, got, want.FloatString(9))
		}
	}
	for step := range steps {
		before := perShare()
		neverFalls := true
		v, err := p.Value([]expected.ReferencePrice{price})
		require.NoError(t, err)
		if low, high := rat(v.Low), rat(v.High); low.Cmp(m.worth()) > 0 || high.Cmp(m.worth()) < 0 || minus(high, low).Cmp(ratio(3, 1)) > 0 {
			t.Fatalf("step %d: %s to %s does not hold %s", step, v.Low, v.High, m.worth().FloatString(9))
		}
		owner := r.Intn(len(owners))
		switch r.Intn(11) {
		case 0, 1: // deposit
			a := size()
			if v.High.Add(a).GT(MaxAmount) || p.TotalShares.IsPositive() && v.Low.IsZero() {
				continue
			}
			s, err := p.SharesFor(a, v)
			require.NoError(t, err)
			if s.IsZero() || p.TotalShares.Add(s).GT(MaxShares) {
				continue
			}
			ideal := over(rat(a), before)
			if rat(s).Cmp(ideal) > 0 {
				t.Fatalf("step %d: %s shares for %s, which are worth %s", step, s, a, ideal.FloatString(9))
			}
			p.Cash, p.TotalShares, owners[owner] = p.Cash.Add(a), p.TotalShares.Add(s), owners[owner].Add(s)
			m.cash = plus(m.cash, rat(a))
		case 2, 3: // exit, in part when there is little cash
			if !owners[owner].IsPositive() {
				continue
			}
			s := sdkmath.NewIntFromBigInt(new(big.Int).Rand(r, owners[owner].BigInt())).AddRaw(1)
			if r.Intn(4) == 0 {
				s = owners[owner]
			}
			a, err := p.AmountFor(s, v)
			require.NoError(t, err)
			ideal := times(rat(s), before)
			if rat(a).Cmp(ideal) > 0 {
				t.Fatalf("step %d: %s for %s shares, which are worth %s", step, a, s, ideal.FloatString(9))
			}
			if a.GT(p.Cash) {
				a = p.Cash
				if a.IsZero() {
					continue
				}
				paid, err := p.SharesToPay(a, v)
				require.NoError(t, err)
				if rat(paid).Cmp(over(rat(a), before)) < 0 {
					t.Fatalf("step %d: only %s shares were burned for %s", step, paid, a)
				}
				if paid.GTE(s) {
					continue
				}
				s = paid
			}
			p.Cash, p.TotalShares, owners[owner] = p.Cash.Sub(a), p.TotalShares.Sub(s), owners[owner].Sub(s)
			m.cash = minus(m.cash, rat(a))
		case 4: // exit in kind
			if !owners[owner].IsPositive() || p.Principal.IsPositive() {
				continue
			}
			s := owners[owner]
			cash, err := p.PartOf(s, p.Cash)
			require.NoError(t, err)
			held, err := p.PartOf(s, p.Holdings[0].Amount)
			require.NoError(t, err)
			p.Cash, p.Holdings[0].Amount = p.Cash.Sub(cash), p.Holdings[0].Amount.Sub(held)
			p.TotalShares, owners[owner] = p.TotalShares.Sub(s), sdkmath.ZeroInt()
			m.cash, m.holding = minus(m.cash, rat(cash)), minus(m.holding, rat(held))
			// Interest of a loan that was repaid short cannot be left.
			require.True(t, p.Interest.IsZero())
		case 5: // time
			seconds := r.Int63n(1 + r.Int63n(SecondsPerYear))
			p.Accrue(p.AccruedUnixTime + seconds)
			line.Accrue(p)
			m.pass(seconds, terms, p.TotalShares.IsPositive())
			if p.Interest.GT(power(180)) {
				return
			}
		case 6: // draw
			most := p.Borrowable()
			if !most.IsPositive() || line.WrittenOff.IsPositive() {
				continue
			}
			a := sdkmath.MinInt(size(), most)
			p.Draw(&line, a)
			m.cash, m.principal = minus(m.cash, rat(a)), plus(m.principal, rat(a))
		case 7: // repay
			owed := line.Owed()
			equalUp := plus(m.principal, m.interest)
			if gap := minus(rat(owed), equalUp); gap.Sign() < 0 || gap.Cmp(one) >= 0 {
				t.Fatalf("step %d: %s is owed, not %s", step, owed, equalUp.FloatString(9))
			}
			if owed.IsZero() {
				continue
			}
			a := sdkmath.MinInt(size(), owed)
			if r.Intn(3) == 0 {
				a = owed
			}
			p.Repay(&line, a)
			toInterest := minus(rat(owed), m.principal)
			if toInterest.Cmp(rat(a)) > 0 {
				toInterest = rat(a)
			}
			m.principal = minus(m.principal, minus(rat(a), toInterest))
			if m.interest = minus(m.interest, toInterest); m.interest.Sign() < 0 {
				m.interest = z()
			}
			m.cash = plus(m.cash, rat(a))
		case 8: // loss, or a payment towards one
			if line.WrittenOff.IsZero() && line.Principal.IsPositive() {
				owed := line.Owed()
				require.True(t, owed.Equal(p.WriteOff(&line)))
				m.writtenOff, m.principal, m.interest = rat(owed), z(), z()
				neverFalls = false
			} else if line.WrittenOff.IsPositive() {
				a := sdkmath.MinInt(size(), line.WrittenOff)
				total := plus(m.recovering, rat(a))
				left := max(m.recoveryEnds-m.now, 0)
				seconds := over(plus(times(m.recovering, ratio(left, 1)), times(rat(a), ratio(terms.RecoverySeconds, 1))), total)
				p.Recover(&line, a)
				m.recovering, m.writtenOff = total, minus(m.writtenOff, rat(a))
				m.recoveryEnds = p.RecoveredUnixTime
				if gap := minus(ratio(p.RecoveredUnixTime-m.now, 1), seconds); gap.Sign() < 0 || gap.Cmp(one) >= 0 {
					t.Fatalf("step %d: recovery over %d seconds, not %s", step, p.RecoveredUnixTime-m.now, seconds.FloatString(9))
				}
			}
		case 9: // a gift for the reserve
			a := size()
			p.Reserve, m.reserve = p.Reserve.Add(a), plus(m.reserve, rat(a))
		case 10: // a trade at the price, and a new price
			a := sdkmath.MinInt(size(), p.Cash)
			got := over(rat(a), m.price)
			b := sdkmath.NewIntFromBigInt(new(big.Int).Quo(got.Num(), got.Denom()))
			p.Cash, p.Holdings[0].Amount = p.Cash.Sub(a), p.Holdings[0].Amount.Add(b)
			m.cash, m.holding = minus(m.cash, rat(a)), plus(m.holding, rat(b))
			if r.Intn(2) == 0 {
				price.Mantissa = sdkmath.NewInt(1 + r.Int63n(1_000_000))
				m.price = unit()
			}
			neverFalls = false
		}
		if neverFalls && perShare().Cmp(before) < 0 {
			t.Fatalf("step %d: a share fell from %s to %s", step, before.FloatString(30), perShare().FloatString(30))
		}
		equal(m.cash, p.Cash, "cash", step)
		equal(m.principal, p.Principal, "principal", step)
		equal(times(m.interest, rat(interestScale)), p.Interest, "interest", step)
		equal(m.reserve, p.Reserve, "the reserve", step)
		equal(m.recovering, p.Recovering, "the recovery", step)
		equal(m.holding, p.Holdings[0].Amount, "the holding", step)
		equal(m.writtenOff, line.WrittenOff, "the loss", step)
		sum := sdkmath.ZeroInt()
		for _, o := range owners {
			sum = sum.Add(o)
		}
		require.True(t, sum.Equal(p.TotalShares))
	}
}

// TestNoSequenceOfDepositsAndExitsPays lets an attacker interleave with other
// owners as it likes. Without time or a new price, all it can gain is what
// the others lost to rounding, which is under a unit for each of their moves.
func TestNoSequenceOfDepositsAndExitsPays(t *testing.T) {
	for seed := range int64(400) {
		r := rand.New(rand.NewSource(seed))
		p := NewPool("a/b", "", "", Terms{Denom: "a"}, 0, 1)
		spent, shares, moves := [2]sdkmath.Int{sdkmath.ZeroInt(), sdkmath.ZeroInt()}, [2]sdkmath.Int{sdkmath.ZeroInt(), sdkmath.ZeroInt()}, int64(0)
		exit := func(who int, s sdkmath.Int) {
			v, err := p.Value(nil)
			require.NoError(t, err)
			a, err := p.AmountFor(s, v)
			require.NoError(t, err)
			p.Cash, p.TotalShares, shares[who], spent[who] = p.Cash.Sub(a), p.TotalShares.Sub(s), shares[who].Sub(s), spent[who].Sub(a)
			moves += int64(who)
		}
		for range 2_000 {
			who := r.Intn(2)
			if r.Intn(2) == 0 {
				a := sdkmath.NewInt(1 + r.Int63n(1+r.Int63n(1<<uint(1+r.Intn(50)))))
				v, err := p.Value(nil)
				require.NoError(t, err)
				s, err := p.SharesFor(a, v)
				require.NoError(t, err)
				p.Cash, p.TotalShares, shares[who], spent[who] = p.Cash.Add(a), p.TotalShares.Add(s), shares[who].Add(s), spent[who].Add(a)
				moves += int64(who)
			} else if shares[who].IsPositive() {
				exit(who, sdkmath.NewIntFromBigInt(new(big.Int).Rand(r, shares[who].BigInt())).AddRaw(1))
			}
		}
		if shares[0].IsPositive() {
			exit(0, shares[0])
		}
		require.True(t, spent[0].Neg().LTE(sdkmath.NewInt(moves)), "seed %d: the attacker gained %s", seed, spent[0].Neg())
		require.False(t, p.Cash.IsNegative())
	}
}
