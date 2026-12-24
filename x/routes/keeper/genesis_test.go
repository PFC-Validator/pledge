package keeper_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/routes/types"
)

// populated has a request in every state, and an incident of each kind.
func populated(t *testing.T) *fixture {
	f := newFixture(t)
	f.risk.covered["route/"+mainID] = true
	f.open(f.terms("acme/a-waiting", mainID, 100, 90, 2))
	f.ready("acme/c-ready", 100, 90, 2)
	f.ready("acme/d-flight", 100, 90, 2)
	f.dispatch("acme/d-flight")
	f.ready("acme/e-done", 100, 90, 2)
	f.ok(nil, f.ack(f.packet(f.dispatch("acme/e-done").Sequence), ackOK))
	f.ok(f.recover("acme/e-done"))
	f.ready("acme/f-refunded", 100, 90, 2)
	f.ok(nil, f.timeout(f.packet(f.dispatch("acme/f-refunded").Sequence)))
	f.open(f.terms("acme/g-recovered", plainID, 40, 40, 0))
	f.ok(nil, f.ack(f.packet(f.dispatch("acme/g-recovered").Sequence), ackError))
	f.ok(f.recover("acme/g-recovered"))
	f.open(f.terms("acme/h-unsent", plainID, 40, 40, 0))
	f.ok(f.recover("acme/h-unsent"))
	f.open(f.terms("acme/i-stranded", plainID, 40, 40, 0))
	f.ibc.refund = addr(stranger)
	f.ok(nil, f.timeout(f.packet(f.dispatch("acme/i-stranded").Sequence)))
	f.ibc.refund = nil
	// The first loss is made good, the second is open.
	f.lose(3)
	f.next()
	f.lose(-3)
	for _, kind := range []types.MovementKind{types.MovementKind_MOVEMENT_KIND_CORRECTION_DEBIT, types.MovementKind_MOVEMENT_KIND_CORRECTION_CREDIT} {
		f.ok(f.msg.Correct(f.ctx, &types.MsgCorrect{Owner: owner, OperationId: kind.String(), Account: pool, Denom: usd, Kind: kind, Amount: n(3), Reference: "tx"}))
	}
	res, err := f.msg.ObserveBalance(f.ctx, &types.MsgObserveBalance{Signer: owner, Account: pool, Denom: usd})
	f.ok(res, err)
	f.ok(f.msg.Resume(f.ctx, &types.MsgResume{Owner: owner, Incident: 1, SampleHeight: res.Sample.Height, Reason: "restored"}))
	f.next()
	f.minted("acme/b-minted", 100, 90, 2)
	mint, message := f.gift(5)
	f.ok(f.book("book", mint, message))
	f.gift(6)
	f.lose(2)
	f.next()
	return f
}

// restarted is a new chain with the state that f exports.
func (f *fixture) restarted() *fixture {
	f.Helper()
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(f, err)
	h := bare(f.T)
	h.nonce, *h.risk = f.nonce, *f.risk
	h.ctx = f.ctx.WithMultiStore(h.ctx.MultiStore())
	for _, name := range []string{"bank", "policy", "ibc"} {
		it := f.ctx.KVStore(f.keys[name]).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			h.ctx.KVStore(h.keys[name]).Set(it.Key(), it.Value())
		}
		require.NoError(f, it.Close())
	}
	require.NoError(f, h.k.InitGenesis(h.ctx, *g))
	return h
}

func TestGenesisRoundTrip(t *testing.T) {
	f := populated(t)
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)

	h := f.restarted()
	require.Equal(t, f.dump(), h.dump())

	// The packet that was in flight ends on the new chain, and only once.
	packet := h.packet(h.get("acme/d-flight").Legs[1].Packet.Sequence)
	h.ok(nil, h.timeout(packet))
	require.Error(t, h.ack(packet, ackOK))

	wrong := bare(t)
	wrong.ctx = wrong.ctx.WithChainID("pledge-other")
	require.ErrorContains(t, wrong.k.InitGenesis(wrong.ctx, *g), "on chain pledge-other")
	lost := bare(t)
	require.ErrorContains(t, lost.k.InitGenesis(lost.ctx, *g), "x/ibc disagrees")
}

