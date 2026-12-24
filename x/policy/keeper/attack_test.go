package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/policy/types"
)

// thief is given everything an attack starts from.
var thief = stranger

func TestNamespaceBuyerCannotTakeAVault(t *testing.T) {
	f := newFixture(t)
	_, err := f.msg.TransferNamespace(f.ctx, &types.MsgTransferNamespace{Owner: owner, Name: "acme", NewOwner: thief})
	f.NoError(err)
	mine := types.Rules{Scope: vault, Admin: thief, Grants: []types.Grant{grant(thief, 0)}}
	f.ErrorIs(f.setRules(thief, mine), pledgeway.ErrUnauthorized)
	f.ErrorIs(f.claim(vault, thief), pledgeway.ErrConflict)

	// Rules for the whole namespace give no authority over the vault either.
	mine.Scope = "acme"
	f.NoError(f.setRules(thief, mine))
	f.False(f.decide(action(thief, 1, "")).Granted)

	// The claim survives an export, and its owner still decides.
	f = f.checkExport()
	mine.Scope = vault
	f.ErrorIs(f.setRules(thief, mine), pledgeway.ErrUnauthorized)
	f.with(nil)
	f.False(f.decide(action(thief, 1, "")).Granted)
}

func TestRulesCannotWaitForAVault(t *testing.T) {
	f := newFixture(t)
	early := types.Rules{Scope: "acme/later", Admin: owner, Grants: []types.Grant{grant(owner, 0)}}
	f.ErrorIs(f.setRules(owner, early), pledgeway.ErrNotFound)
	f.NoError(f.claim("acme/later", agent))
	f.ErrorIs(f.setRules(owner, early), pledgeway.ErrUnauthorized)
	f.NoError(f.setRules(agent, early))
}

func TestClaims(t *testing.T) {
	f := newFixture(t)
	f.ErrorIs(f.claim(vault, owner), pledgeway.ErrConflict, "an object is created once")
	f.ErrorIs(f.claim("none/vault", owner), pledgeway.ErrNotFound)
	for _, scope := range []string{"*", "acme", "acme/a/b", ""} {
		f.Error(f.claim(scope, owner), scope)
	}
	f.Error(f.k.ClaimScope(f.ctx, "acme/x", sdk.AccAddress{}))
}

func TestNobodyCanPauseForEver(t *testing.T) {
	f := newFixture(t)
	noRecovery := func(r *types.Rules) { r.Recovery, r.RecoveryThreshold, r.RelaxationDelayBlocks = nil, 0, 0 }
	r := rules()
	noRecovery(&r)
	f.ErrorContains(f.setRules(owner, r), "a guardian needs recovery members")
	r.Guardian = ""
	f.NoError(f.setRules(owner, r))
	err := f.pause(owner, "*")
	f.ErrorIs(err, pledgeway.ErrState)
	f.ErrorContains(err, "nobody could lift a pause")
	r.Guardian = guardian
	f.ErrorContains(f.setRules(owner, r), "a guardian needs recovery members")
	f.expect(action(agent, 1, ""), allow)

	g, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	g.Pauses = []types.Pause{{Scope: vault, Action: "*", PausedBy: owner}}
	fresh := emptyFixture(t)
	f.Error(fresh.k.InitGenesis(fresh.ctx, *g))
}

// TestStolenAdminCannotMoveRecovery tries to put the end of a pause out of
// reach in small steps, in one step, and through the threshold.
func TestStolenAdminCannotMoveRecovery(t *testing.T) {
	f := newFixture(t)
	f.with(nil)
	f.NoError(f.pause(owner, "*"))
	for _, change := range []func(*types.Rules){
		func(r *types.Rules) { r.RelaxationDelayBlocks = 11 },
		func(r *types.Rules) { r.RelaxationDelayBlocks = 20 },
		func(r *types.Rules) { r.RelaxationDelayBlocks = types.MaxBlocks },
		func(r *types.Rules) { r.RecoveryThreshold = 3 },
	} {
		r := rules()
		change(&r)
		f.ErrorIs(f.setRules(owner, r), pledgeway.ErrUnauthorized)
	}
	id, err := f.request(rec1, types.Relaxation{LiftPauses: []string{"*"}})
	f.NoError(err)
	_, err = f.approve(rec1, id)
	f.NoError(err)
	f.advance(10)
	applied, err := f.approve(rec2, id)
	f.NoError(err)
	f.True(applied)
}

func TestDelayLimit(t *testing.T) {
	f := newFixture(t)
	f.with(nil)
	params := types.DefaultParams()
	params.MaxRelaxationDelayBlocks = 9
	_, err := f.msg.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: gov, Params: params})
	f.NoError(err)
	// Rules from before the limit can still be tightened.
	r := rules()
	r.Budgets[0] = budget(1, 0)
	f.NoError(f.setRules(owner, r))
	f.checkExport()
	r.RelaxationDelayBlocks = 11
	_, err = f.request(owner, types.Relaxation{Rules: &r})
	f.ErrorIs(err, pledgeway.ErrLimit)
	r.RelaxationDelayBlocks = 9
	f.relax(types.Relaxation{Rules: &r})
}

