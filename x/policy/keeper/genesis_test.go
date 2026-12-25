package keeper_test

import (
	"fmt"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/types/query"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/policy/types"
)

// checkExport exports through JSON, imports into an empty store and expects
// the same state.
func (f *fixture) checkExport() *fixture {
	g, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	raw := f.cdc.MustMarshalJSON(g)
	var in types.GenesisState
	f.cdc.MustUnmarshalJSON(raw, &in)
	again := *f
	fresh := emptyFixture(f.t)
	again.k, again.msg, again.qry = fresh.k, fresh.msg, fresh.qry
	again.ctx = fresh.ctx.WithBlockHeight(f.ctx.BlockHeight())
	f.NoError(again.k.InitGenesis(again.ctx, in))
	out, err := again.k.ExportGenesis(again.ctx)
	f.NoError(err)
	f.Equal(string(raw), string(f.cdc.MustMarshalJSON(out)))
	return &again
}

// busy has every kind of record, some of them pending.
func busy(t *testing.T) *fixture {
	f := newFixture(t)
	f.feed("acme/ofac", 500)
	f.NoError(f.publish("acme/ofac", 1, []types.FeedEntry{{Address: stranger, Verdict: types.Verdict_VERDICT_REVIEW}}))
	f.with(func(r *types.Rules) { r.RequiredFeeds, r.RequireBeneficiary = []string{"acme/ofac"}, true })
	f.NoError(f.addBeneficiary(owner, supplier))
	f.NoError(f.addBeneficiary(owner, agent))
	f.NoError(f.removeBeneficiary(owner, agent))
	f.advance(10)
	_, err := f.k.Authorize(f.ctx, action(agent, 1_000, "op/1"))
	f.NoError(err)
	_, err = f.k.ReserveBudget(f.ctx, action(agent, 2_000, "op/2"))
	f.NoError(err)
	f.NoError(f.pause(guardian, "*"))
	f.NoError(f.block(guardian, stranger, src))
	id, err := f.request(owner, types.Relaxation{LiftPauses: []string{"*"}})
	f.NoError(err)
	_, err = f.approve(rec1, id)
	f.NoError(err)
	return f
}

func TestExportResumesPendingWork(t *testing.T) {
	f := busy(t).checkExport()
	_, err := f.k.Authorize(f.ctx, action(agent, 1_000, "op/1"))
	f.ErrorIs(err, pledgeway.ErrHeld)
	f.advance(10)
	applied, err := f.approve(rec2, 1)
	f.NoError(err)
	f.True(applied)
	before, _ := f.bucket()
	_, err = f.k.Authorize(f.ctx, action(agent, 1_000, "op/1"))
	f.NoError(err)
	f.NoError(f.k.CommitBudget(f.ctx, "op/2"))
	after, reserved := f.bucket()
	f.Equal(before, after)
	f.Zero(reserved)
	f.NoError(f.addBeneficiary(owner, agent))
	b, err := f.qry.Beneficiary(f.ctx, &types.QueryBeneficiaryRequest{Scope: vault, Address: agent})
	f.NoError(err)
	f.Equal(uint64(2), b.Beneficiary.Generation)
}

func TestGenesisRefusesInconsistentState(t *testing.T) {
	for name, change := range map[string]func(*types.GenesisState){
		"no params":            func(g *types.GenesisState) { g.Params = types.Params{} },
		"repeated namespace":   func(g *types.GenesisState) { g.Namespaces = append(g.Namespaces, g.Namespaces[0]) },
		"missing namespace":    func(g *types.GenesisState) { g.Namespaces = nil },
		"missing claim":        func(g *types.GenesisState) { g.ScopeClaims = nil },
		"repeated claim":       func(g *types.GenesisState) { g.ScopeClaims = append(g.ScopeClaims, g.ScopeClaims[0]) },
		"claim of a namespace": func(g *types.GenesisState) { g.ScopeClaims[0].Scope = "acme" },
		"claim without owner":  func(g *types.GenesisState) { g.ScopeClaims[0].Owner = "" },
		"rules out of order":   func(g *types.GenesisState) { g.Rules[0].Version = 2 },
		"guardian in recovery": func(g *types.GenesisState) { g.Rules[0].Guardian = rec1 },
		"missing feed":         func(g *types.GenesisState) { g.Feeds, g.FeedEntries = nil, nil },
		"entry without feed":   func(g *types.GenesisState) { g.FeedEntries[0].Feed = "acme/x" },
		"pause without rules":  func(g *types.GenesisState) { g.Pauses[0].Scope = "acme" },
		"repeated pause":       func(g *types.GenesisState) { g.Pauses = append(g.Pauses, g.Pauses[0]) },
		"block without side":   func(g *types.GenesisState) { g.BlockedWallets[0].Direction = 0 },
		"no generation":        func(g *types.GenesisState) { g.Beneficiaries[0].Generation = 0 },
		"used change id":       func(g *types.GenesisState) { g.NextChangeId = 1 },
		"shortened delay":      func(g *types.GenesisState) { g.Changes[0].EligibleHeight-- },
		"foreign approval":     func(g *types.GenesisState) { g.Changes[0].Approvals = []string{guardian} },
		"applied unapproved":   func(g *types.GenesisState) { g.Changes[0].State = types.ChangeState_CHANGE_STATE_APPLIED },
		"missing budget":       func(g *types.GenesisState) { g.Budgets = nil },
		"repeated budget":      func(g *types.GenesisState) { g.Budgets = append(g.Budgets, g.Budgets[0]) },
		"wrong reserve":        func(g *types.GenesisState) { g.Budgets[0].Reserved = sdkmath.OneInt() },
		"overfull budget":      func(g *types.GenesisState) { g.Budgets[0].Available = sdkmath.NewInt(8_001) },
		"missing hold":         func(g *types.GenesisState) { g.BudgetHolds = g.BudgetHolds[:1] },
		"repeated hold":        func(g *types.GenesisState) { g.BudgetHolds[0] = g.BudgetHolds[1] },
		"hold without digest":  func(g *types.GenesisState) { g.BudgetHolds[0].Digest = nil },
		"hold without state":   func(g *types.GenesisState) { g.BudgetHolds[0].State = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			f := busy(t)
			g, err := f.k.ExportGenesis(f.ctx)
			f.NoError(err)
			change(g)
			fresh := emptyFixture(t)
			f.Error(fresh.k.InitGenesis(fresh.ctx, *g))
		})
	}
}

