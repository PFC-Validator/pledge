package keeper_test

import (
	"fmt"
	"math/rand"
	"testing"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/jobs/types"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

func epochKey(job string, epoch uint64) collections.Pair[string, uint64] {
	return collections.Join(job, epoch)
}

func TestGenesisRefusesInconsistentState(t *testing.T) {
	f := newFixture(t)
	f.weigh(alice, 1, bob, 3)
	require.NoError(t, f.create("dao/share", f.terms(expected.HandlerShare, nil)))
	require.NoError(t, f.create("dao/vote", f.terms(expected.HandlerVote, func(t *types.Terms) { t.Reward = sdkmath.ZeroInt() })))
	f.at(150)
	f.runs(keeper1, "dao/share", 1)
	f.runs(keeper1, "dao/vote", 1)
	_, err := f.msg.ClaimShare(f.ctx, &types.MsgClaimShare{Member: alice, Job: "dao/share", Epoch: 1})
	require.NoError(t, err)
	for name, change := range map[string]func(*types.GenesisState){
		"params":           func(g *types.GenesisState) { g.Params.MaxGas = 0 },
		"no clock":         func(g *types.GenesisState) { g.Clocks = nil },
		"no ledger":        func(g *types.GenesisState) { g.Ledgers = nil },
		"no jobs":          func(g *types.GenesisState) { g.Jobs = nil },
		"weight twice":     func(g *types.GenesisState) { g.Weights = append(g.Weights, g.Weights[0]) },
		"another weight":   func(g *types.GenesisState) { g.Weights[0].Weight = sdkmath.NewInt(9) },
		"weight after":     func(g *types.GenesisState) { g.Weights[0].Position = 120 },
		"lost execution":   func(g *types.GenesisState) { g.Executions = g.Executions[1:] },
		"next epoch":       func(g *types.GenesisState) { g.Jobs[0].NextEpoch = 1 },
		"no reservation":   func(g *types.GenesisState) { g.Jobs[0].RewardReservation = "" },
		"no bindings":      func(g *types.GenesisState) { g.Bindings = nil },
		"stranger's money": func(g *types.GenesisState) { g.Bindings[0].Job = "dao/vote" },
		"no votes":         func(g *types.GenesisState) { g.Votes = nil },
		"another choice":   func(g *types.GenesisState) { g.Votes[0].Choice = "no" },
		"another total":    func(g *types.GenesisState) { g.Votes[0].Weight = sdkmath.NewInt(5) },
		"no pools":         func(g *types.GenesisState) { g.Pools, g.Claims = nil, nil },
		"lost claim":       func(g *types.GenesisState) { g.Claims = nil },
		"larger claim": func(g *types.GenesisState) {
			g.Claims[0].Amount, g.Pools[0].Claimed = sdkmath.NewInt(300), sdkmath.NewInt(300)
		},
		"unknown handler": func(g *types.GenesisState) { g.Jobs[0].Terms.Handler = "other" },
		"running, resolved": func(g *types.GenesisState) {
			g.Executions[0].State, g.Executions[0].Cursor, g.Executions[0].Reward = running, []byte("x"), nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			g, err := f.k.ExportGenesis(f.ctx)
			require.NoError(t, err)
			change(g)
			require.Error(t, f.k.InitGenesis(f.ctx, *g))
		})
	}
}

