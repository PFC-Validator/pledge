package keeper_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/policy/types"
)

func TestTighteningAndLoosening(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*types.Rules)
		loose  bool
	}{
		"same":                     {func(*types.Rules) {}, false},
		"other admin":              {func(r *types.Rules) { r.Admin = agent }, true},
		"other guardian":           {func(r *types.Rules) { r.Guardian = agent }, true},
		"no guardian":              {func(r *types.Rules) { r.Guardian = "" }, true},
		"added recovery member":    {func(r *types.Rules) { r.Recovery = append(r.Recovery, agent) }, true},
		"dropped recovery member":  {func(r *types.Rules) { r.Recovery = r.Recovery[:2] }, true},
		"swapped recovery member":  {func(r *types.Rules) { r.Recovery = []string{rec1, rec2, agent} }, true},
		"reordered recovery":       {func(r *types.Rules) { r.Recovery = []string{rec3, rec1, rec2} }, false},
		"lower threshold":          {func(r *types.Rules) { r.RecoveryThreshold = 1 }, true},
		"higher threshold":         {func(r *types.Rules) { r.RecoveryThreshold = 3 }, true},
		"shorter delay":            {func(r *types.Rules) { r.RelaxationDelayBlocks = 9 }, true},
		"longer delay":             {func(r *types.Rules) { r.RelaxationDelayBlocks = 11 }, true},
		"new grant":                {func(r *types.Rules) { r.Grants = append(r.Grants, grant(stranger, 1)) }, true},
		"grant for another action": {func(r *types.Rules) { r.Grants[0].Actions = []string{expected.ActionWithdraw} }, true},
		"fewer grants":             {func(r *types.Rules) { r.Grants = r.Grants[:1] }, false},
		"no grants":                {func(r *types.Rules) { r.Grants = nil }, true},
		"bounded grant":            {func(r *types.Rules) { r.Grants[0].MaxAmount = sdkmath.NewInt(5) }, false},
		"grant for one asset":      {func(r *types.Rules) { r.Grants[0].Denom = usd }, false},
		"higher capacity":          {func(r *types.Rules) { r.Budgets[0] = budget(10_001, 100) }, true},
		"faster refill":            {func(r *types.Rules) { r.Budgets[0] = budget(9_000, 101) }, true},
		"lower budget":             {func(r *types.Rules) { r.Budgets[0] = budget(1, 0) }, false},
		"no budget":                {func(r *types.Rules) { r.Budgets = nil }, true},
		"budget for another asset": {func(r *types.Rules) { r.Budgets[0].Denom = "uother" }, true},
		"second budget": {func(r *types.Rules) {
			r.Budgets = append(r.Budgets, types.Budget{Denom: "uother", Capacity: sdkmath.OneInt()})
		}, false},
		"requires beneficiaries": {func(r *types.Rules) { r.RequireBeneficiary = true }, false},
		"shorter cooldown":       {func(r *types.Rules) { r.BeneficiaryCooldownBlocks = 9 }, true},
		"longer cooldown":        {func(r *types.Rules) { r.BeneficiaryCooldownBlocks = 11 }, false},
		"extra feed":             {func(r *types.Rules) { r.RequiredFeeds = []string{"acme/ofac"} }, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.feed("acme/ofac", 5)
			f.with(nil)
			next := rules()
			c.change(&next)
			err := f.setRules(owner, next)
			res, qerr := f.qry.Rules(f.ctx, &types.QueryRulesRequest{Scope: vault})
			f.NoError(qerr)
			if c.loose {
				f.ErrorIs(err, pledgeway.ErrUnauthorized)
				f.Equal(uint64(1), res.Rules.Version)
				f.relax(types.Relaxation{Rules: &next})
				return
			}
			f.NoError(err)
			f.Equal(uint64(2), res.Rules.Version)
			f.Equal(f.ctx.BlockHeight(), res.Rules.EffectiveHeight)
			// Undoing a tightening is a loosening.
			if name != "same" && name != "reordered recovery" {
				f.ErrorIs(f.setRules(owner, rules()), pledgeway.ErrUnauthorized)
			}
		})
	}
}

