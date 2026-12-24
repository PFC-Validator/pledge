package keeper_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/agents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

func (f *fixture) tryGrant(granter account, change func(*types.MandateTerms)) func() error {
	return func() error {
		t := f.terms()
		change(&t)
		_, err := f.msg.GrantMandate(f.ctx, &types.MsgGrantMandate{Granter: granter.addr, Terms: t})
		return err
	}
}

func (f *fixture) tryReduce(by account, id string, change func(*types.Scope)) func() error {
	return func() error {
		m, err := f.k.GetMandate(f.ctx, id)
		require.NoError(f, err)
		// A copy, so that a change does not write through a shared list.
		b, err := m.Scope.Marshal()
		require.NoError(f, err)
		var s types.Scope
		require.NoError(f, s.Unmarshal(b))
		change(&s)
		_, err = f.msg.ReduceMandate(f.ctx, &types.MsgReduceMandate{Signer: by.addr, MandateId: id, Scope: s})
		return err
	}
}

func (f *fixture) tryRevoke(by account, id string) func() error {
	return func() error {
		_, err := f.msg.RevokeMandate(f.ctx, &types.MsgRevokeMandate{Signer: by.addr, MandateId: id, Reason: "INC-1"})
		return err
	}
}

func TestOnlyThePrincipalOrItsAdministratorGrants(t *testing.T) {
	f := newFixture(t)
	same := func(*types.MandateTerms) {}
	for _, who := range []account{f.agent, f.admin, f.revoker, f.stranger} {
		f.refuses(pledgeway.ErrUnauthorized, false, f.tryGrant(who, same))
	}
	set := func(by, admin string) error {
		_, err := f.msg.SetAdministrator(f.ctx, &types.MsgSetAdministrator{Principal: by, Administrator: admin})
		return err
	}
	require.NoError(t, set(f.owner.addr, f.admin.addr))
	require.NoError(t, f.tryGrant(f.admin, same)())
	// An administrator does not get the authority for itself.
	f.refuses(pledgeway.ErrUnauthorized, false, f.tryGrant(f.admin, func(t *types.MandateTerms) { t.Delegate = f.admin.addr }))
	f.refuses(sdkerrors.ErrInvalidRequest, false, func() error { return set(f.owner.addr, f.owner.addr) })

	require.NoError(t, set(f.owner.addr, ""))
	f.refuses(pledgeway.ErrUnauthorized, false, f.tryGrant(f.admin, same))
	_, err := f.query.Administrator(f.ctx, &types.QueryAdministratorRequest{Principal: f.owner.addr})
	require.Error(t, err)
}

func TestGrantRefusesBadTerms(t *testing.T) {
	f := newFixture(t)
	invalid := sdkerrors.ErrInvalidRequest
	for name, c := range map[string]struct {
		change func(*types.MandateTerms)
		want   error
	}{
		"other chain":         {func(t *types.MandateTerms) { t.ChainId = "x" }, pledgeway.ErrNotAllowed},
		"own delegate":        {func(t *types.MandateTerms) { t.Delegate = t.Principal }, invalid},
		"no delegate":         {func(t *types.MandateTerms) { t.Delegate = "" }, sdkerrors.ErrInvalidAddress},
		"no nonce":            {func(t *types.MandateTerms) { t.Nonce = "" }, invalid},
		"no vault":            {func(t *types.MandateTerms) { t.Scope.Vaults = nil }, invalid},
		"every vault":         {func(t *types.MandateTerms) { t.Scope.Vaults = []string{"*"} }, invalid},
		"no action":           {func(t *types.MandateTerms) { t.Scope.Actions = nil }, invalid},
		"every action":        {func(t *types.MandateTerms) { t.Scope.Actions = []string{"*"} }, invalid},
		"no handler":          {func(t *types.MandateTerms) { t.Scope.Handlers = nil }, invalid},
		"unguarded handler":   {func(t *types.MandateTerms) { t.Scope.Handlers = []string{loose} }, pledgeway.ErrNotAllowed},
		"anyone paid":         {func(t *types.MandateTerms) { t.Scope.Beneficiaries = nil }, invalid},
		"repeated":            {func(t *types.MandateTerms) { t.Scope.Vaults = []string{"acme", "acme"} }, invalid},
		"no limit":            {func(t *types.MandateTerms) { t.Scope.Limits = nil }, invalid},
		"two limits":          {func(t *types.MandateTerms) { t.Scope.Limits = []types.Limit{limit(usd, 1, 1), limit(usd, 2, 2)} }, invalid},
		"zero limit":          {func(t *types.MandateTerms) { t.Scope.Limits = []types.Limit{limit(usd, 0, 1)} }, invalid},
		"missing amount":      {func(t *types.MandateTerms) { t.Scope.Limits = []types.Limit{{Denom: usd, MaxTotal: sdkmath.OneInt()}} }, invalid},
		"each above total":    {func(t *types.MandateTerms) { t.Scope.Limits = []types.Limit{limit(usd, 2, 1)} }, invalid},
		"no expiry":           {func(t *types.MandateTerms) { t.Scope.Expires = pledgeway.Deadline{} }, invalid},
		"expires now":         {func(t *types.MandateTerms) { t.Scope.Expires.Height = 10 }, pledgeway.ErrExpired},
		"starts after expiry": {func(t *types.MandateTerms) { t.Scope.NotBeforeUnixTime, t.Scope.Expires.UnixTime = 3_000, 3_000 }, invalid},
		"long list":           {func(t *types.MandateTerms) { t.Scope.Beneficiaries = make([]string, 33) }, pledgeway.ErrLimit},
	} {
		t.Run(name, func(*testing.T) { f.refuses(c.want, false, f.tryGrant(f.owner, c.change)) })
	}
}

