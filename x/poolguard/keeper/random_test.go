package keeper_test

import (
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"os"
	"strconv"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/markettest"
	"github.com/terra-money/core/v2/x/poolguard/types"
)

// ledger repeats the bookkeeping from balances alone: what each account and
// the pool should have, without the module's own sums.
type ledger struct {
	shares       map[string]int64
	held, losses [2]int64
}

func seeds(short int) int {
	if v, err := strconv.Atoi(os.Getenv("PLEDGE_LONG_RUNS")); err == nil {
		return v
	}
	return short
}

// product compares two states of a constant product, by share and exactly.
func product(a, b types.Pool) int {
	left := new(big.Int).Mul(a.Reserves[0].BigInt(), a.Reserves[1].BigInt())
	right := new(big.Int).Mul(b.Reserves[0].BigInt(), b.Reserves[1].BigInt())
	left.Mul(left, new(big.Int).Exp(b.Shares.BigInt(), big.NewInt(2), nil))
	right.Mul(right, new(big.Int).Exp(a.Shares.BigInt(), big.NewInt(2), nil))
	return left.Cmp(right)
}

// worth is a share's part of a concentrated pool's invariant, found from the
// published formula in floating point.
func worth(t *testing.T, p types.Pool) float64 {
	t.Helper()
	float := func(i sdkmath.Int) float64 { v, _ := new(big.Float).SetInt(i.BigInt()).Float64(); return v }
	c := p.Guard.Curve
	x, y := float(p.Reserves[0])*float(p.Center)/1e18, float(p.Reserves[1])
	amp, gamma := float64(c.Amp)/100, float64(c.Gamma)/1e18
	off := func(d float64) float64 {
		k0 := 4 * x * y / d / d
		k := amp * k0 * gamma * gamma / (gamma + 1 - k0) / (gamma + 1 - k0)
		return k*d*(x+y) + x*y - k*d*d - d*d/4
	}
	low, high := 2*math.Sqrt(x*y), x+y
	for range 200 {
		if d := (low + high) / 2; off(d) > 0 {
			low = d
		} else {
			high = d
		}
	}
	return low / float(p.Shares)
}

func TestPoolRandom(t *testing.T) {
	for seed := range seeds(12) {
		for _, kind := range []types.Curve{constant(), pcl()} {
			t.Run(fmt.Sprintf("%s/%d", kind.Kind, seed), func(t *testing.T) { randomRun(t, kind, rand.New(rand.NewSource(int64(seed)))) })
		}
	}
}