func TestFirstGrantsAndGuardianNeedTheQuorum(t *testing.T) {
	for _, change := range []func(*types.Rules){
		func(r *types.Rules) { r.Grants = nil },
		func(r *types.Rules) { r.Guardian = "" },
	} {
		f := newFixture(t)
		f.with(change)
		f.ErrorIs(f.setRules(owner, rules()), pledgeway.ErrUnauthorized)
		next := rules()
		f.relax(types.Relaxation{Rules: &next})
	}
}

func TestInvalidRules(t *testing.T) {
	for name, change := range map[string]func(*types.Rules){
		"guardian in recovery":     func(r *types.Rules) { r.Guardian = rec1 },
		"no admin":                 func(r *types.Rules) { r.Admin = "" },
		"repeated member":          func(r *types.Rules) { r.Recovery = []string{rec1, rec1} },
		"threshold over members":   func(r *types.Rules) { r.RecoveryThreshold = 4 },
		"no threshold":             func(r *types.Rules) { r.RecoveryThreshold = 0 },
		"no delay":                 func(r *types.Rules) { r.RelaxationDelayBlocks = 0 },
		"huge delay":               func(r *types.Rules) { r.RelaxationDelayBlocks = 1 << 63 },
		"huge cooldown":            func(r *types.Rules) { r.BeneficiaryCooldownBlocks = 1 << 63 },
		"guardian without members": func(r *types.Rules) { r.Recovery, r.RecoveryThreshold, r.RelaxationDelayBlocks = nil, 0, 0 },
		"delay over the limit":     func(r *types.Rules) { r.RelaxationDelayBlocks = 432_001 },
		"delay without members":    func(r *types.Rules) { r.Recovery, r.RecoveryThreshold = nil, 0 },
		"grant for everything":     func(r *types.Rules) { r.Grants[0].Actions = []string{"*"} },
		"grant for nothing":        func(r *types.Rules) { r.Grants[0].Actions = nil },
		"negative grant":           func(r *types.Rules) { r.Grants[0].MaxAmount = sdkmath.NewInt(-1) },
		"empty budget":             func(r *types.Rules) { r.Budgets[0] = budget(0, 1) },
		"negative refill":          func(r *types.Rules) { r.Budgets[0] = budget(1, -1) },
		"two budgets for a denom":  func(r *types.Rules) { r.Budgets = append(r.Budgets, r.Budgets[0]) },
		"unknown feed":             func(r *types.Rules) { r.RequiredFeeds = []string{"acme/none"} },
		"unknown namespace":        func(r *types.Rules) { r.Scope = "other/vault" },
		"long reason":              func(r *types.Rules) { r.Reason = string(make([]byte, 257)) },
		"many grants":              func(r *types.Rules) { r.Grants = make([]types.Grant, 65) },
	} {
		f := newFixture(t)
		r := rules()
		change(&r)
		f.Error(f.setRules(owner, r), name)
	}
	f := newFixture(t)
	f.ErrorIs(f.setRules(stranger, rules()), pledgeway.ErrUnauthorized)
	f.with(func(r *types.Rules) { r.Admin = agent })
	f.ErrorIs(f.setRules(owner, rules()), pledgeway.ErrUnauthorized, "the namespace owner is no longer in charge")
}

func TestGuardianCannotResumeOrRedirect(t *testing.T) {
	for _, alsoAdmin := range []bool{false, true} {
		f := newFixture(t)
		f.with(func(r *types.Rules) {
			if alsoAdmin {
				r.Admin = guardian
			}
		})
		f.NoError(f.pause(guardian, "*"))
		lift := types.Relaxation{LiftPauses: []string{"*"}}
		id, err := f.request(guardian, lift)
		if alsoAdmin {
			f.NoError(err)
		} else {
			f.ErrorIs(err, pledgeway.ErrUnauthorized)
			id, err = f.request(rec1, lift)
			f.NoError(err)
		}
		f.advance(10)
		_, err = f.approve(guardian, id)
		f.ErrorIs(err, pledgeway.ErrUnauthorized)
		f.ErrorIs(f.addBeneficiary(guardian, stranger), pledgeway.ErrUnauthorized)
		r := rules()
		r.Budgets = nil
		f.ErrorIs(f.setRules(guardian, r), pledgeway.ErrUnauthorized)
		f.expect(action(agent, 1, ""), hold, types.ReasonPaused)
	}
}

