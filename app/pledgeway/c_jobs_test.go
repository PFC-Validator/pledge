package pledgeway_test

import (
	"fmt"
	"math/rand"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	jobs "github.com/terra-money/core/v2/x/jobs/types"
	risk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

const (
	cLedger = "pay-funder/power"
	cShare  = "pay-funder/share"
)

// cJobs shares 100 among the members of a ledger every ten blocks and pays
// whoever runs it 5.
type cJobs struct {
	cPay
	start int64
}

var cJobsModules = cModules

func (j cJobs) with(c *Chain) cJobs { return cJobs{cPay{c}, j.start} }

func (j cJobs) reserve(name string, amount int64) string {
	j.t.Helper()
	id := "pay-funder/" + name
	j.OK(&collateral.MsgReserve{Signer: j.Actor("funder").String(), Id: id, Vault: j.vault("funder"), Amount: sdk.NewInt64Coin(Denom, amount),
		Beneficiary: authtypes.NewModuleAddress("jobs").String(), Purpose: name, Handler: expected.HandlerJobPay, Expires: pledgeway.Deadline{Height: 100_000}, AllowPartial: true})
	return id
}

func cSharePlan(t testing.TB, amount, claimFor int64) []byte {
	b, err := (&jobs.SharePlan{Ledger: cLedger, Reservation: "pay-funder/pool", Amount: cInt(amount), ClaimFor: claimFor}).Marshal()
	require.NoError(t, err)
	return b
}

func cNewJobs(t *testing.T, edit func(*jobs.Terms)) cJobs {
	j := cJobs{cPay: cNewPay(t)}
	funder := j.Actor("funder").String()
	j.OK(bDepositMsg(j.Chain, "funder", "jobs", j.vault("funder"), 100_000))
	j.reserve("rewards", 1_000)
	j.reserve("pool", 50_000)
	j.start = j.Height() + 5
	j.OK(&jobs.MsgCreateClock{Owner: funder, Id: "pay-funder/clock", Unit: jobs.Unit_UNIT_HEIGHT, Start: j.start, Length: 10, CutoffAfter: 2})
	j.OK(&jobs.MsgCreateLedger{Owner: funder, Id: cLedger, Clock: "pay-funder/clock"})
	terms := jobs.Terms{Clock: "pay-funder/clock", Handler: expected.HandlerShare, Payload: cSharePlan(t, 100, 30), OpenAfter: 3, CloseAfter: 10,
		MissedRule: jobs.MissedRule_MISSED_RULE_FALLBACK, MaxEpochs: 3, MaxWork: 5, MaxGas: 2_000_000, Reward: cInt(5)}
	if edit != nil {
		edit(&terms)
	}
	j.OK(&jobs.MsgCreateJob{Owner: funder, Id: cShare, RewardReservation: "pay-funder/rewards", Terms: terms})
	return j
}

func (j cJobs) weigh(who string, w int64) *jobs.MsgSetWeights {
	return &jobs.MsgSetWeights{Owner: j.Actor("funder").String(), Ledger: cLedger, Weights: []jobs.MemberWeight{{Member: j.Actor(who).String(), Weight: cInt(w)}}}
}

func (j cJobs) run(who string, epoch uint64) *jobs.MsgRunJob {
	return &jobs.MsgRunJob{Keeper: j.Actor(who).String(), Job: cShare, Epoch: epoch}
}

func (j cJobs) claim(who string, epoch uint64) *jobs.MsgClaimShare {
	return &jobs.MsgClaimShare{Member: j.Actor(who).String(), Job: cShare, Epoch: epoch}
}

func (j cJobs) refused(msg sdk.Msg, want error, why ...any) {
	j.t.Helper()
	money, state := bSnap(j.Chain), j.State(cJobsModules...)
	j.Fails(msg, want, why...)
	bUnmoved(j.Chain, money)
	require.Equal(j.t, state, j.State(cJobsModules...), why...)
}

func (j cJobs) restart() {
	j.t.Helper()
	j.cPay.restart()
}

// EP1: weights moved just before the cutoff count and those moved at it do
// not, for both parties, also after a restart. Every share is paid once.
func TestC_SnapshotDecidesEveryShare(t *testing.T) {
	j := cNewJobs(t, nil)
	j.OK(j.weigh("buyer", 3), j.weigh("servicer", 1))
	j.ToHeight(j.start + 1)
	j.OK(j.weigh("buyer", 1), j.weigh("servicer", 3))
	j.refused(j.run("worker", 1), nil, "before the window")
	j.NextBlock(1)
	j.OK(j.weigh("buyer", 0), j.weigh("mallory", 1_000_000))
	j.NextBlock(1)
	before := bSnap(j.Chain)
	j.OK(j.run("worker", 1))
	for _, f := range []struct {
		name    string
		restart bool
	}{{"running", false}, {"restarted", true}} {
		j.Fork(t, f.name, func(t *testing.T, c *Chain) {
			j := j.with(c)
			if f.restart {
				j.restart()
			}
			require.True(t, Must[jobs.MsgRunJobResponse](c, j.run("worker2", 1)).Existing)
			require.True(t, Must[jobs.MsgRunJobResponse](c, j.run("worker", 1)).Existing)
			j.refused(j.claim("mallory", 1), nil)
			for range 2 {
				j.OK(j.claim("buyer", 1), j.claim("servicer", 1))
			}
			bMoved(c, before, map[string]int64{"worker": 5, "buyer": 25, "servicer": 75, bEscrow: -105})
			j.refused(j.run("worker", 2), nil, "an epoch that has not come")
			j.NextBlock(30)
			for range 2 {
				_, _ = j.Tx(j.claim("buyer", 1))
			}
			bMoved(c, before, map[string]int64{"worker": 5, "buyer": 25, "servicer": 75, bEscrow: -105})
		})
	}
}

// EP2: no reward for a missed window, a failed payment, a paused vault or a
// tripped one, and the epoch is not used up by the attempt.
func TestC_NoRewardWithoutTheWork(t *testing.T) {
	j := cNewJobs(t, nil)
	j.OK(j.weigh("buyer", 1))
	j.ToHeight(j.start + 3)
	j.Fork(t, "missed", func(t *testing.T, c *Chain) {
		j := j.with(c)
		j.NextBlock(12)
		before := bSnap(c)
		res := Must[jobs.MsgRunJobResponse](c, j.run("worker", 2))
		require.Equal(t, jobs.ExecutionState_EXECUTION_STATE_MISSED, res.Executions[0].State)
		require.Equal(t, jobs.ExecutionState_EXECUTION_STATE_SUCCEEDED, res.Executions[1].State)
		bMoved(c, before, map[string]int64{"worker": 5, bEscrow: -5})
		j.refused(j.claim("buyer", 1), nil)
		j.OK(j.claim("buyer", 2))
	})
	j.Fork(t, "the keeper cannot be paid", func(t *testing.T, c *Chain) {
		j := j.with(c)
		before := bSnap(c)
		restore := c.FailTransfers(c.Actor("worker"))
		j.refused(j.run("worker", 1), nil)
		restore()
		j.OK(j.run("worker2", 1))
		j.OK(j.run("worker", 1))
		bMoved(c, before, map[string]int64{"worker2": 5, bEscrow: -5})
	})
	j.Fork(t, "paused", func(t *testing.T, c *Chain) {
		j := j.with(c)
		j.OK(bPause(c, "guardian", j.vault("funder"), "collateral.consume"))
		j.refused(j.run("worker", 1), pledgeway.ErrHeld)
	})
	j.Fork(t, "tripped", func(t *testing.T, c *Chain) {
		j := j.with(c)
		j.OK(j.run("worker", 1))
		v := cScope(c, 10_000)
		v.Scope = "vault/" + j.vault("funder")
		cRegister(c, v)
		trip := cTrip(c, risk.State_STATE_RESTRICTED)
		trip.Scope = v.Scope
		j.OK(trip)
		j.refused(j.claim("buyer", 1), pledgeway.ErrHeld)
		j.NextBlock(10)
		j.refused(j.run("worker", 2), pledgeway.ErrHeld)
		j.restart()
		j.refused(j.claim("buyer", 1), pledgeway.ErrHeld)
	})
}

// Money promised to members cannot be taken away under them, and a cancelled
// job pays nothing new.
func TestC_PoolsOutliveTheJob(t *testing.T) {
	j := cNewJobs(t, nil)
	funder := j.Actor("funder").String()
	j.OK(j.weigh("buyer", 1))
	j.ToHeight(j.start + 3)
	j.OK(j.run("worker", 1))
	release := func(name string) *collateral.MsgRelease {
		return &collateral.MsgRelease{Owner: funder, Reservation: "pay-funder/" + name}
	}
	j.refused(release("pool"), nil, "while the job runs")
	j.refused(release("rewards"), nil, "while the job runs")
	j.refused(&jobs.MsgCancelJob{Owner: j.Actor("mallory").String(), Job: cShare}, pledgeway.ErrUnauthorized)
	j.OK(&jobs.MsgCancelJob{Owner: funder, Job: cShare})
	j.refused(release("pool"), nil, "while claims are open")
	j.NextBlock(10)
	j.refused(j.run("worker", 2), nil, "after the cancellation")
	j.restart()
	j.refused(release("pool"), nil, "while claims are open, after a restart")
	before := bSnap(j.Chain)
	j.OK(j.claim("buyer", 1))
	bMoved(j.Chain, before, map[string]int64{"buyer": 100, bEscrow: -100})
	j.OK(release("rewards"))
	j.OK(release("pool"))

	// Another job cannot use a reservation that paid for this one.
	terms := jobs.Terms{Clock: "pay-funder/clock", Handler: expected.HandlerShare, Payload: cSharePlan(t, 100, 30), OpenAfter: 3, CloseAfter: 10,
		MissedRule: jobs.MissedRule_MISSED_RULE_FALLBACK, MaxEpochs: 3, MaxWork: 5, MaxGas: 2_000_000, Reward: cInt(5)}
	j.refused(&jobs.MsgCreateJob{Owner: funder, Id: "pay-funder/again", RewardReservation: "pay-funder/rewards", Terms: terms}, nil)
}

// EP1 to EP3 at random: weights, keepers, claims, repeats and restarts. The
// model keeps every weight ever set and works each share out from the text of
// the design.
func TestC_RandomEpochs(t *testing.T) {
	for i, seed := range cSeeds(31, 32, 33) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			catchUp := i == 1
			j := cNewJobs(t, func(terms *jobs.Terms) {
				if catchUp {
					terms.MissedRule, terms.MaxCatchUp = jobs.MissedRule_MISSED_RULE_CATCH_UP, 2
				}
			})
			cRandomEpochs(t, j, rand.New(rand.NewSource(seed)), catchUp)
		})
	}
}

