package keeper_test

import (
	"fmt"
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/agents/types"
	intentstypes "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// TestRandomSequences mixes submissions, fills, failures, reductions and
// revocations of two mandates on one budget. The context is never discarded,
// so an error that left a write behind would show.
func TestRandomSequences(t *testing.T) {
	outcomes := map[string]int{}
	for seed := int64(1); seed <= 60; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { randomSequence(t, rand.New(rand.NewSource(seed)), outcomes) })
	}
	// The run is worthless if some operation never got through or never failed.
	for _, op := range []string{"submit", "fill", "cancel", "reduce", "revoke"} {
		require.NotZero(t, outcomes[op+" ok"], op)
		require.NotZero(t, outcomes[op+" failed"], op)
	}
}

func randomSequence(t *testing.T, r *rand.Rand, outcomes map[string]int) {
	f := newFixture(t)
	f.vaultRules(nil)
	// What each mandate may ever pay, and what has been paid through it.
	mandates := []string{f.grant(nil), f.grant(func(t *types.MandateTerms) { t.Scope.Limits[0] = limit(usd, 700, 1_500) })}
	ended := map[string]bool{}
	var docs []intentstypes.IntentDoc
	var ids []string
	owner := map[string]string{}
	paid := map[string]int64{}
	for step := 0; step < 80; step++ {
		f.bank.fail, f.handler.swap = nil, nil
		switch r.Intn(6) {
		case 0:
			f.bank.fail = errBank
		case 1:
			f.handler.swap = func(q *expected.ConsumeRequest) { q.Reservation, q.Beneficiary = "acme/stranger", f.stranger.addr }
		case 2:
			f.handler.swap = func(q *expected.ConsumeRequest) { q.Amount = q.Amount.AddRaw(int64(r.Intn(3) - 1)) }
		}
		before, events := f.state(), len(f.ctx.EventManager().Events())
		m := mandates[r.Intn(2)]
		var op string
		var err error
		switch n := r.Intn(40); {
		case n < 14 || len(ids) == 0:
			op = "submit"
			name := payType
			if r.Intn(2) == 0 {
				name = partType
			}
			d := f.doc(m, name, int64(1+r.Intn(1_200)))
			if len(docs) > 0 && r.Intn(4) == 0 {
				d = docs[r.Intn(len(docs))]
			}
			var id string
			if id, err = f.submit(m, d); err == nil && owner[id] == "" {
				docs, ids, owner[id] = append(docs, d), append(ids, id), m
			}
		case n < 32:
			op = "fill"
			id := ids[r.Intn(len(ids))]
			i, e := f.intents.GetIntent(f.ctx, id)
			require.NoError(t, e)
			q := i.Remaining
			if r.Intn(3) == 0 {
				q = sdkmath.NewInt(int64(1 + r.Intn(400)))
			}
			was := f.paid(f.supplier)
			if q.IsPositive() {
				err = f.fill(id, fmt.Sprintf("f%d", r.Intn(5)), q.Int64())
			}
			moved := f.paid(f.supplier) - was
			require.False(t, moved > 0 && ended[owner[id]], "a revoked mandate paid")
			paid[owner[id]] += moved
		case n < 36:
			op = "cancel"
			_, err = f.msg.CancelDelegated(f.ctx, &types.MsgCancelDelegated{Delegate: f.agent.addr, IntentId: ids[r.Intn(len(ids))]})
		case n < 39:
			op = "reduce"
			err = f.tryReduce(f.revoker, m, func(s *types.Scope) {
				l := &s.Limits[0]
				l.MaxTotal = l.MaxTotal.AddRaw(int64(r.Intn(300) - 250))
				l.MaxPerOperation = sdkmath.MinInt(l.MaxPerOperation, l.MaxTotal)
			})()
		default:
			op = "revoke"
			who := f.revoker
			if r.Intn(2) == 0 {
				who = f.agent
			}
			if err = f.tryRevoke(who, m)(); err == nil {
				ended[m] = true
			}
		}
		if err != nil {
			outcomes[op+" failed"]++
			require.Equal(t, before, f.state(), "%s failed with %v and still wrote", op, err)
			require.Len(t, f.ctx.EventManager().Events(), events)
		} else {
			outcomes[op+" ok"]++
		}
		g, err := f.k.ExportGenesis(f.ctx)
		require.NoError(t, err)
		require.NoError(t, g.Validate())
		for _, m := range mandates {
			require.Equal(t, paid[m], f.used(m)[0])
		}
		require.Zero(t, f.paid(f.stranger))
		require.LessOrEqual(t, paid[mandates[0]], int64(5_000))
		require.LessOrEqual(t, paid[mandates[1]], int64(1_500))
		require.LessOrEqual(t, f.paid(f.supplier), int64(3_000), "the vault's budget")
	}
}
