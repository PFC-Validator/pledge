package keeper_test

import (
	"math/rand"
	"slices"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/policy/types"
)

func TestNoRulesAllowWithoutGranting(t *testing.T) {
	f := newFixture(t)
	d := f.decide(action(stranger, 1, ""))
	f.Equal(types.Decision{Outcome: allow}, d)
}

func TestGrants(t *testing.T) {
	empty := []types.Grant{}
	list := func(g ...types.Grant) []types.Grant { return g }
	type result struct {
		outcome types.Outcome
		granted bool
	}
	for name, c := range map[string]struct {
		namespace, vault []types.Grant // nil means no rules in that scope
		who              string
		want             result
	}{
		"granted at the vault":               {nil, list(grant(agent, 0)), agent, result{allow, true}},
		"within the bound":                   {nil, list(grant(agent, 1_000)), agent, result{allow, true}},
		"over the bound":                     {nil, list(grant(agent, 999)), agent, result{deny, false}},
		"not listed":                         {nil, list(grant(agent, 0)), stranger, result{deny, false}},
		"admin is not denied nor granted":    {nil, list(grant(agent, 0)), owner, result{allow, false}},
		"rules without grants":               {nil, empty, stranger, result{allow, false}},
		"namespace grant is no authority":    {list(grant(agent, 0)), nil, agent, result{allow, false}},
		"namespace grant, vault without":     {list(grant(agent, 0)), empty, agent, result{allow, false}},
		"granted at both":                    {list(grant(agent, 0)), list(grant(agent, 0)), agent, result{allow, true}},
		"namespace without, stranger":        {list(grant(agent, 0)), empty, stranger, result{allow, false}},
		"namespace denies":                   {list(grant(agent, 0)), nil, stranger, result{deny, false}},
		"vault cannot widen the namespace":   {list(grant(agent, 0)), list(grant(stranger, 0)), stranger, result{allow, false}},
		"vault cannot raise the bound":       {list(grant(agent, 10)), list(grant(agent, 0)), agent, result{allow, false}},
		"namespace admin granted at a vault": {list(grant(agent, 0)), list(grant(owner, 0)), owner, result{allow, true}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			for scope, grants := range map[string][]types.Grant{"acme": c.namespace, vault: c.vault} {
				if grants != nil {
					f.NoError(f.setRules(owner, types.Rules{Scope: scope, Admin: owner, Grants: grants}))
				}
			}
			d := f.decide(action(c.who, 1_000, ""))
			f.Equal(c.want, result{d.Outcome, d.Granted})
			f.Equal(c.want.outcome == deny, slices.Contains(d.Reasons, types.ReasonMissingGrant))
		})
	}
}

func TestGrantIsForOneActionAndAsset(t *testing.T) {
	f := newFixture(t)
	f.with(func(r *types.Rules) { r.Grants[0].Denom = usd })
	a := action(agent, 1, "")
	f.True(f.decide(a).Granted)
	a.Denom = "uother"
	f.expect(a, deny, types.ReasonMissingGrant)
	a = action(agent, 1, "")
	a.Action = expected.ActionWithdraw
	f.expect(a, deny, types.ReasonMissingGrant)
}

func TestRestrictionsApplyFromEveryScope(t *testing.T) {
	for _, scope := range []string{"*", "acme", vault} {
		f := newFixture(t)
		signer := owner
		if scope == "*" {
			signer = gov
		}
		f.NoError(f.setRules(signer, types.Rules{
			Scope: scope, Admin: signer, Recovery: []string{rec1}, RecoveryThreshold: 1, RelaxationDelayBlocks: 1,
		}))
		f.expect(action(agent, 1, ""), allow)
		block := func(wallet string, d types.Direction) {
			_, err := f.msg.BlockWallet(f.ctx, &types.MsgBlockWallet{Signer: signer, Scope: scope, Address: wallet, Direction: d})
			f.NoError(err)
		}
		block(supplier, src) // a frozen wallet can still be paid
		block(agent, dst)
		f.expect(action(agent, 1, ""), allow)
		block(agent2, src)
		delegated := action(agent, 1, "")
		delegated.Signer = agent2
		f.expect(delegated, deny, types.ReasonSourceFrozen)
		delegated.Principal, delegated.Signer = agent2, agent
		f.expect(delegated, deny, types.ReasonSourceFrozen)
		block(supplier, dst)
		f.expect(action(agent, 1, ""), deny, types.ReasonDestinationBlocked)
		_, err := f.msg.Pause(f.ctx, &types.MsgPause{Signer: signer, Scope: scope, Action: expected.ActionConsume})
		f.NoError(err)
		// A denial prevails, and both reasons are given.
		f.expect(action(agent, 1, ""), deny, types.ReasonDestinationBlocked, types.ReasonPaused)
	}
}