// TestRandomSequences mixes weight changes, runs, claims, cancellations,
// failures and restarts over time, and compares the money with the records.
func TestRandomSequences(t *testing.T) {
	outcomes := map[string]int{}
	for seed := int64(1); seed <= 40; seed++ {
		r := rand.New(rand.NewSource(seed))
		f := newFixture(t)
		rule := func(t *types.Terms) {
			t.MaxEpochs = uint32(1 + r.Intn(4))
			if r.Intn(2) == 0 {
				t.MissedRule, t.MaxCatchUp = types.MissedRule_MISSED_RULE_CATCH_UP, uint64(1+r.Intn(3))
			}
		}
		require.NoError(t, f.create("dao/share", f.terms(expected.HandlerShare, rule)))
		require.NoError(t, f.create("dao/vote", f.terms(expected.HandlerVote, func(t *types.Terms) { rule(t); t.Reward = sdkmath.ZeroInt() })))
		people := []string{alice, bob, keeper1, keeper2}
		// What each epoch's snapshot was when it became final.
		final := map[uint64]string{}
		for step := 0; step < 70; step++ {
			f.at(f.ctx.BlockHeight() + int64(r.Intn(30)))
			if r.Intn(25) == 0 {
				f.at(f.ctx.BlockHeight() + 400)
			}
			f.bank.fail = nil
			if r.Intn(6) == 0 {
				f.bank.fail = errBank
			}
			before := f.dump()
			epoch, job := uint64(1+f.ctx.BlockHeight()/100), []string{"dao/share", "dao/vote"}[r.Intn(2)]
			epoch = max(1, epoch-uint64(r.Intn(3)))
			var op string
			var err error
			switch n := r.Intn(40); {
			case n < 8:
				op = "weigh"
				_, err = f.msg.SetWeights(f.ctx, &types.MsgSetWeights{Owner: owner, Ledger: ledger, Weights: members(people[r.Intn(4)], r.Intn(5)-1)})
			case n < 24:
				op = "run"
				_, err = f.run(people[2+r.Intn(2)], job, epoch)
			case n < 36:
				op = "claim"
				_, err = f.msg.ClaimShare(f.ctx, &types.MsgClaimShare{Member: people[r.Intn(4)], Job: "dao/share", Epoch: epoch})
			case n < 39:
				op = "restart"
				f = f.restart()
			default:
				op = "cancel"
				_, err = f.msg.CancelJob(f.ctx, &types.MsgCancelJob{Owner: owner, Job: job})
			}
			if err != nil {
				require.Equal(t, before, f.dump(), "%s: %v", op, err)
				outcomes[op+" failed"]++
			} else {
				outcomes[op+" ok"]++
			}
			f.check(final)
		}
	}
	for _, op := range []string{"weigh ok", "weigh failed", "run ok", "run failed", "claim ok", "claim failed", "restart ok", "cancel ok"} {
		require.NotZero(t, outcomes[op], op)
	}
}

// check compares the balances with the records, and every final snapshot with
// what it was before.
func (f *fixture) check(final map[uint64]string) {
	f.Helper()
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(f, err)
	require.NoError(f, g.Validate())
	paid, claimed := map[string]int64{}, int64(0)
	for _, e := range g.Executions {
		if e.Reward != nil {
			paid[e.Keeper] += 10
		}
	}
	for _, c := range g.Claims {
		paid[c.Member] += c.Amount.Int64()
		claimed += c.Amount.Int64()
	}
	for _, who := range []string{alice, bob, keeper1, keeper2, module} {
		require.Equal(f, paid[who], f.balance(who))
	}
	r, err := f.vaults.GetReservation(f.ctx, pool)
	require.NoError(f, err)
	require.Equal(f, 3_000-claimed, r.Remaining.Int64())
	owed := sdkmath.ZeroInt()
	for _, p := range g.Pools {
		if !p.Closed {
			owed = owed.Add(p.Left())
		}
	}
	require.True(f, owed.LTE(r.Remaining), "the pools owe %s of %s", owed, r.Remaining)
	for epoch := uint64(1); epoch < 40; epoch++ {
		res, err := f.query.Weights(f.ctx, &types.QueryWeightsRequest{Ledger: ledger, Epoch: epoch})
		require.NoError(f, err)
		if !res.Final {
			break
		}
		sum, text := sdkmath.ZeroInt(), ""
		for _, w := range res.Weights {
			sum = sum.Add(w.Weight)
			if w.Weight.IsPositive() {
				text += fmt.Sprintf("%s=%s ", w.Member, w.Weight)
			}
		}
		require.Equal(f, res.Total, sum)
		if old, ok := final[epoch]; ok {
			require.Equal(f, old, text, "the snapshot of epoch %d changed", epoch)
		}
		final[epoch] = text
	}
}