func randomRun(t *testing.T, kind types.Curve, r *rand.Rand) {
	kind.RetainedFeeBps = uint32(r.Intn(3)) * 5_000
	f := setup(t, kind, scopeVersion(400_000))
	who, denoms := []string{owner, alice, bob}, []string{gold, usd}
	m := ledger{shares: map[string]int64{owner: 1_000_000}, held: [2]int64{1_000_000, 1_000_000}}
	totals := map[string]int64{}
	for _, d := range denoms {
		totals[d] = f.bank.Total(f.ctx, d).Int64()
	}
	done := map[string]int{}
	price := int64(1_000)
	for step := range 250 {
		a, side := who[r.Intn(3)], r.Intn(2)
		before := f.state()
		genesis := f.genesis()
		balance := [2]int64{f.of(a, gold), f.of(a, usd)}
		var err error
		var name string
		amount := 1 + r.Int63n(int64(1)<<(4+r.Intn(14)))
		traded := true
		switch r.Intn(12) {
		case 0, 1, 2, 3:
			name = "swap"
			_, err = f.swap(a, denoms[side], amount)
		case 4:
			name = "add one-sided"
			var minted int64
			minted, err = f.addOne(a, denoms[side], amount)
			m.shares[a] += minted
		case 5:
			name = "exit one-sided"
			amount = min(amount, m.shares[a])
			if amount == 0 {
				continue
			}
			if _, err = f.exitOne(a, denoms[side], amount); err == nil {
				m.shares[a] -= amount
			}
		case 6, 7:
			name = "add"
			held := f.shares(a)
			_, err = f.msg.AddLiquidity(f.ctx, &types.MsgAddLiquidity{
				Owner: a, OperationId: f.op(), Pool: pool, GuardVersion: f.version(), MaxAmounts: []sdkmath.Int{n(amount), n(1 + r.Int63n(2*amount))}, MinShares: n(1),
			})
			m.shares[a] += f.shares(a) - held
		case 8:
			name = "exit"
			amount = r.Int63n(m.shares[a]/2 + 2)
			if amount == 0 || amount > m.shares[a] || a == owner && m.shares[a]-amount < 300_000 {
				continue
			}
			if _, err = f.exit(a, amount); err == nil {
				m.shares[a] -= amount
			}
		case 9:
			name = "claim"
			_, err = f.claim(a)
		case 10:
			name, traded = "block", false
			f.advance(1+r.Intn(4), 6)
			price = max(700, min(1_400, price+int64(r.Intn(61))-30))
			f.quote(price)
		case 11:
			name, traded = "loss", false
			if r.Intn(6) == 0 {
				lost := r.Int63n(m.held[side]/50 + 1)
				f.bank.Add(f.ctx, markettest.Addr(before.Custody), denoms[side], n(-lost))
				totals[denoms[side]] -= lost
				if s := m.shares[alice] / 2; s > 0 {
					gone := [2]int64{f.of(alice, gold), f.of(alice, usd)}
					_, err = f.exit(alice, s)
					if err == nil {
						m.shares[alice] -= s
						m.held[0] -= f.of(alice, gold) - gone[0]
						m.held[1] -= f.of(alice, usd) - gone[1]
					} else {
						require.ErrorIs(t, err, pledgeway.ErrInsufficient)
					}
				}
				_, err = f.msg.Reconcile(f.ctx, &types.MsgReconcile{Signer: bob, Pool: pool})
				require.NoError(t, err)
				m.held[side] -= lost
				m.losses[side] += lost
			} else {
				f.restart()
			}
		}
		if err != nil {
			require.Equal(t, genesis, f.genesis(), "%s left something after %v", name, err)
			done["refused "+name]++
			continue
		}
		done[name]++
		after := f.state()
		if traded {
			moved := [2]int64{balance[0] - f.of(a, gold), balance[1] - f.of(a, usd)}
			for i := range moved {
				m.held[i] += moved[i]
			}
			// No operation is worth something to its caller. A concentrated
			// pool may spend that on moving its center, but no more.
			if kind.Kind == types.CurveKind_CURVE_KIND_CONSTANT_PRODUCT {
				require.GreaterOrEqual(t, product(after, before), 0, "%s at step %d", name, step)
			} else if after.Center.Equal(before.Center) {
				require.GreaterOrEqual(t, worth(t, after)+1e-9, worth(t, before), "%s at step %d", name, step)
			} else {
				done["center moved"]++
			}
		}
		var sum int64
		for _, a := range who {
			require.Equal(t, m.shares[a], f.shares(a), "%s of %s", name, a)
			sum += m.shares[a]
		}
		require.Equal(t, sum, after.Shares.Int64())
		for i, d := range denoms {
			require.Equal(t, m.held[i], after.Owed(i).Int64(), "%s at step %d", name, step)
			require.Equal(t, m.held[i], f.of(after.Custody, d))
			require.Equal(t, m.losses[i], after.Losses[i].Int64())
			require.Equal(t, totals[d], f.bank.Total(f.ctx, d).Int64())
			used, _ := f.used([]string{"gold_out", "usd_out"}[i])
			require.LessOrEqual(t, used, int64(400_000))
		}
		require.NoError(t, f.k.CheckInvariant(f.ctx))
	}
	// Everybody can leave, and nothing but rounding stays behind.
	f.advance(1, 6)
	for _, a := range who {
		if _, err := f.claim(a); err != nil {
			require.ErrorIs(t, err, pledgeway.ErrState)
		}
		if m.shares[a] > 0 {
			if _, err := f.exit(a, m.shares[a]); err != nil {
				require.ErrorIs(t, err, pledgeway.ErrInsufficient)
			}
		}
	}
	p := f.state()
	if p.Shares.IsZero() {
		require.True(t, p.Reserves[0].IsZero() && p.Reserves[1].IsZero())
	}
	require.NoError(t, f.k.CheckInvariant(f.ctx))
	t.Log(done, p.Fees)
}