func TestGenesisRefusesInconsistentState(t *testing.T) {
	f := populated(t)
	good, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	raw, err := good.Marshal()
	require.NoError(t, err)
	find := func(g *types.GenesisState, id string) (*types.Request, *types.Leg) {
		for i := range g.Requests {
			if g.Requests[i].Terms.Request != id {
				continue
			}
			for j := range g.Legs {
				if g.Legs[j].Request == id && g.Legs[j].Kind == types.LegKind_LEG_KIND_IBC {
					return &g.Requests[i], &g.Legs[j]
				}
			}
		}
		t.Fatal(id)
		return nil, nil
	}
	for name, change := range map[string]func(*types.GenesisState){
		"account address":        func(g *types.GenesisState) { g.Accounts[0].Address = stranger },
		"account twice":          func(g *types.GenesisState) { g.Accounts = append(g.Accounts, g.Accounts[0]) },
		"route without version":  func(g *types.GenesisState) { g.Routes[0].LatestVersion = 2 },
		"route of another owner": func(g *types.GenesisState) { g.Routes[0].Owner = stranger },
		"version trace":          func(g *types.GenesisState) { g.Versions[0].Config.Trace = "uother" },
		"ledger missing":         func(g *types.GenesisState) { g.Ledgers = g.Ledgers[1:] },
		"ledger held":            func(g *types.GenesisState) { g.Ledgers[1].Held = g.Ledgers[1].Held.AddRaw(1) },
		"ledger opening":         func(g *types.GenesisState) { g.Ledgers[1].Opening = n(5) },
		"ledger in flight":       func(g *types.GenesisState) { g.Ledgers[1].InFlight = n(0) },
		"ledger credit":          func(g *types.GenesisState) { g.Ledgers[1].Credited = g.Ledgers[1].Credited.AddRaw(1) },
		"ledger incident":        func(g *types.GenesisState) { g.Ledgers[1].Incident = 0 },
		"movement lost":          func(g *types.GenesisState) { g.Movements = g.Movements[:len(g.Movements)-1] },
		"movement amount":        func(g *types.GenesisState) { g.Movements[0].Amount = n(1) },
		"movement evidence":      func(g *types.GenesisState) { g.Movements[0].Evidence = "bank/x" },
		"sample":                 func(g *types.GenesisState) { g.Samples[0].Expected = n(1) },
		"incident closed":        func(g *types.GenesisState) { g.Incidents[1].State = types.IncidentState_INCIDENT_STATE_RESOLVED },
		"incident explained":     func(g *types.GenesisState) { g.Incidents[1].Explained = n(1) },
		"incident lost":          func(g *types.GenesisState) { g.Incidents = g.Incidents[:1] },
		"terms": func(g *types.GenesisState) {
			r, _ := find(g, "acme/c-ready")
			r.Terms.Beneficiary = remote("remote", "stranger")
		},
		"recovery": func(g *types.GenesisState) { r, _ := find(g, "acme/c-ready"); r.Recovery = stranger },
		"held":     func(g *types.GenesisState) { r, _ := find(g, "acme/c-ready"); r.Held = n(99) },
		"risk scope": func(g *types.GenesisState) {
			r, _ := find(g, "acme/c-ready")
			r.RiskScopes = []string{"route/acme/other"}
		},
		"sent twice": func(g *types.GenesisState) {
			r, l := find(g, "acme/d-flight")
			r.State, l.State, l.Packet = types.RequestState_REQUEST_STATE_READY, types.LegState_LEG_STATE_WAITING, nil
		},
		"refund claimed": func(g *types.GenesisState) {
			r, l := find(g, "acme/d-flight")
			r.State, l.State, l.Holder = types.RequestState_REQUEST_STATE_REFUNDED, types.LegState_LEG_STATE_REFUNDED, types.Holder_HOLDER_INTERMEDIATE
		},
		"packet data":   func(g *types.GenesisState) { _, l := find(g, "acme/d-flight"); l.Packet.DataHash[0]++ },
		"packet shared": func(g *types.GenesisState) { _, l := find(g, "acme/d-flight"); l.Packet.Sequence++ },
		"holder": func(g *types.GenesisState) {
			_, l := find(g, "acme/d-flight")
			l.Holder = types.Holder_HOLDER_INTERMEDIATE
		},
		"leg lost":         func(g *types.GenesisState) { g.Legs = g.Legs[1:] },
		"not simulated":    func(g *types.GenesisState) { g.Legs[0].Simulated = true; g.Legs[0].Adapter = "real" },
		"receipt lost":     func(g *types.GenesisState) { g.Receipts = g.Receipts[1:] },
		"receipt twice":    func(g *types.GenesisState) { g.Receipts = append(g.Receipts, g.Receipts[0]) },
		"receipt amount":   func(g *types.GenesisState) { g.Receipts[0].Amount = n(1) },
		"receipt label":    func(g *types.GenesisState) { g.Receipts[0].Simulated = false },
		"evidence lost":    func(g *types.GenesisState) { g.Evidence = g.Evidence[1:] },
		"evidence twice":   func(g *types.GenesisState) { g.Evidence = append(g.Evidence, g.Evidence[0]) },
		"evidence of none": func(g *types.GenesisState) { g.Evidence[0].Id = "cctp-mint/none" },
		"mint label":       func(g *types.GenesisState) { g.SimulatedMints[0].Simulated = false },
		"mint amount":      func(g *types.GenesisState) { g.SimulatedMints[1].Amount = n(1) },
		"mint not booked": func(g *types.GenesisState) {
			g.Evidence = slices.DeleteFunc(g.Evidence, func(e types.UsedEvidence) bool { return e.Request == types.BookedBy(pool) })
		},
		"booked by hand": func(g *types.GenesisState) {
			for i := range g.Movements {
				if g.Movements[i].Kind == types.MovementKind_MOVEMENT_KIND_CORRECTION_CREDIT {
					g.Movements[i].Kind = types.MovementKind_MOVEMENT_KIND_UNCLAIMED_MINT
				}
			}
		},
		"sample mints": func(g *types.GenesisState) { g.Incidents[1].Opened.Unconfirmed = n(1) },
		"operation":    func(g *types.GenesisState) { g.Operations[0].Digest = nil },
		"nil amount":   func(g *types.GenesisState) { g.Requests[0].Held = types.Request{}.Held },
		"checked":      func(g *types.GenesisState) { g.Checked = &types.LedgerKey{Account: "acme/none"} },
	} {
		t.Run(name, func(t *testing.T) {
			var g types.GenesisState
			require.NoError(t, g.Unmarshal(raw))
			require.NoError(t, g.Validate())
			change(&g)
			if err := g.Validate(); err == nil {
				require.Error(t, g.CheckCommitments("pledge-test"))
			}
		})
	}
}
