package keeper_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/attestation"
	"github.com/terra-money/core/v2/x/attestation/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// history has every kind of record: valid, revoked, corrected, compromised
// and expired, under current, retired and reported keys. It returns the IDs of
// the corrected record and its correction.
func history(t *testing.T) (*fixture, string, string) {
	f := setup(t)
	expiring := f.statement()
	expiring.Expires.UnixTime = f.ctx.BlockTime().Unix() + 5
	f.accept(expiring)
	id1 := f.accept(f.receipt("77", "100000"))
	f.next()
	correction := f.receipt("77", "60000")
	correction.Corrects = id1
	id2 := f.accept(correction)
	revoked := f.statement()
	revoked.SourceRecordId = "PO-2"
	require.NoError(t, f.revoke(admin, f.accept(revoked), "cancelled"))
	require.NoError(t, f.rotate(buyer, edKey("k2", buyer), "k1"))
	require.NoError(t, f.rotate(servicer, edKey("k2", servicer), ""))
	f.next()
	stolen := f.receipt("78", "1")
	stolen.KeyId = "k2"
	f.accept(stolen)
	require.NoError(t, f.report(servicer, "k2", 12))
	f.next()
	f.hooks.take()
	return f, id1, id2
}

func (f *fixture) moved(t *testing.T) *fixture {
	m := empty(t)
	m.ctx = m.ctx.WithBlockHeight(f.ctx.BlockHeight()).WithBlockTime(f.ctx.BlockTime())
	return m
}

func TestExportImport(t *testing.T) {
	f, id1, id2 := history(t)
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	raw := attestation.NewAppModule(f.k).ExportGenesis(f.ctx, cdc)
	require.NoError(t, attestation.AppModuleBasic{}.ValidateGenesis(cdc, nil, raw))
	m := f.moved(t)
	attestation.NewAppModule(m.k).InitGenesis(m.ctx, cdc, raw)
	require.JSONEq(t, string(raw), string(attestation.NewAppModule(m.k).ExportGenesis(m.ctx, cdc)))

	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Len(t, g.Attestations, 5)
	require.Len(t, g.ExpiryMarks, 1)
	for _, a := range g.Attestations {
		for h := int64(9); h <= f.ctx.BlockHeight(); h++ {
			require.Equal(t, f.reason(a.Id, h), m.reason(a.Id, h))
		}
	}
	require.Empty(t, m.hooks.take())

	// Deduplication, key history and the current record survive.
	r, err := m.submit(f.receiptAt(g, id1))
	require.NoError(t, err)
	require.True(t, r.Existing)
	require.ErrorIs(t, m.rotate(buyer, edKey("k1", buyer), ""), pledgeway.ErrConflict)
	renamed := edKey("k1", buyer)
	renamed.KeyId = "k5"
	require.ErrorIs(t, m.rotate(buyer, renamed, ""), pledgeway.ErrConflict)
	_, err = m.submit(m.receipt("77", "5"))
	require.ErrorIs(t, err, pledgeway.ErrConflict)
	next := m.receipt("77", "5")
	next.Corrects = id2
	m.accept(next)
	require.Equal(t, []call{{id2, types.ReasonCorrected}}, m.hooks.take())
	s, err := m.query.AttestationsBySubject(m.ctx, &types.QueryAttestationsBySubjectRequest{Audience: "pilot", Subject: "pilot/R1"})
	require.NoError(t, err)
	require.Len(t, s.Attestations, 6)
	require.NoError(t, m.report(servicer, "k1", 10))
	require.Equal(t, 1, len(m.hooks.take()), "the index by key was rebuilt")
}

func (f *fixture) receiptAt(g *types.GenesisState, id string) types.Statement {
	return g.Attestations[at(g, id)].Statement
}

func at(g *types.GenesisState, id string) int {
	return slices.IndexFunc(g.Attestations, func(a types.Attestation) bool { return a.Id == id })
}

