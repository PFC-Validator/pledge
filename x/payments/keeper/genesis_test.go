package keeper_test

import (
	"fmt"
	"math/rand"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/payments/internal/chaintest"
	"github.com/terra-money/core/v2/x/payments/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// restart exports the four modules, imports them into an empty chain and
// requires the same state there. It returns the new chain.
func restart(f *chaintest.Chain) *chaintest.Chain {
	f.Helper()
	g := chaintest.Bare(f.T)
	g.Ctx, g.Nonces = g.Ctx.WithBlockHeight(f.Ctx.BlockHeight()).WithBlockTime(f.Ctx.BlockTime()), f.Nonces
	require.NoError(f, f.Bank.Balances.Walk(f.Ctx, nil, func(a string, v sdkmath.Int) (bool, error) { return false, g.Bank.Balances.Set(g.Ctx, a, v) }))
	n, err := f.Bank.Sends.Peek(f.Ctx)
	require.NoError(f, err)
	require.NoError(f, g.Bank.Sends.Set(g.Ctx, n))
	p, err := f.Policy.ExportGenesis(f.Ctx)
	require.NoError(f, err)
	require.NoError(f, g.Policy.InitGenesis(g.Ctx, *p))
	c, err := f.Vaults.ExportGenesis(f.Ctx)
	require.NoError(f, err)
	require.NoError(f, g.Vaults.InitGenesis(g.Ctx, *c))
	i, err := f.Intents.ExportGenesis(f.Ctx)
	require.NoError(f, err)
	require.NoError(f, g.Intents.InitGenesis(g.Ctx, *i))
	s, err := f.Keeper.ExportGenesis(f.Ctx)
	require.NoError(f, err)
	require.NoError(f, g.Keeper.InitGenesis(g.Ctx, *s))
	require.Equal(f, f.Dump(), g.Dump())
	return g
}

// A charge paid before an export stays paid after it, and an open
// authorization goes on.
func TestExportImport(t *testing.T) {
	f := chaintest.New(t)
	_, err := f.Msg.SetOfferKey(f.Ctx, &types.MsgSetOfferKey{Payee: chaintest.Stranger.Addr, PublicKey: chaintest.Stranger.Key.PubKey().Bytes()})
	require.NoError(t, err)
	paid, waiting := f.Authorized(chaintest.Charge("c1")), f.Authorized(chaintest.Charge("c2"))
	first, err := f.Settle(paid)
	require.NoError(t, err)
	_, _, err = f.Intents.Submit(f.Ctx, &intents.MsgSubmitIntent{Submitter: chaintest.Relay.Addr, Doc: waiting.Doc, PublicKey: waiting.PublicKey, Signature: waiting.Signature})
	require.NoError(t, err)

	g := restart(f)
	again, err := g.Settle(paid)
	require.NoError(t, err)
	require.True(t, again.Existing)
	require.Equal(t, first.Payment, again.Payment)
	require.Equal(t, types.PaymentStatus_PAYMENT_STATUS_PENDING, g.Status("c2"))
	_, err = g.Settle(waiting)
	require.NoError(t, err)
	require.EqualValues(t, 20, g.Balance(chaintest.Service.Addr))

	// The same keepers over the same stores are a node that restarted.
	g.Wire()
	again, err = g.Settle(waiting)
	require.NoError(t, err)
	require.True(t, again.Existing)
}

func TestGenesisRefusesInconsistentState(t *testing.T) {
	f := chaintest.New(t)
	_, err := f.Settle(f.Authorized(chaintest.Charge("c1")))
	require.NoError(t, err)
	open := f.Authorized(chaintest.Charge("c2"))
	id, _, err := f.Intents.Submit(f.Ctx, &intents.MsgSubmitIntent{Submitter: chaintest.Relay.Addr, Doc: open.Doc, PublicKey: open.PublicKey, Signature: open.Signature})
	require.NoError(t, err)
	for name, change := range map[string]func(*types.GenesisState){
		"params": func(g *types.GenesisState) { g.Params.MaxPageSize = 0 },
		"paid twice": func(g *types.GenesisState) {
			p := g.Payments[0]
			p.Authorization = pledgeway.HashHex(nil)
			g.Payments = append(g.Payments, p)
		},
		"same intent": func(g *types.GenesisState) {
			p := g.Payments[0]
			p.Charge.Id = "c3"
			g.Payments = append(g.Payments, p)
		},
		"unknown intent": func(g *types.GenesisState) { g.Payments[0].Authorization = pledgeway.HashHex(nil) },
		"other amount":   func(g *types.GenesisState) { g.Payments[0].Charge.Amount = sdkmath.NewInt(9) },
		"other payer":    func(g *types.GenesisState) { g.Payments[0].Payer = chaintest.Stranger.Addr },
		"open intent paid": func(g *types.GenesisState) {
			g.Payments[0].Authorization, g.Payments[0].Charge, g.OpenAuthorizations = id, chaintest.Charge("c2"), nil
		},
		"no effect":     func(g *types.GenesisState) { g.Payments[0].Effect = pledgeway.EffectRef{} },
		"orphan refund": func(g *types.GenesisState) { g.Payments[0].Charge.RefundOf = "c9" },
		"open twice": func(g *types.GenesisState) {
			g.OpenAuthorizations = append(g.OpenAuthorizations, g.OpenAuthorizations[0])
		},
		"other reservation": func(g *types.GenesisState) { g.OpenAuthorizations[0].Reservation = "buyer/other" },
		"bad key": func(g *types.GenesisState) {
			g.OfferKeys = []types.OfferKey{{Payee: chaintest.Service.Addr, PublicKey: []byte("x")}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			g, err := f.Keeper.ExportGenesis(f.Ctx)
			require.NoError(t, err)
			change(g)
			require.Error(t, f.Keeper.InitGenesis(f.Ctx, *g))
		})
	}
}

// TestRandomSequences mixes facilitators, fresh and repeated authorizations,
// altered charges, failing banks, cancellations and restarts, and compares
// the money with what the receipts say.
func TestRandomSequences(t *testing.T) {
	outcomes := map[string]int{}
	for seed := int64(1); seed <= 40; seed++ {
		r := rand.New(rand.NewSource(seed))
		f := chaintest.New(t)
		var signed []*types.MsgSettlePayment
		for step := 0; step < 60; step++ {
			f.Bank.Fail = nil
			if r.Intn(5) == 0 {
				f.Bank.Fail = chaintest.ErrBank
			}
			c := chaintest.Charge(fmt.Sprintf("c%d", r.Intn(8)))
			switch r.Intn(8) {
			case 0:
				c.Amount = sdkmath.NewInt(int64(1 + r.Intn(30)))
			case 1:
				c.Expires.UnixTime = int64(900 + r.Intn(400))
			}
			var op string
			before := f.Dump()
			var err error
			switch n := r.Intn(20); {
			case n < 9 || len(signed) == 0:
				op = "settle"
				m := f.Authorized(c)
				signed = append(signed, m)
				_, err = f.Settle(m)
			case n < 14:
				op = "retry"
				m := *signed[r.Intn(len(signed))]
				m.Submitter = []chaintest.Account{chaintest.Relay, chaintest.Relay2}[r.Intn(2)].Addr
				_, err = f.Settle(&m)
			case n < 16:
				op = "open"
				m := f.Authorized(c)
				signed = append(signed, m)
				_, _, err = f.Intents.Submit(f.Ctx, &intents.MsgSubmitIntent{Submitter: chaintest.Relay.Addr, Doc: m.Doc, PublicKey: m.PublicKey, Signature: m.Signature})
			case n < 18:
				op = "cancel"
				_, id, e := signed[r.Intn(len(signed))].Doc.SigningBytes()
				require.NoError(t, e)
				_, err = f.Intents.Cancel(f.Ctx, chaintest.Payer.Addr, id)
			default:
				op = "restart"
				f = restart(f)
			}
			if err != nil {
				require.Equal(t, before, f.Dump(), "%s: %v", op, err)
				outcomes[op+" failed"]++
			} else {
				outcomes[op+" ok"]++
			}

			g, err := f.Keeper.ExportGenesis(f.Ctx)
			require.NoError(t, err)
			require.NoError(t, g.Validate())
			total := sdkmath.ZeroInt()
			for _, p := range g.Payments {
				total = total.Add(p.Charge.Amount)
			}
			require.Equal(t, total.Int64(), f.Balance(chaintest.Service.Addr))
			res, err := f.Vaults.GetReservation(f.Ctx, chaintest.Budget)
			require.NoError(t, err)
			require.Equal(t, int64(100), res.Remaining.Add(total).Int64())
			require.NotEqual(t, collateral.ReservationState_RESERVATION_STATE_RELEASED, res.State)
			f.Ctx = f.Ctx.WithBlockHeight(f.Ctx.BlockHeight() + 1)
		}
	}
	for _, op := range []string{"settle ok", "settle failed", "retry ok", "retry failed", "open ok", "open failed", "cancel ok", "cancel failed", "restart ok"} {
		require.NotZero(t, outcomes[op], op)
	}
}
