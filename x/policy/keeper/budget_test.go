package keeper_test

import (
	"fmt"
	"math"
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/policy/types"
)

func TestTwoDelegatesShareOneBudgetInABlock(t *testing.T) {
	f := newFixture(t)
	f.with(nil)
	d, err := f.k.Authorize(f.ctx, action(agent, 6_000, "op/1"))
	f.NoError(err)
	f.True(d.Granted)
	d, err = f.k.Authorize(f.ctx, action(agent2, 5_000, "op/2"))
	f.ErrorIs(err, pledgeway.ErrHeld)
	f.False(pledgeway.IsTerminal(err))
	f.Equal([]string{types.ReasonBudgetExhausted}, d.Reasons)
	f.expectBucket(4_000, 0)
	f.Equal(1, f.events("BudgetConsumed"))

	f.advance(9)
	f.expect(action(agent2, 5_000, "op/2"), hold, types.ReasonBudgetExhausted)
	f.advance(1)
	_, err = f.k.Authorize(f.ctx, action(agent2, 5_000, "op/2"))
	f.NoError(err)
	f.expectBucket(0, 0)
	f.advance(1_000)
	f.expectBucket(10_000, 0)
}

func TestRetryIsChargedOnce(t *testing.T) {
	f := newFixture(t)
	f.with(nil)
	a := action(agent, 6_000, "op/1")
	_, err := f.k.Authorize(f.ctx, a)
	f.NoError(err)
	a.Signer = agent2 // another executor delivers the retry
	f.expect(a, allow)
	_, err = f.k.Authorize(f.ctx, a)
	f.NoError(err)
	f.expectBucket(4_000, 0)

	other := a
	other.Amount = sdkmath.NewInt(6_001)
	_, err = f.k.Authorize(f.ctx, other)
	f.ErrorIs(err, pledgeway.ErrConflict)
	_, err = f.k.ReserveBudget(f.ctx, a)
	f.ErrorIs(err, pledgeway.ErrState)
	_, err = f.k.Authorize(f.ctx, action(agent, 1, ""))
	f.Error(err)
}

func TestFailedTransferLeavesTheBucket(t *testing.T) {
	f := newFixture(t)
	f.with(nil)
	cached, _ := f.ctx.CacheContext()
	_, err := f.k.Authorize(cached, action(agent, 6_000, "op/1"))
	f.NoError(err)
	f.expectBucket(10_000, 0)
	_, err = f.k.Authorize(f.ctx, action(agent, 6_000, "op/1"))
	f.NoError(err)
	f.expectBucket(4_000, 0)
}

func TestReservationSettlesOnce(t *testing.T) {
	f := newFixture(t)
	f.with(nil)
	for _, op := range []string{"op/1", "op/2"} {
		_, err := f.k.ReserveBudget(f.ctx, action(agent, 4_000, op))
		f.NoError(err)
		_, err = f.k.ReserveBudget(f.ctx, action(agent, 4_000, op))
		f.NoError(err)
	}
	f.expectBucket(2_000, 8_000)
	// Reserved capacity is not refilled on top.
	f.advance(1_000)
	f.expectBucket(2_000, 8_000)
	f.expect(action(agent, 4_000, "op/1"), allow)
	f.expect(action(agent, 4_000, "op/3"), hold, types.ReasonBudgetExhausted)

	f.NoError(f.k.CommitBudget(f.ctx, "op/1"))
	f.NoError(f.k.ReleaseBudget(f.ctx, "op/2"))
	f.expectBucket(6_000, 0)
	for _, op := range []string{"op/1", "op/2"} {
		f.ErrorIs(f.k.CommitBudget(f.ctx, op), pledgeway.ErrState)
		f.ErrorIs(f.k.ReleaseBudget(f.ctx, op), pledgeway.ErrState)
	}
	f.ErrorIs(f.k.ReleaseBudget(f.ctx, "op/9"), pledgeway.ErrNotFound)
	_, err := f.k.ReserveBudget(f.ctx, action(agent, 4_000, "op/2"))
	f.ErrorIs(err, pledgeway.ErrState)
	f.expectBucket(6_000, 0)
}

func TestLoweredBudgetKeepsHolds(t *testing.T) {
	f := newFixture(t)
	f.with(nil)
	_, err := f.k.ReserveBudget(f.ctx, action(agent, 6_000, "op/1"))
	f.NoError(err)
	r := rules()
	r.Budgets = []types.Budget{budget(5_000, 10)}
	f.NoError(f.setRules(owner, r))
	f.expectBucket(0, 6_000)
	f.advance(100)
	f.expectBucket(0, 6_000)
	cached, _ := f.ctx.CacheContext()
	f.NoError(f.k.CommitBudget(cached, "op/1"))
	f.NoError(f.k.ReleaseBudget(f.ctx, "op/1"))
	f.expectBucket(5_000, 0)
}