func (f *fixture) cancel(signer string, id uint64) error {
	_, err := f.msg.CancelPendingChange(f.ctx, &types.MsgCancelPendingChange{Signer: signer, ChangeId: id})
	return err
}

// TestQuorumReplacesAStolenAdmin lets a thief with the admin's key do all it
// can, in every block of the delay, to stay in charge.
func TestQuorumReplacesAStolenAdmin(t *testing.T) {
	stolen, honest := owner, agent2
	for name, guarded := range map[string]bool{"with a guardian": true, "without": false} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.with(func(r *types.Rules) {
				if !guarded {
					r.Guardian = ""
				}
			})
			f.NoError(f.pause(stolen, "*"))
			f.NoError(f.block(stolen, supplier, dst))
			next := rules()
			next.Admin = honest
			id, err := f.request(rec1, types.Relaxation{
				Rules: &next, LiftPauses: []string{"*"},
				Unblock: []types.BlockedWallet{{Scope: vault, Address: supplier, Direction: dst}},
			})
			f.NoError(err)

			tight := rules()
			if !guarded {
				tight.Guardian = ""
			}
			var own uint64
			for i := int64(1); i <= 10; i++ {
				f.advance(1)
				tight.Budgets[0] = budget(10_000-i, 100)
				f.NoError(f.setRules(stolen, tight))
				f.ErrorIs(f.cancel(stolen, id), pledgeway.ErrUnauthorized)
				f.NoError(f.pause(stolen, "*"))
				f.NoError(f.block(stolen, supplier, dst))
				if !guarded {
					named := tight
					named.Guardian = stolen
					f.ErrorIs(f.setRules(stolen, named), pledgeway.ErrUnauthorized)
				}
				mine := rules()
				mine.Recovery, mine.RecoveryThreshold = []string{stolen}, 1
				own, err = f.request(stolen, types.Relaxation{Rules: &mine})
				f.NoError(err)
				_, err = f.approve(stolen, own)
				f.ErrorIs(err, pledgeway.ErrUnauthorized)
				if i == 5 {
					_, err = f.approve(rec1, id)
					f.NoError(err)
					f = f.checkExport()
				}
			}
			applied, err := f.approve(rec2, id)
			f.NoError(err)
			f.True(applied)

			r, err := f.qry.Rules(f.ctx, &types.QueryRulesRequest{Scope: vault})
			f.NoError(err)
			f.Equal(honest, r.Rules.Admin)
			f.Equal(uint64(12), r.Rules.Version)
			f.ErrorIs(f.pause(stolen, "*"), pledgeway.ErrUnauthorized)
			f.expect(action(agent, 1, ""), allow)
			_, err = f.approve(rec1, own)
			f.ErrorIs(err, pledgeway.ErrState, "the thief's own request lapsed")
			f.checkExport()
		})
	}
}

func TestGuardianStillStopsRecovery(t *testing.T) {
	lift := types.Relaxation{LiftPauses: []string{"*"}, Unblock: []types.BlockedWallet{{Scope: vault, Address: supplier, Direction: dst}}}
	start := func() (*fixture, uint64) {
		f := newFixture(t)
		f.with(nil)
		f.NoError(f.pause(owner, "*"))
		f.NoError(f.block(owner, supplier, dst))
		id, err := f.request(rec1, lift)
		f.NoError(err)
		_, err = f.approve(rec1, id)
		f.NoError(err)
		f.advance(10)
		return f, id
	}
	f, id := start()
	f.NoError(f.pause(guardian, "*"))
	f.ErrorIs(f.pause(owner, "*"), pledgeway.ErrState, "the admin cannot hide the guardian's pause")
	_, err := f.approve(rec2, id)
	f.ErrorIs(err, pledgeway.ErrState)

	f, id = start()
	f.NoError(f.block(guardian, supplier, dst))
	f.ErrorIs(f.block(owner, supplier, dst), pledgeway.ErrState)
	_, err = f.approve(rec2, id)
	f.ErrorIs(err, pledgeway.ErrState)

	for _, who := range []string{guardian, rec3} {
		f, id = start()
		f.NoError(f.cancel(who, id))
	}
}

// TestQuorumDecisionReplacesOlderRequests keeps a request from undoing what
// the quorum decided after it.
func TestQuorumDecisionReplacesOlderRequests(t *testing.T) {
	f := newFixture(t)
	f.with(nil)
	stale := rules()
	stale.Grants = append(stale.Grants, grant(thief, 0))
	id, err := f.request(rec1, types.Relaxation{Rules: &stale})
	f.NoError(err)
	next := rules()
	next.Recovery = []string{rec2, rec3, agent}
	f.relax(types.Relaxation{Rules: &next})
	_, err = f.approve(rec2, id)
	f.ErrorIs(err, pledgeway.ErrState)
}