// A retry finds the mandate as it is and never brings back a revoked one.
func TestGrantAgain(t *testing.T) {
	f := newFixture(t)
	terms := f.terms()
	grant := func() *types.MsgGrantMandateResponse {
		res, err := f.msg.GrantMandate(f.ctx, &types.MsgGrantMandate{Granter: f.owner.addr, Terms: terms})
		require.NoError(t, err)
		return res
	}
	id := grant().MandateId
	require.NoError(t, f.tryRevoke(f.owner, id)())
	before := f.state()
	again := grant()
	require.True(t, again.Existing)
	require.Equal(t, id, again.MandateId)
	require.Equal(t, before, f.state())
	require.Equal(t, 1, f.count(types.EventMandateGranted))
}

func TestAMandateOnlyNarrows(t *testing.T) {
	f := newFixture(t)
	id := f.grant(func(t *types.MandateTerms) { t.Scope.NotBeforeUnixTime = 500 })
	wider := map[string]func(*types.Scope){
		"vault":       func(s *types.Scope) { s.Vaults = []string{"acme"} },
		"other vault": func(s *types.Scope) { s.Vaults = append(s.Vaults, "acme/second") },
		"action":      func(s *types.Scope) { s.Actions = append(s.Actions, "collateral.withdraw") },
		"handler":     func(s *types.Scope) { s.Handlers = append(s.Handlers, loose) },
		"beneficiary": func(s *types.Scope) { s.Beneficiaries = []string{f.stranger.addr} },
		"each":        func(s *types.Scope) { s.Limits[0].MaxPerOperation = sdkmath.NewInt(2_001) },
		"total":       func(s *types.Scope) { s.Limits[0].MaxTotal = sdkmath.NewInt(5_001) },
		"asset":       func(s *types.Scope) { s.Limits = append(s.Limits, limit("uother", 1, 1)) },
		"start":       func(s *types.Scope) { s.NotBeforeUnixTime = 499 },
		"end":         func(s *types.Scope) { s.Expires.Height = 1_001 },
		"other end":   func(s *types.Scope) { s.Expires = pledgeway.Deadline{UnixTime: 2_000} },
	}
	for name, change := range wider {
		// Not even the principal can: it has to grant another mandate.
		for _, who := range []account{f.owner, f.revoker} {
			t.Run(name, func(*testing.T) { f.refuses(pledgeway.ErrUnauthorized, true, f.tryReduce(who, id, change)) })
		}
	}
	narrow := func(s *types.Scope) {
		s.Limits[0] = limit(usd, 1_000, 3_000)
		s.Expires.UnixTime = 2_000
	}
	for _, who := range []account{f.agent, f.admin, f.stranger} {
		f.refuses(pledgeway.ErrUnauthorized, false, f.tryReduce(who, id, narrow))
	}
	require.NoError(t, f.tryReduce(f.revoker, id, narrow)())
	f.refuses(pledgeway.ErrUnauthorized, true, f.tryReduce(f.owner, id, func(s *types.Scope) { s.Limits[0] = limit(usd, 2_000, 5_000) }))

	res, err := f.query.Versions(f.ctx, &types.QueryVersionsRequest{Id: id})
	require.NoError(t, err)
	require.Len(t, res.Versions, 2)
	require.Equal(t, int64(5_000), res.Versions[0].Scope.Limits[0].MaxTotal.Int64())
	require.Equal(t, f.revoker.addr, res.Versions[1].ChangedBy)

	// The same scope again is no new version.
	require.NoError(t, f.tryReduce(f.revoker, id, func(*types.Scope) {})())
	require.Equal(t, 1, f.count(types.EventMandateReduced))
}

func TestWhoRevokes(t *testing.T) {
	f := newFixture(t)
	id := f.grant(nil)
	for _, who := range []account{f.agent, f.admin, f.stranger, {}} {
		f.refuses(pledgeway.ErrUnauthorized, false, f.tryRevoke(who, id))
	}
	require.NoError(t, f.tryRevoke(f.revoker, id)())
	before := f.state()
	require.NoError(t, f.tryRevoke(f.owner, id)())
	require.Equal(t, before, f.state())
	f.refuses(pledgeway.ErrState, false, f.tryReduce(f.owner, id, func(s *types.Scope) { s.Expires.Height-- }))

	// Without a revoker, an empty signer is still nobody.
	other := f.grant(func(t *types.MandateTerms) { t.Revoker = "" })
	f.refuses(pledgeway.ErrUnauthorized, false, f.tryRevoke(account{}, other))
}

func TestMandateLists(t *testing.T) {
	f := newFixture(t)
	ids := map[string]bool{f.grant(nil): true, f.grant(nil): true}
	for _, req := range []*types.QueryMandatesRequest{{Principal: f.owner.addr}, {Delegate: f.agent.addr}} {
		res, err := f.query.Mandates(f.ctx, req)
		require.NoError(t, err)
		require.Len(t, res.Mandates, 2)
		require.True(t, ids[res.Mandates[0].Id] && ids[res.Mandates[1].Id])
	}
	res, err := f.query.Mandates(f.ctx, &types.QueryMandatesRequest{Delegate: f.owner.addr})
	require.NoError(t, err)
	require.Empty(t, res.Mandates)
	_, err = f.query.Mandates(f.ctx, &types.QueryMandatesRequest{})
	require.Error(t, err)
}