func TestQuorumAndDelay(t *testing.T) {
	f := newFixture(t)
	f.with(nil)
	f.NoError(f.pause(guardian, "*"))
	f.NoError(f.block(guardian, supplier, dst))
	lift := types.Relaxation{LiftPauses: []string{"*"}, Unblock: []types.BlockedWallet{{Scope: vault, Address: supplier, Direction: dst}}}
	_, err := f.request(stranger, lift)
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	id, err := f.request(owner, lift)
	f.NoError(err)

	for _, who := range []string{owner, stranger} {
		_, err = f.approve(who, id)
		f.ErrorIs(err, pledgeway.ErrUnauthorized)
	}
	for range 2 { // one member counts once
		applied, err := f.approve(rec1, id)
		f.NoError(err)
		f.False(applied)
	}
	f.advance(10)
	applied, err := f.approve(rec1, id)
	f.NoError(err)
	f.False(applied, "the delay alone is not enough")
	f.advance(-1)
	applied, err = f.approve(rec2, id)
	f.NoError(err)
	f.False(applied, "the quorum alone is not enough")
	f.expect(action(agent, 1, ""), deny, types.ReasonPaused, types.ReasonDestinationBlocked)
	f.advance(1)
	applied, err = f.approve(rec1, id)
	f.NoError(err)
	f.True(applied)
	f.expect(action(agent, 1, ""), allow)
	_, err = f.approve(rec1, id)
	f.ErrorIs(err, pledgeway.ErrState)
	f.checkExport()
}

func TestOldQuorumAndDelayGovernTheirOwnRelaxation(t *testing.T) {
	f := newFixture(t)
	f.with(nil)
	next := rules()
	next.RecoveryThreshold, next.RelaxationDelayBlocks, next.Recovery = 1, 1, []string{agent}
	next.Version, next.EffectiveHeight = 77, 7
	id, err := f.request(rec1, types.Relaxation{Rules: &next})
	f.NoError(err)
	f.advance(1)
	_, err = f.approve(agent, id)
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	_, err = f.approve(rec1, id)
	f.NoError(err)
	f.advance(9)
	applied, err := f.approve(rec2, id)
	f.NoError(err)
	f.True(applied)
	r, err := f.qry.Rules(f.ctx, &types.QueryRulesRequest{Scope: vault})
	f.NoError(err)
	f.Equal(uint64(2), r.Rules.Version)
	f.Equal(f.ctx.BlockHeight(), r.Rules.EffectiveHeight)
	f.Equal([]string{agent}, r.Rules.Recovery)
}

func TestLaterRestrictionsOutliveARequest(t *testing.T) {
	ready := func(r types.Relaxation, meanwhile func(*fixture)) (*fixture, error) {
		f := newFixture(t)
		f.with(nil)
		f.NoError(f.pause(guardian, "*"))
		f.NoError(f.block(guardian, supplier, dst))
		id, err := f.request(owner, r)
		f.NoError(err)
		_, err = f.approve(rec1, id)
		f.NoError(err)
		f.advance(10)
		meanwhile(f)
		_, err = f.approve(rec2, id)
		return f, err
	}
	lift := types.Relaxation{LiftPauses: []string{"*"}}
	unblock := types.Relaxation{Unblock: []types.BlockedWallet{{Scope: vault, Address: supplier, Direction: dst}}}
	_, err := ready(lift, func(f *fixture) { f.NoError(f.pause(guardian, "*")) })
	f := newFixture(t)
	f.ErrorIs(err, pledgeway.ErrState)
	_, err = ready(unblock, func(f *fixture) { f.NoError(f.block(guardian, supplier, dst)) })
	f.ErrorIs(err, pledgeway.ErrState)
	_, err = ready(lift, func(f *fixture) {
		r := rules()
		r.Budgets[0] = budget(5, 0)
		f.NoError(f.setRules(owner, r))
	})
	f.ErrorIs(err, pledgeway.ErrState, "the rules moved on")
	// Another change that lifted it first is no obstacle.
	_, err = ready(lift, func(f *fixture) {
		id, err := f.request(rec1, lift)
		f.NoError(err)
		_, err = f.approve(rec1, id)
		f.NoError(err)
		f.advance(10)
		applied, err := f.approve(rec2, id)
		f.NoError(err)
		f.True(applied)
	})
	f.NoError(err)
}