func TestChangedCapacityRemembersWhatWasSpent(t *testing.T) {
	f := newFixture(t)
	f.with(func(r *types.Rules) { r.Budgets = []types.Budget{budget(10_000, 0)} })
	_, err := f.k.Authorize(f.ctx, action(agent, 6_000, "op/1"))
	f.NoError(err)
	r := rules()
	r.Budgets = []types.Budget{budget(8_000, 0)}
	f.NoError(f.setRules(owner, r))
	f.expectBucket(2_000, 0)
	r.Budgets = []types.Budget{budget(20_000, 0)}
	f.relax(types.Relaxation{Rules: &r})
	f.expectBucket(14_000, 0)
}

func TestDroppedBudgetComesBackWithItsHolds(t *testing.T) {
	f := newFixture(t)
	f.with(nil)
	for _, op := range []string{"op/1", "op/2"} {
		_, err := f.k.ReserveBudget(f.ctx, action(agent, 3_000, op))
		f.NoError(err)
	}
	none := rules()
	none.Budgets = nil
	f.relax(types.Relaxation{Rules: &none})
	f.expect(action(agent, 1_000_000, "op/3"), allow)
	f.NoError(f.k.CommitBudget(f.ctx, "op/1"))
	f.checkExport()
	f.NoError(f.setRules(owner, rules()))
	f.expectBucket(7_000, 3_000)
	f.NoError(f.k.ReleaseBudget(f.ctx, "op/2"))
	f.expectBucket(10_000, 0)
}

func TestEveryScopeIsCharged(t *testing.T) {
	f := newFixture(t)
	f.with(nil)
	chain := types.Rules{Scope: "*", Admin: gov, Budgets: []types.Budget{budget(7_000, 1)}}
	f.ErrorIs(f.setRules(owner, chain), pledgeway.ErrUnauthorized)
	f.NoError(f.setRules(gov, chain))
	_, err := f.k.Authorize(f.ctx, action(agent, 6_000, "op/1"))
	f.NoError(err)
	f.Equal(2, f.events("BudgetConsumed"))
	f.expect(action(agent, 3_000, ""), hold, types.ReasonBudgetExhausted)
	_, err = f.k.Authorize(f.ctx, action(agent, 3_000, "op/2"))
	f.ErrorIs(err, pledgeway.ErrHeld)
	f.expectBucket(4_000, 0)
}

func TestLargestAmountsDoNotOverflow(t *testing.T) {
	f := newFixture(t)
	most := sdkmath.NewIntFromUint64(1 << 63).MulRaw(2).Mul(sdkmath.NewIntFromUint64(1 << 63)).MulRaw(2)
	f.with(func(r *types.Rules) { r.Budgets = []types.Budget{{Denom: usd, Capacity: most, RefillPerBlock: most}} })
	a := action(agent, 1, "op/1")
	a.Amount = most
	_, err := f.k.Authorize(f.ctx, a)
	f.NoError(err)
	f.ctx = f.ctx.WithBlockHeight(math.MaxInt64)
	a.Operation = "op/2"
	_, err = f.k.Authorize(f.ctx, a)
	f.NoError(err)
	a.Amount, a.Operation = most.AddRaw(1), "op/3"
	_, err = f.k.Authorize(f.ctx, a)
	f.Error(err)
}

// TestBudgetBoundsEveryWindow drives random work and checks that nothing ever
// spends more than the capacity and the refill of the blocks between.
func TestBudgetBoundsEveryWindow(t *testing.T) {
	for seed := int64(0); seed < 20; seed++ {
		r := rand.New(rand.NewSource(seed))
		f := newFixture(t)
		f.with(nil)
		type spend struct{ height, amount int64 }
		var spent []spend
		pending := map[string]int64{}
		var order []string
		for i := 0; i < 200; i++ {
			f.advance(int64(r.Intn(4)))
			op, amount := fmt.Sprintf("op/%d", i), int64(r.Intn(6_000)+1)
			switch r.Intn(4) {
			case 0:
				if _, err := f.k.Authorize(f.ctx, action(agent, amount, op)); err == nil {
					spent = append(spent, spend{f.ctx.BlockHeight(), amount})
				}
			case 1:
				if _, err := f.k.ReserveBudget(f.ctx, action(agent, amount, op)); err == nil {
					pending[op], order = amount, append(order, op)
				}
			default:
				if len(order) == 0 {
					continue
				}
				op, order = order[0], order[1:]
				if r.Intn(2) == 0 {
					f.NoError(f.k.ReleaseBudget(f.ctx, op))
				} else {
					f.NoError(f.k.CommitBudget(f.ctx, op))
					spent = append(spent, spend{f.ctx.BlockHeight(), pending[op]})
				}
				delete(pending, op)
			}
			available, reserved := f.bucket()
			var held int64
			for _, a := range pending {
				held += a
			}
			f.Equal(held, reserved)
			f.True(available >= 0 && available+reserved <= 10_000)
		}
		for i := range spent {
			var total int64
			for _, s := range spent[i:] {
				total += s.amount
				f.LessOrEqual(total, 10_000+100*(s.height-spent[i].height))
			}
		}
		f.checkExport()
	}
}