func TestGenesisRefusals(t *testing.T) {
	f, id1, id2 := history(t)
	good, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	encoded, err := json.Marshal(good)
	require.NoError(t, err)

	for name, change := range map[string]func(*types.GenesisState){
		"no params":          func(g *types.GenesisState) { g.Params = types.Params{} },
		"issuer twice":       func(g *types.GenesisState) { g.Issuers = append(g.Issuers, g.Issuers[0]) },
		"issuer without key": func(g *types.GenesisState) { g.Issuers = append(g.Issuers, g.Issuers[0]); g.Issuers[2].Id = "pilot/z" },
		"unknown namespace": func(g *types.GenesisState) {
			g.Issuers = append(g.Issuers, g.Issuers[0])
			g.Issuers[2].Id = "ghost/z"
			g.Keys = append(g.Keys, g.Keys[0])
			g.Keys[4].Issuer = "ghost/z"
		},
		"issuer from later":  func(g *types.GenesisState) { g.Issuers[0].RegisteredHeight = 99 },
		"key twice":          func(g *types.GenesisState) { g.Keys = append(g.Keys, g.Keys[0]) },
		"key under two IDs":  func(g *types.GenesisState) { g.Keys = append(g.Keys, g.Keys[0]); g.Keys[4].KeyId = "k7" },
		"key without issuer": func(g *types.GenesisState) { g.Keys[0].Issuer = "pilot/z" },
		"key missing":        func(g *types.GenesisState) { g.Keys = g.Keys[1:] },
		"key retired early":  func(g *types.GenesisState) { g.Keys[0].RetiredHeight = 10 },
		"key from later":     func(g *types.GenesisState) { g.Keys[1].CompromisedHeight = 99 },
		"record twice":       func(g *types.GenesisState) { g.Attestations = append(g.Attestations, g.Attestations[0]) },
		"wrong ID":           func(g *types.GenesisState) { g.Attestations[0].Id = "ab" + g.Attestations[0].Id[2:] },
		"changed claims":     func(g *types.GenesisState) { g.Attestations[0].Statement.Claims = []byte("x") },
		"wrong signature":    func(g *types.GenesisState) { g.Attestations[0].Signature[5] ^= 1 },
		"rehashed forgery": func(g *types.GenesisState) {
			a := &g.Attestations[0]
			a.Statement.IssuedUnixTime++
			a.Id, _ = a.Statement.AttestationID()
		},
		"bad submitter":        func(g *types.GenesisState) { g.Attestations[0].Submitter = "" },
		"not accepted":         func(g *types.GenesisState) { g.Attestations[0].AcceptedHeight = 0 },
		"accepted later":       func(g *types.GenesisState) { g.Attestations[at(g, id2)].AcceptedHeight = 99 },
		"revoked early":        func(g *types.GenesisState) { g.Attestations[0].RevokedHeight = 1 },
		"reason alone":         func(g *types.GenesisState) { g.Attestations[at(g, id2)].RevokeReason = "x" },
		"correction forgotten": func(g *types.GenesisState) { g.Attestations[at(g, id1)].CorrectedBy = "" },
		"correction missing":   func(g *types.GenesisState) { n := at(g, id2); g.Attestations = slices.Delete(g.Attestations, n, n+1) },
		"original missing":     func(g *types.GenesisState) { n := at(g, id1); g.Attestations = slices.Delete(g.Attestations, n, n+1) },
		"corrected by itself":  func(g *types.GenesisState) { g.Attestations[at(g, id2)].CorrectedBy = id2 },
		"correction is older":  func(g *types.GenesisState) { g.Attestations[at(g, id1)].AcceptedHeight = 12 },
		"sweep of nothing":     func(g *types.GenesisState) { g.KeySweeps = []types.KeySweep{{Issuer: servicer, KeyId: "k2"}} },
		"sweep of a good key": func(g *types.GenesisState) {
			g.KeySweeps = []types.KeySweep{{Issuer: servicer, KeyId: "k1", ToldHeight: 10, ToldId: id1}}
		},
		"mark from later": func(g *types.GenesisState) { g.ExpiryMarks[0].Height = 99 },
		"mark twice":      func(g *types.GenesisState) { g.ExpiryMarks = append(g.ExpiryMarks, g.ExpiryMarks[0]) },
		"mark too early":  func(g *types.GenesisState) { g.ExpiryMarks[0].Height = 10 },
	} {
		t.Run(name, func(t *testing.T) {
			var g types.GenesisState
			require.NoError(t, json.Unmarshal(encoded, &g))
			require.NoError(t, g.Validate())
			change(&g)
			m := f.moved(t)
			require.Error(t, m.k.InitGenesis(m.ctx, g))
		})
	}

	m := f.moved(t)
	require.ErrorIs(t, m.k.InitGenesis(m.ctx.WithChainID("Pledgeway-2"), *good), pledgeway.ErrEvidence)

	// Two first records of one source, each correctly signed.
	n := f.receipt("77", "3")
	id, err := n.AttestationID()
	require.NoError(t, err)
	twice := *good
	twice.Attestations = append(slices.Clone(good.Attestations), types.Attestation{
		Id: id, Statement: n, Signature: sign(t, n), Submitter: relayer.String(), AcceptedHeight: 12,
	})
	require.ErrorIs(t, m.k.InitGenesis(m.ctx, twice), pledgeway.ErrConflict)
}