func cRandomEpochs(t *testing.T, j cJobs, rng *rand.Rand, catchUp bool) {
	type change struct{ at, weight int64 }
	members := []string{"buyer", "servicer", "mallory"}
	keepers := []string{"worker", "worker2"}
	history := map[string][]change{}
	start, delta := map[string]int64{}, map[string]int64{}
	for _, w := range append(members, keepers...) {
		start[w] = j.Balance(j.Actor(w), Denom)
	}
	pools := map[uint64]int64{} // the height at which each ran
	claimed := map[string]bool{}
	next := uint64(1)
	counts := map[string]int{}
	weight := func(who string, before int64) (w int64) {
		for _, c := range history[who] {
			if c.at < before {
				w = c.weight
			}
		}
		return w
	}
	for step := range 500 {
		h := j.Height()
		switch op := rng.Intn(12); {
		case op < 3:
			who, w := members[rng.Intn(3)], rng.Int63n(50)
			j.OK(j.weigh(who, w))
			history[who] = append(history[who], change{h, w})
		case op < 5:
			who := keepers[rng.Intn(2)]
			epoch := next + uint64(rng.Intn(3))
			if rng.Intn(4) == 0 {
				epoch = 1 + uint64(rng.Intn(int(next)))
			}
			res, err := Try[jobs.MsgRunJobResponse](j.Chain, j.run(who, epoch))
			cutoff := func(e uint64) int64 { return j.start + int64(e-1)*10 }
			if epoch < next {
				require.NoError(t, err)
				require.True(t, res.Existing, "step %d", step)
				break
			}
			if h < cutoff(next)+3 {
				require.Error(t, err, "step %d: ran before its window", step)
				break
			}
			require.NoError(t, err, "step %d", step)
			require.NotEmpty(t, res.Executions)
			require.LessOrEqual(t, len(res.Executions), 3)
			for _, e := range res.Executions {
				require.Equal(t, next, e.Epoch, "step %d: epochs in order", step)
				require.GreaterOrEqual(t, h, cutoff(next)+3)
				late := h >= cutoff(next)+10
				if catchUp {
					late = h >= cutoff(next)+10+20
				}
				if late {
					require.Equal(t, jobs.ExecutionState_EXECUTION_STATE_MISSED, e.State, "step %d", step)
					counts["missed"]++
				} else {
					require.Equal(t, jobs.ExecutionState_EXECUTION_STATE_SUCCEEDED, e.State, "step %d", step)
					pools[next] = h
					delta[who] += 5
					counts["ran"]++
				}
				next++
			}
		case op < 9:
			who, epoch := members[rng.Intn(3)], 1+uint64(rng.Intn(int(next)+1))
			if next > 4 {
				epoch = next - uint64(rng.Intn(4))
			}
			res, err := Try[jobs.MsgClaimShareResponse](j.Chain, j.claim(who, epoch))
			key := fmt.Sprint(who, epoch)
			if claimed[key] {
				require.NoError(t, err)
				require.True(t, res.Existing)
				break
			}
			cutoff := j.start + int64(epoch-1)*10 + 2
			var total, share int64
			for _, m := range members {
				total += weight(m, cutoff)
			}
			ran, ok := pools[epoch]
			if ok && total > 0 && h < ran+30 {
				share = 100 * weight(who, cutoff) / total
			}
			if share == 0 {
				require.Error(t, err, "step %d: %s claimed %d", step, who, epoch)
				break
			}
			require.NoError(t, err, "step %d", step)
			require.EqualValues(t, share, res.Claim.Amount.Int64(), "step %d", step)
			claimed[key] = true
			delta[who] += share
			counts["claimed"]++
		case op == 9 && rng.Intn(12) == 0:
			j.restart()
			counts["restarts"]++
		default:
			j.NextBlock(1 + rng.Int63n(4))
			if rng.Intn(15) == 0 {
				j.NextBlock(25)
			}
		}
		for who, s := range start {
			require.Equal(t, s+delta[who], j.Balance(j.Actor(who), Denom), "step %d: %s", step, who)
		}
	}
	require.Zero(t, j.Balance(authtypes.NewModuleAddress("jobs"), Denom))
	t.Log(counts)
	require.NotZero(t, counts["claimed"])
}