func TestCancelledChange(t *testing.T) {
	for _, who := range []string{owner, guardian, rec3} {
		f := newFixture(t)
		f.with(nil)
		f.NoError(f.pause(guardian, "*"))
		id, err := f.request(owner, types.Relaxation{LiftPauses: []string{"*"}})
		f.NoError(err)
		_, err = f.msg.CancelPendingChange(f.ctx, &types.MsgCancelPendingChange{Signer: stranger, ChangeId: id})
		f.ErrorIs(err, pledgeway.ErrUnauthorized)
		_, err = f.msg.CancelPendingChange(f.ctx, &types.MsgCancelPendingChange{Signer: who, ChangeId: id})
		f.NoError(err)
		f.advance(10)
		_, err = f.approve(rec1, id)
		f.ErrorIs(err, pledgeway.ErrState)
	}
}

func TestRequestsThatMakeNoSense(t *testing.T) {
	f := newFixture(t)
	f.with(nil)
	other := rules()
	other.Scope = "acme"
	inRecovery := rules()
	inRecovery.Guardian = rec1
	for name, r := range map[string]types.Relaxation{
		"empty":                {},
		"not paused":           {LiftPauses: []string{"*"}},
		"not blocked":          {Unblock: []types.BlockedWallet{{Scope: vault, Address: supplier, Direction: dst}}},
		"another scope":        {Rules: &other},
		"guardian in recovery": {Rules: &inRecovery},
	} {
		_, err := f.request(owner, r)
		f.Error(err, name)
	}
	next := rules()
	next.Guardian, next.Recovery, next.RecoveryThreshold, next.RelaxationDelayBlocks = "", nil, 0, 0
	_, err := f.request(owner, types.Relaxation{Rules: &next})
	f.ErrorIs(err, pledgeway.ErrState, "recovery cannot abolish itself")
}

func TestOnlyAdminOrGuardianRestricts(t *testing.T) {
	f := newFixture(t)
	f.ErrorIs(f.pause(owner, "*"), pledgeway.ErrNotFound)
	f.with(func(r *types.Rules) { r.Guardian = "" })
	for _, who := range []string{stranger, rec1, ""} {
		f.ErrorIs(f.pause(who, "*"), pledgeway.ErrUnauthorized)
		f.ErrorIs(f.block(who, supplier, src), pledgeway.ErrUnauthorized)
		f.ErrorIs(f.addBeneficiary(who, supplier), pledgeway.ErrUnauthorized)
		f.ErrorIs(f.removeBeneficiary(who, supplier), pledgeway.ErrUnauthorized)
	}
	f.Error(f.block(owner, supplier, 0))
	f.Error(f.block(owner, "x", src))
}

func TestNamespaces(t *testing.T) {
	f := newFixture(t)
	_, err := f.msg.CreateNamespace(f.ctx, &types.MsgCreateNamespace{Owner: stranger, Name: "acme"})
	f.ErrorIs(err, pledgeway.ErrConflict)
	_, err = f.msg.CreateNamespace(f.ctx, &types.MsgCreateNamespace{Owner: owner, Name: "*"})
	f.Error(err)
	_, err = f.msg.TransferNamespace(f.ctx, &types.MsgTransferNamespace{Owner: stranger, Name: "acme", NewOwner: stranger})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	_, err = f.msg.TransferNamespace(f.ctx, &types.MsgTransferNamespace{Owner: owner, Name: "acme", NewOwner: agent})
	f.NoError(err)
	got, err := f.k.NamespaceOwner(f.ctx, "acme")
	f.NoError(err)
	f.Equal(agent, got.String())
	_, err = f.k.NamespaceOwner(f.ctx, "none")
	f.ErrorIs(err, pledgeway.ErrNotFound)
}