func TestPauseNamesOneActionOrAll(t *testing.T) {
	f := newFixture(t)
	f.with(func(r *types.Rules) { r.Grants[0].Actions = append(r.Grants[0].Actions, expected.ActionWithdraw) })
	other := action(agent, 1, "")
	other.Action = expected.ActionWithdraw
	f.NoError(f.pause(guardian, expected.ActionConsume))
	f.Equal(1, f.events("ActionPaused"))
	f.expect(action(agent, 1, ""), hold, types.ReasonPaused)
	f.expect(other, allow)
	f.NoError(f.pause(guardian, "*"))
	f.expect(other, hold, types.ReasonPaused)
	_, err := f.k.Authorize(f.ctx, action(agent, 1, "op/1"))
	f.ErrorIs(err, pledgeway.ErrHeld)
	f.expectBucket(10_000, 0)
}

func TestReplacementBeneficiaryFrozenDuringCooldown(t *testing.T) {
	f := newFixture(t)
	f.with(func(r *types.Rules) { r.RequireBeneficiary = true })
	pay := action(agent, 95, "op/1")
	f.expect(pay, deny, types.ReasonBeneficiaryNotListed)
	f.NoError(f.addBeneficiary(owner, supplier))
	f.expect(pay, hold, types.ReasonBeneficiaryCooldown)
	f.advance(9)
	f.expect(pay, hold, types.ReasonBeneficiaryCooldown)
	f.NoError(f.block(guardian, supplier, dst))
	f.advance(1)
	_, err := f.k.Authorize(f.ctx, pay)
	f.ErrorIs(err, pledgeway.ErrDenied)
	f.False(pledgeway.IsTerminal(err))
	f.expectBucket(10_000, 0)
	f.relax(types.Relaxation{Unblock: []types.BlockedWallet{{Scope: vault, Address: supplier, Direction: dst}}})
	_, err = f.k.Authorize(f.ctx, pay)
	f.NoError(err)
}

func TestReAddedBeneficiaryStartsAgain(t *testing.T) {
	f := newFixture(t)
	f.with(func(r *types.Rules) { r.RequireBeneficiary = true })
	f.NoError(f.addBeneficiary(owner, supplier))
	f.advance(10)
	f.expect(action(agent, 1, ""), allow)
	f.ErrorIs(f.addBeneficiary(owner, supplier), pledgeway.ErrState)
	f.NoError(f.removeBeneficiary(guardian, supplier))
	f.expect(action(agent, 1, ""), deny, types.ReasonBeneficiaryNotListed)
	f.ErrorIs(f.removeBeneficiary(guardian, supplier), pledgeway.ErrNotFound)
	f.NoError(f.addBeneficiary(owner, supplier))
	f.expect(action(agent, 1, ""), hold, types.ReasonBeneficiaryCooldown)
	r, err := f.qry.Beneficiary(f.ctx, &types.QueryBeneficiaryRequest{Scope: vault, Address: supplier})
	f.NoError(err)
	f.Equal(uint64(2), r.Beneficiary.Generation)
	f.Equal(f.ctx.BlockHeight()+10, r.Beneficiary.EligibleHeight)
}

