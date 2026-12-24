package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// restored is a fresh chain that holds the same money and imports f's state.
func (f *fixture) restored() *fixture {
	f.Helper()
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(f, err)
	next := bare(f.T)
	next.ctx = next.ctx.WithBlockHeight(f.ctx.BlockHeight()).WithBlockTime(f.ctx.BlockTime())
	for _, a := range []string{owner, funder, supplier, stranger, escrow.String()} {
		next.bank.add(next.ctx, addr(a), f.bank.GetBalance(f.ctx, addr(a), usd))
	}
	next.ops, next.policy.granted = f.ops, f.policy.granted
	require.NoError(f, next.k.InitGenesis(next.ctx, *g))
	next.sound()
	again, err := next.k.ExportGenesis(next.ctx)
	require.NoError(f, err)
	require.Equal(f, g, again)
	return next
}

// everyState has a reservation in each state and a claim in each state.
func everyState(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.deposit(1_000)
	for _, id := range []string{"acme/consumed", "acme/released", "acme/expired", "acme/replaced", "acme/active"} {
		m := f.reserveMsg(id, 100)
		m.AllowPartial = true
		if id == "acme/expired" {
			m.Expires.Height = 11
		}
		f.ok(f.msg.Reserve(f.ctx, m))
	}
	f.ok(f.k.Consume(f.ctx, f.consumeReq("acme/active", "part", 30)))
	f.ok(f.k.Consume(f.ctx, f.consumeReq("acme/consumed", "whole", 100)))
	f.ok(f.msg.Release(f.ctx, &types.MsgRelease{Owner: owner, Reservation: "acme/released"}))
	f.ok(f.msg.ReplaceReservation(f.ctx, &types.MsgReplaceReservation{
		Owner: owner, Reservation: "acme/replaced", NewId: "acme/replacement", Beneficiary: supplier, Purpose: "p",
		Expires: pledgeway.Deadline{UnixTime: 9_000}, Amount: n(50),
	}))
	f.ok(f.msg.Reserve(f.ctx, f.guaranteeMsg(g1, 100)))
	for _, c := range []string{"open", "paid", "rejected", "withdrawn"} {
		f.claim(g1, c, 10)
	}
	f.ok(f.fill(f.intent(g1, "paid", 10)))
	f.ok(f.msg.CloseClaim(f.ctx, &types.MsgCloseClaim{Signer: owner, Reservation: g1, ClaimId: "rejected"}))
	f.ok(f.msg.CloseClaim(f.ctx, &types.MsgCloseClaim{Signer: supplier, Reservation: g1, ClaimId: "withdrawn"}))
	f.at(11)
	f.ok(f.msg.Expire(f.ctx, &types.MsgExpire{Signer: stranger, Reservation: "acme/expired"}))
	return f
}

func TestGenesisKeepsDispositions(t *testing.T) {
	f := everyState(t).restored()
	f.at(500)
	for _, id := range []string{"acme/consumed", "acme/released", "acme/expired", "acme/replaced"} {
		f.refused(pledgeway.ErrState, func() (any, error) { return f.msg.Release(f.ctx, &types.MsgRelease{Owner: owner, Reservation: id}) })
		f.refused(pledgeway.ErrState, func() (any, error) { return f.msg.Expire(f.ctx, &types.MsgExpire{Signer: stranger, Reservation: id}) })
	}
	paid := f.balance(supplier)
	f.ok(f.k.Consume(f.ctx, f.consumeReq("acme/consumed", "whole", 100)))
	f.ok(f.msg.Deposit(f.ctx, &types.MsgDeposit{Depositor: funder, OperationId: "op-1", Vault: vault, Amount: coin(1_000)}))
	require.Equal(t, paid, f.balance(supplier), "retries survive the import")
	f.refused(pledgeway.ErrState, func() (any, error) { return f.msg.Expire(f.ctx, &types.MsgExpire{Signer: stranger, Reservation: g1}) })
	f.ok(f.fill(f.intent(g1, "open", 10)))
	f.ok(f.msg.Expire(f.ctx, &types.MsgExpire{Signer: stranger, Reservation: g1}))
}

