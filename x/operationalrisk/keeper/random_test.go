package keeper_test

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"

	sdkmath "cosmossdk.io/math"

	"github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type use struct{ height, amount int64 }

// Whatever the order of effects, outcomes, retries, updates and restarts, no
// interval as long as the window ever has more than the capacity, counting
// what is still reserved. Only records go beyond it, and they count for all
// that comes after them.
func TestRandomWindowNeverExceedsCapacity(t *testing.T) {
	for seed := range int64(30) {
		r := rand.New(rand.NewSource(seed))
		f := newFixture(t)
		width := int64(r.Intn(4) + 1)
		window := width * int64(r.Intn(5)+1)
		capacity := int64(1_000)
		version := func() types.ScopeVersion {
			v := vaultVersion()
			v.Budgets[0] = rolling(outflow, usd, capacity, uint64(window), uint64(width))
			return v
		}
		f.register(version())
		var spent []use
		open := map[string]int64{}
		var names []string
		var done []types.Request
		reserved := func() (total int64) {
			for _, n := range names {
				total += open[n]
			}
			return total
		}
		within := func() (total int64) {
			for _, u := range spent {
				if u.height > f.ctx.BlockHeight()-window {
					total += u.amount
				}
			}
			return total
		}
		for i := range 150 {
			name, amount := fmt.Sprintf("op-%d", i), int64(r.Intn(400)+1)
			before := within() + reserved()
			switch r.Intn(10) {
			case 0, 1:
				req := request([]string{pay, draw}[r.Intn(2)], name, amount)
				fail := r.Intn(4) == 0
				err := f.settle(f.app, req, fail)
				if err == nil {
					f.LessOrEqual(before+amount, capacity)
					spent, done = append(spent, use{f.ctx.BlockHeight(), amount}), append(done, req)
				} else if !fail {
					f.ErrorIs(err, pledgeway.ErrHeld)
				}
			case 2:
				if _, _, err := f.app.ReserveRisk(f.ctx, async(name, "leg-"+name, amount)); err == nil {
					f.LessOrEqual(before+amount, capacity)
					open[name], names = amount, append(names, name)
				}
			case 3, 4:
				if len(names) == 0 {
					continue
				}
				j := r.Intn(len(names))
				op := names[j]
				if r.Intn(2) == 0 {
					_, _, err := f.app.CommitRisk(f.ctx, settlement(op, 0))
					f.NoError(err)
					spent = append(spent, use{f.ctx.BlockHeight(), open[op]})
				} else {
					_, _, err := f.app.ReleaseRisk(f.ctx, settlement(op, types.ReleaseCause_RELEASE_CAUSE_FAILED))
					f.NoError(err)
				}
				names = append(names[:j:j], names[j+1:]...)
				delete(open, op)
			case 5:
				if len(done) > 0 {
					f.NoError(f.settle(f.app, done[r.Intn(len(done))], false))
				}
			case 6:
				// Tighter in one way or the other.
				if r.Intn(2) == 0 {
					capacity -= int64(r.Intn(20))
				} else if window+width*2 < 40 {
					// A longer window counts from now on. What had left the
					// shorter one does not come back.
					spent = slices.DeleteFunc(spent, func(u use) bool { return u.height <= f.ctx.BlockHeight()-window })
					width, window = width*2, (window+width*2)/(width*2)*(width*2)
				}
				res := f.update(version())
				f.True(res.Active, res.Loosens)
				// A lower capacity does not undo what was spent under the
				// higher one, so only what it still allows counts from here.
				if over := within() + reserved() - capacity; over > 0 {
					f.True(f.budget().Remaining.IsZero())
					f.advance(int(window + width))
				}
			case 7:
				f.advance(r.Intn(4))
			case 8:
				if r.Intn(5) == 0 {
					f.restart()
				}
			case 9:
				amount *= int64(r.Intn(6) + 1)
				req := request(pay, name, amount)
				_, _, err := f.app.Record(f.ctx, req)
				f.NoError(err)
				spent, done = append(spent, use{f.ctx.BlockHeight(), amount}), append(done, req)
			}
			total := within() + reserved()
			b := f.budget()
			f.Equal(reserved(), b.Reserved.Int64())
			f.GreaterOrEqual(b.Used.Int64(), within(), "seed %d step %d", seed, i)
			f.Equal(sdkmath.MaxInt(b.Budget.Capacity.Sub(b.Used).Sub(b.Reserved), sdkmath.ZeroInt()), b.Remaining)
			if total > capacity {
				// Records, and what a lowered capacity no longer covers.
				f.True(b.Remaining.IsZero())
			}
			f.Equal(uint64(len(names)), f.scope().OpenReservations)
		}
	}
}

// Random trips, signals, requests and approvals never make a scope less
// restrictive except through a finalized recovery.
func TestRandomStateOnlyRelaxesByRecovery(t *testing.T) {
	for seed := range int64(30) {
		r := rand.New(rand.NewSource(seed))
		f := newFixture(t)
		f.register(watched())
		people := []string{owner, nsOwner, guardian, requester, reconciler, rec1, rec2, producer, stranger, gov}
		who := func() string { return people[r.Intn(len(people))] }
		revision, last := uint64(1), normal
		recovered := 0
		for i := range 400 {
			final := false
			target := types.State(r.Intn(5))
			id := f.scope().PendingRecovery
			switch r.Intn(9) {
			case 0:
				_, _ = f.trip(who(), []string{"", gapTrip}[r.Intn(2)], target)
			case 1, 2:
				if r.Intn(3) > 0 {
					revision++
				}
				value := int64(0)
				if r.Intn(6) == 0 {
					value = int64(r.Intn(200))
				}
				_, _ = f.submit(vault, observation(gap, revision, f.now()-int64(r.Intn(100)), value))
			case 3:
				_, _ = f.msg.Reconcile(f.ctx, &types.MsgReconcile{Reconciler: reconciler, Scope: vault, Commitment: []byte("books"), SnapshotHeight: f.ctx.BlockHeight()})
			case 4:
				_, _ = f.tryRequest([]string{requester, who()}[r.Intn(2)], target, "books")
			case 5:
				_, _ = f.msg.ApproveRecovery(f.ctx, &types.MsgApproveRecovery{Signer: []string{rec1, rec2, who()}[r.Intn(3)], RecoveryId: id, TargetState: []types.State{normal, target}[r.Intn(2)], ScopeVersion: f.scope().Version})
			case 6:
				ctx, write := f.ctx.CacheContext()
				if _, err := f.msg.FinalizeRecovery(ctx, &types.MsgFinalizeRecovery{Signer: who(), RecoveryId: id}); err == nil {
					write()
					final = true
					recovered++
				}
			case 7:
				f.advance(r.Intn(8))
			case 8:
				if r.Intn(10) == 0 {
					_, _ = f.msg.CancelRecovery(f.ctx, &types.MsgCancelRecovery{Signer: who(), RecoveryId: id})
				}
				if r.Intn(10) == 0 {
					f.restart()
				}
			}
			effective, own := f.state(vault)
			if final {
				f.Less(own, last)
			} else {
				f.GreaterOrEqual(own, last, "seed %d step %d", seed, i)
			}
			f.GreaterOrEqual(effective, own)
			last = own
		}
		t.Logf("seed %d: %d recoveries, %d incidents", seed, recovered, len(f.incidents()))
	}
}