func TestFeeds(t *testing.T) {
	f := newFixture(t)
	f.feed("acme/ofac", 20)
	f.feed("acme/incidents", 50)
	f.with(func(r *types.Rules) { r.RequiredFeeds = []string{"acme/ofac", "acme/incidents"} })
	pay := action(agent, 1, "")
	f.expect(pay, hold, types.ReasonFeedStale)

	listed := func(v types.Verdict) []types.FeedEntry { return []types.FeedEntry{{Address: supplier, Verdict: v}} }
	f.NoError(f.publish("acme/ofac", 1, listed(types.Verdict_VERDICT_BLOCK)))
	f.NoError(f.publish("acme/incidents", 1, listed(types.Verdict_VERDICT_REVIEW)))
	f.expect(pay, deny, types.ReasonFeedBlocked, types.ReasonFeedReview)

	f.NoError(f.publish("acme/ofac", 2, nil, supplier))
	f.expect(pay, hold, types.ReasonFeedReview)
	f.NoError(f.block(guardian, supplier, dst))
	f.NoError(f.publish("acme/incidents", 2, nil, supplier))
	f.expect(pay, deny, types.ReasonDestinationBlocked)

	pay.Recipient = stranger
	f.expect(pay, allow)
	f.advance(19)
	f.expect(pay, allow)
	f.advance(1)
	f.expect(pay, hold, types.ReasonFeedStale)
	f.NoError(f.publish("acme/ofac", 3, nil))
	f.expect(pay, allow)

	// Feeds also cover who pays and who signs, and stale entries still count.
	f.NoError(f.publish("acme/ofac", 4, []types.FeedEntry{{Address: agent, Verdict: types.Verdict_VERDICT_BLOCK}}))
	f.advance(20)
	pay.Principal = agent2
	f.expect(pay, deny, types.ReasonFeedBlocked, types.ReasonFeedStale)
}

func TestFeedUpdates(t *testing.T) {
	f := newFixture(t)
	f.feed("acme/ofac", 20)
	bad := types.Verdict_VERDICT_BLOCK
	f.ErrorIs(f.publish("acme/ofac", 2, nil), pledgeway.ErrState)
	f.ErrorIs(f.publish("acme/none", 1, nil), pledgeway.ErrNotFound)
	f.ErrorIs(f.publish("acme/ofac", 1, nil, supplier), pledgeway.ErrNotFound)
	f.Error(f.publish("acme/ofac", 1, []types.FeedEntry{{Address: supplier}}))
	f.Error(f.publish("acme/ofac", 1, []types.FeedEntry{{Feed: "acme/other", Address: supplier, Verdict: bad}}))
	f.Error(f.publish("acme/ofac", 1, []types.FeedEntry{{Address: supplier, Verdict: bad}}, supplier))
	f.ErrorIs(f.publish("acme/ofac", 1, make([]types.FeedEntry, 65)), pledgeway.ErrLimit)
	_, err := f.msg.PublishFeed(f.ctx, &types.MsgPublishFeed{Publisher: owner, Id: "acme/ofac", Sequence: 1})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	_, err = f.msg.CreateFeed(f.ctx, &types.MsgCreateFeed{Signer: stranger, Id: "acme/x", Publisher: agent, StaleAfterBlocks: 1})
	f.ErrorIs(err, pledgeway.ErrUnauthorized)
	_, err = f.msg.CreateFeed(f.ctx, &types.MsgCreateFeed{Signer: owner, Id: "acme/ofac", Publisher: stranger, StaleAfterBlocks: 1})
	f.ErrorIs(err, pledgeway.ErrConflict)
}

