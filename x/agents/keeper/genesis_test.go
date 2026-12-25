package keeper_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/agents"
	"github.com/terra-money/core/v2/x/agents/types"
	collateraltypes "github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// lived has a mandate with a filled, a partly filled and a cancelled intent,
// and one that was reduced and then revoked.
func lived(t *testing.T) (f *fixture, id, open string) {
	f = newFixture(t)
	_, err := f.msg.SetAdministrator(f.ctx, &types.MsgSetAdministrator{Principal: f.owner.addr, Administrator: f.admin.addr})
	require.NoError(t, err)
	id = f.grant(nil)
	require.NoError(t, f.fill(f.open(id, f.doc(id, payType, 1_000)), "f", 1_000))
	open = f.open(id, f.doc(id, partType, 2_000))
	require.NoError(t, f.fill(open, "a", 500))
	_, err = f.intents.Cancel(f.ctx, f.owner.addr, f.open(id, f.doc(id, payType, 300)))
	require.NoError(t, err)
	old := f.grant(nil)
	require.NoError(t, f.tryReduce(f.owner, old, func(s *types.Scope) { s.Limits[0] = limit(usd, 1, 2) })())
	require.NoError(t, f.tryRevoke(f.owner, old)())
	return f, id, open
}

// restore starts a new chain from f's exported state and g.
func restore(t *testing.T, f *fixture, g types.GenesisState) (*fixture, error) {
	t.Helper()
	n := bareFixture(t)
	i, err := f.intents.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.NoError(t, n.intents.InitGenesis(n.ctx, *i))
	c, err := f.collateral.ExportGenesis(f.ctx)
	require.NoError(t, err)
	escrow := authtypes.NewModuleAddress(collateraltypes.ModuleName)
	for _, denom := range []string{usd, "uother"} {
		n.bank.set(n.ctx, escrow, denom, f.bank.GetBalance(f.ctx, escrow, denom).Amount)
		n.bank.set(n.ctx, sdk.MustAccAddressFromBech32(f.supplier.addr), denom, f.bank.GetBalance(f.ctx, sdk.MustAccAddressFromBech32(f.supplier.addr), denom).Amount)
	}
	require.NoError(t, n.collateral.InitGenesis(n.ctx, *c))
	return n, n.k.InitGenesis(n.ctx, g)
}

func TestGenesisRoundTrip(t *testing.T) {
	f, id, open := lived(t)
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	raw := agents.NewAppModule(f.k).ExportGenesis(f.ctx, cdc)
	require.NoError(t, agents.AppModuleBasic{}.ValidateGenesis(cdc, nil, raw))
	var g types.GenesisState
	cdc.MustUnmarshalJSON(raw, &g)
	n, err := restore(t, f, g)
	require.NoError(t, err)
	require.JSONEq(t, string(raw), string(agents.NewAppModule(n.k).ExportGenesis(n.ctx, cdc)))
	require.Equal(t, f.used(id), n.used(id))

	// The open intent resumes under its mandate, which can still be revoked.
	require.NoError(t, n.fill(open, "a", 500))
	require.NoError(t, n.fill(open, "b", 1_000))
	require.Equal(t, [3]int64{2_500, 500, 2_000}, n.used(id))
	require.NoError(t, n.tryRevoke(n.owner, id)())
	n.refusesFill(pledgeway.ErrUnauthorized, true, open, 500)
}

func TestGenesisRefusesInconsistentState(t *testing.T) {
	f, id, open := lived(t)
	of := func(g *types.GenesisState) (*types.Mandate, *types.Delegation, *types.Usage) {
		var m *types.Mandate
		var d *types.Delegation
		for i := range g.Mandates {
			if g.Mandates[i].Id == id {
				m = &g.Mandates[i]
			}
		}
		for i := range g.Delegations {
			if g.Delegations[i].IntentId == open {
				d = &g.Delegations[i]
			}
		}
		return m, d, &g.Usages[0]
	}
	for name, change := range map[string]func(*types.GenesisState){
		"params":             func(g *types.GenesisState) { g.Params.MaxPageSize = 0 },
		"two administrators": func(g *types.GenesisState) { g.Administrators = append(g.Administrators, g.Administrators[0]) },
		"mandate twice":      func(g *types.GenesisState) { g.Mandates = append(g.Mandates, g.Mandates[0]) },
		"changed terms":      func(g *types.GenesisState) { m, _, _ := of(g); m.Terms.Delegate = f.stranger.addr },
		"wider scope": func(g *types.GenesisState) {
			m, _, _ := of(g)
			m.Scope.Limits = []types.Limit{limit(usd, 9_000, 9_000)}
		},
		"half revoked": func(g *types.GenesisState) { m, _, _ := of(g); m.RevokedHeight = 11 },
		"lost version": func(g *types.GenesisState) { g.Versions = g.Versions[1:] },
		"version widens": func(g *types.GenesisState) {
			m, _, _ := of(g)
			v := types.MandateVersion{MandateId: id, Version: 2, Scope: m.Scope, ChangedBy: f.owner.addr, Height: 11}
			v.Scope.Limits = []types.Limit{limit(usd, 9_000, 9_000)}
			m.Version, m.Scope = 2, v.Scope
			g.Versions = append(g.Versions, v)
		},
		"usage lowered":      func(g *types.GenesisState) { _, _, u := of(g); u.Spent = u.Spent.SubRaw(1) },
		"usage missing":      func(g *types.GenesisState) { g.Usages = nil },
		"delegation dropped": func(g *types.GenesisState) { g.Delegations = g.Delegations[1:] },
		"handler unguarded":  func(g *types.GenesisState) { _, d, _ := of(g); d.Handler = loose },
		"above the total": func(g *types.GenesisState) {
			_, d, u := of(g)
			d.Spent, u.Spent = d.Spent.AddRaw(9_000), u.Spent.AddRaw(9_000)
		},
		// These agree within the module, and not with the intent.
		"reserved too little": func(g *types.GenesisState) {
			_, d, u := of(g)
			d.Reserved, u.Reserved = d.Reserved.SubRaw(1), u.Reserved.SubRaw(1)
		},
		"unknown intent": func(g *types.GenesisState) { _, d, _ := of(g); d.IntentId = pledgeway.HashHex(nil) },
		"remote payment": func(g *types.GenesisState) {
			g.RemotePayments = []types.RemotePayment{{Operation: "x", IntentId: open, Amount: sdkmath.NewInt(501)}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			g, err := f.k.ExportGenesis(f.ctx)
			require.NoError(t, err)
			change(g)
			_, err = restore(t, f, *g)
			require.Error(t, err)
		})
	}
}