func TestLoweredParamsStillImport(t *testing.T) {
	f := busy(t)
	low := types.Params{MaxListLength: 1, MaxReasonLength: 1, MaxPageSize: 1, MaxRelaxationDelayBlocks: 1}
	_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: owner, Params: low})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	_, err = f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: types.Params{}})
	f.Error(err)
	_, err = f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: low})
	f.NoError(err)
	f.checkExport()
}

func TestPauseLimitNeverStopsPausingEverything(t *testing.T) {
	f := newFixture(t)
	f.with(nil)
	for i := range 64 {
		f.NoError(f.pause(guardian, fmt.Sprintf("a%d", i)))
	}
	f.ErrorIs(f.pause(guardian, "b"), pledgeway.ErrLimit)
	f.NoError(f.pause(guardian, "a1"))
	f.NoError(f.pause(guardian, "*"))
	r, err := f.qry.Pauses(f.ctx, &types.QueryPausesRequest{Scope: vault})
	f.NoError(err)
	f.Len(r.Pauses, 65)
}

func TestQueries(t *testing.T) {
	f := busy(t)
	for i := range 3 {
		f.NoError(f.block(guardian, addr(fmt.Sprint("w", i)), dst))
	}
	_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: types.Params{MaxListLength: 9, MaxReasonLength: 9, MaxPageSize: 3, MaxRelaxationDelayBlocks: 9}})
	f.NoError(err)
	req := &types.QueryBlockedWalletsRequest{Scope: vault, Pagination: &query.PageRequest{Limit: 100}}
	first, err := f.qry.BlockedWallets(f.ctx, req)
	f.NoError(err)
	f.Len(first.Wallets, 3)
	req.Pagination.Key = first.Pagination.NextKey
	second, err := f.qry.BlockedWallets(f.ctx, req)
	f.NoError(err)
	f.Len(second.Wallets, 1)
	f.Empty(second.Pagination.NextKey)
	none, err := f.qry.BlockedWallets(f.ctx, &types.QueryBlockedWalletsRequest{Scope: "acme"})
	f.NoError(err)
	f.Empty(none.Wallets)
	_, err = f.qry.BlockedWallets(f.ctx, &types.QueryBlockedWalletsRequest{Scope: vault, Pagination: &query.PageRequest{CountTotal: true}})
	f.Error(err)

	d, err := f.qry.Decision(f.ctx, &types.QueryDecisionRequest{Action: action(agent, 1, "")})
	f.NoError(err)
	f.Equal(hold, d.Decision.Outcome)
	f.Equal([]types.RuleRef{{Scope: vault, Version: 1}}, d.Decision.Rules)
	n, err := f.qry.Namespace(f.ctx, &types.QueryNamespaceRequest{Name: "acme"})
	f.NoError(err)
	f.Equal(owner, n.Namespace.Owner)
	c, err := f.qry.PendingChange(f.ctx, &types.QueryPendingChangeRequest{Id: 1})
	f.NoError(err)
	f.Equal([]string{rec1}, c.Change.Approvals)
	fd, err := f.qry.Feed(f.ctx, &types.QueryFeedRequest{Id: "acme/ofac"})
	f.NoError(err)
	f.Equal(uint64(1), fd.Feed.Sequence)
	e, err := f.qry.FeedEntry(f.ctx, &types.QueryFeedEntryRequest{Feed: "acme/ofac", Address: stranger})
	f.NoError(err)
	f.Equal(types.Verdict_VERDICT_REVIEW, e.Entry.Verdict)
	p, err := f.qry.Params(f.ctx, nil)
	f.NoError(err)
	f.Equal(uint32(3), p.Params.MaxPageSize)

	for name, ask := range map[string]func() error{
		"namespace": func() error { _, err := f.qry.Namespace(f.ctx, &types.QueryNamespaceRequest{Name: "x"}); return err },
		"rules":     func() error { _, err := f.qry.Rules(f.ctx, &types.QueryRulesRequest{Scope: "x"}); return err },
		"budget": func() error {
			_, err := f.qry.Budget(f.ctx, &types.QueryBudgetRequest{Scope: vault, Denom: "x"})
			return err
		},
		"beneficiary": func() error {
			_, err := f.qry.Beneficiary(f.ctx, &types.QueryBeneficiaryRequest{Scope: vault, Address: agent})
			return err
		},
		"change": func() error {
			_, err := f.qry.PendingChange(f.ctx, &types.QueryPendingChangeRequest{Id: 9})
			return err
		},
		"feed":       func() error { _, err := f.qry.Feed(f.ctx, &types.QueryFeedRequest{Id: "x"}); return err },
		"feed entry": func() error { _, err := f.qry.FeedEntry(f.ctx, &types.QueryFeedEntryRequest{Feed: "x"}); return err },
	} {
		f.ErrorContains(ask(), "NotFound", name)
	}
}