func TestEvaluateRefusesIncompleteActions(t *testing.T) {
	f := newFixture(t)
	for name, change := range map[string]func(*types.Action){
		"scope":     func(a *types.Action) { a.Scope = "a/b/c" },
		"action":    func(a *types.Action) { a.Action = "*" },
		"principal": func(a *types.Action) { a.Principal = "" },
		"signer":    func(a *types.Action) { a.Signer = "" },
		"recipient": func(a *types.Action) { a.Recipient = "" },
		"denom":     func(a *types.Action) { a.Denom = "" },
		"zero":      func(a *types.Action) { a.Amount = sdkmath.ZeroInt() },
		"negative":  func(a *types.Action) { a.Amount = sdkmath.NewInt(-1) },
		"no amount": func(a *types.Action) { a.Amount = sdkmath.Int{} },
		"operation": func(a *types.Action) { a.Operation = "a b" },
	} {
		a := action(agent, 1, "op/1")
		change(&a)
		_, err := f.k.Evaluate(f.ctx, a)
		f.Error(err, name)
	}
}

// TestTighteningNeverAllowsMore compares random rules: when Loosens finds
// nothing, no action that was refused or not granted may now pass.
func TestTighteningNeverAllowsMore(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	pick := func(n int) int64 { return int64(r.Intn(n)) }
	people := []string{agent, agent2, owner}
	random := func() types.Rules {
		x := types.Rules{
			Scope: vault, Admin: owner, RequireBeneficiary: pick(3) == 0, BeneficiaryCooldownBlocks: uint64(pick(2)),
		}
		for i := pick(3); i > 0; i-- {
			g := grant(people[pick(3)], pick(3)*50)
			if pick(2) == 0 {
				g.Denom = usd
			}
			x.Grants = append(x.Grants, g)
		}
		if pick(2) == 0 {
			x.Budgets = []types.Budget{budget(50+pick(2)*50, pick(2))}
		}
		if pick(3) == 0 {
			x.RequiredFeeds = []string{"acme/ofac"}
		}
		return x
	}
	tightened := 0
	for i := 0; i < 4_000; i++ {
		old, next := random(), random()
		if old.Loosens(next) != "" {
			continue
		}
		tightened++
		f := newFixture(t)
		f.feed("acme/ofac", 5)
		if pick(2) == 0 {
			f.NoError(f.setRules(owner, types.Rules{Scope: "acme", Admin: gov, Grants: []types.Grant{grant(agent, 100)}}))
		}
		f.NoError(f.setRules(owner, old))
		// Spends some of the budget when there is one.
		_, _ = f.k.Authorize(f.ctx, action(owner, 30, "op/1"))
		if pick(2) == 0 {
			f.NoError(f.addBeneficiary(owner, supplier))
		}
		ask := func() (out []types.Decision) {
			for _, who := range people {
				for _, amount := range []int64{40, 80} {
					for _, denom := range []string{usd, "uother"} {
						a := action(who, amount, "")
						a.Denom = denom
						out = append(out, f.decide(a))
					}
				}
			}
			return out
		}
		before := ask()
		f.NoError(f.setRules(owner, next))
		for j, after := range ask() {
			f.LessOrEqual(before[j].Outcome, after.Outcome, "%v\n%v", old, next)
			f.False(after.Granted && !before[j].Granted, "%v\n%v", old, next)
		}
	}
	if tightened < 100 {
		t.Fatalf("only %d pairs were tighter", tightened)
	}
}

type oracle map[string]types.Finding

func (o oracle) Lookup(_ sdk.Context, feed, wallet string) (types.Finding, error) {
	if feed != "oracle/list" {
		return types.Finding{}, pledgeway.ErrNotFound
	}
	finding := o[wallet]
	finding.Fresh = true
	return finding, nil
}

func TestAnotherFeedImplementation(t *testing.T) {
	f := newFixture(t)
	f.k.SetWalletFeeds(oracle{supplier: {Verdict: types.Verdict_VERDICT_BLOCK}})
	f.with(func(r *types.Rules) { r.RequiredFeeds = []string{"oracle/list"} })
	f.expect(action(agent, 1, ""), deny, types.ReasonFeedBlocked)
	// Rules that outlive their feed hold everything.
	f.k.SetWalletFeeds(oracleGone{})
	f.expect(action(agent, 1, ""), hold, types.ReasonFeedStale)
}

type oracleGone struct{}

func (oracleGone) Lookup(sdk.Context, string, string) (types.Finding, error) {
	return types.Finding{}, pledgeway.ErrNotFound
}