func TestGenesisRefusesInconsistentState(t *testing.T) {
	f := everyState(t)
	export := func() *types.GenesisState {
		g, err := f.k.ExportGenesis(f.ctx)
		require.NoError(t, err)
		return g
	}
	res := func(g *types.GenesisState, id string) *types.Reservation {
		for i := range g.Reservations {
			if g.Reservations[i].Id == id {
				return &g.Reservations[i]
			}
		}
		t.Fatal(id)
		return nil
	}
	claim := func(g *types.GenesisState, id string) *types.Claim {
		for i := range g.Claims {
			if g.Claims[i].ClaimId == id {
				return &g.Claims[i]
			}
		}
		t.Fatal(id)
		return nil
	}
	for name, spoil := range map[string]func(*types.GenesisState){
		"params":                 func(g *types.GenesisState) { g.Params.MaxPageSize = 0 },
		"vault twice":            func(g *types.GenesisState) { g.Vaults = append(g.Vaults, g.Vaults[0]) },
		"hold vault":             func(g *types.GenesisState) { g.Vaults[0].Backend = types.Backend_BACKEND_HOLD },
		"no vault":               func(g *types.GenesisState) { g.Vaults = nil },
		"ledger twice":           func(g *types.GenesisState) { g.Ledgers = append(g.Ledgers, g.Ledgers[0]) },
		"no ledger":              func(g *types.GenesisState) { g.Ledgers = nil },
		"reserved too much":      func(g *types.GenesisState) { g.Ledgers[0].Reserved = g.Ledgers[0].Reserved.AddRaw(1) },
		"credited below":         func(g *types.GenesisState) { g.Ledgers[0].Credited = g.Ledgers[0].Reserved.SubRaw(1) },
		"credited beyond escrow": func(g *types.GenesisState) { g.Ledgers[0].Credited = g.Ledgers[0].Credited.AddRaw(1) },
		"huge credit":            func(g *types.GenesisState) { g.Ledgers[0].Credited = types.MaxAmount.Mul(types.MaxAmount.SubRaw(1)) },
		"reservation twice":      func(g *types.GenesisState) { g.Reservations = append(g.Reservations, g.Reservations[0]) },
		"unknown handler":        func(g *types.GenesisState) { res(g, "acme/active").Handler = "nobody.home" },
		"unknown state":          func(g *types.GenesisState) { res(g, "acme/released").State = 9 },
		"revived": func(g *types.GenesisState) {
			res(g, "acme/released").State = types.ReservationState_RESERVATION_STATE_ACTIVE
		},
		"released after payment": func(g *types.GenesisState) {
			res(g, "acme/consumed").State = types.ReservationState_RESERVATION_STATE_RELEASED
		},
		"consumed unpaid": func(g *types.GenesisState) {
			res(g, "acme/released").State = types.ReservationState_RESERVATION_STATE_CONSUMED
		},
		"active and closed":     func(g *types.GenesisState) { res(g, "acme/active").ClosedHeight = 11 },
		"not replaced":          func(g *types.GenesisState) { res(g, "acme/released").ReplacedBy = "acme/active" },
		"replacement missing":   func(g *types.GenesisState) { res(g, "acme/replaced").ReplacedBy = "acme/none" },
		"replacement differs":   func(g *types.GenesisState) { res(g, "acme/replaced").ReplacedBy = g1 },
		"partly paid":           func(g *types.GenesisState) { res(g, "acme/active").AllowPartial = false },
		"receipt twice":         func(g *types.GenesisState) { g.Receipts = append(g.Receipts, g.Receipts[0]) },
		"receipt lost":          func(g *types.GenesisState) { g.Receipts = g.Receipts[1:] },
		"receipt redirected":    func(g *types.GenesisState) { g.Receipts[0].Recipient = stranger },
		"receipt effect":        func(g *types.GenesisState) { g.Receipts[0].Effect.Id = "x" },
		"claim twice":           func(g *types.GenesisState) { g.Claims = append(g.Claims, g.Claims[0]) },
		"claim uncovered":       func(g *types.GenesisState) { claim(g, "open").Amount = n(91) },
		"claim not a guarantee": func(g *types.GenesisState) { claim(g, "open").Reservation = "acme/active" },
		"claim reopened": func(g *types.GenesisState) {
			c := claim(g, "paid")
			c.State, c.ClosedHeight = types.ClaimState_CLAIM_STATE_OPEN, 0
		},
		"claim paid twice": func(g *types.GenesisState) { claim(g, "rejected").State = types.ClaimState_CLAIM_STATE_PAID },
		"operation twice":  func(g *types.GenesisState) { g.Operations = append(g.Operations, g.Operations[0]) },
		"operation digest": func(g *types.GenesisState) { g.Operations[0].Digest = nil },
	} {
		t.Run(name, func(t *testing.T) {
			g := export()
			spoil(g)
			next := bare(t)
			next.bank.add(next.ctx, escrow, f.bank.GetBalance(f.ctx, escrow, usd))
			before := next.dump()
			require.Error(t, next.k.InitGenesis(next.ctx, *g))
			require.Equal(t, before, next.dump())
		})
	}
	// Lower limits do not strand records made under higher ones.
	g := export()
	g.Params = types.Params{MaxListLength: 1, MaxIdLength: 1, MaxPageSize: 1}
	require.NoError(t, g.Validate())
}
