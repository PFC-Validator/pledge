package keeper_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/randomness/beacon"
	"github.com/terra-money/core/v2/x/randomness/types"
)

// An audit takes only what was funded in its month. Whatever name the owner
// then tries, a list that was drawn is not drawn again.
func TestAuditTakesItsMonthOnly(t *testing.T) {
	validators := newValidators(1, 1, 1, 1)
	g := *types.DefaultGenesis()
	g.Epochs = []types.Epoch{give(t, "one", types.Epoch{Number: 1, ActivationHeight: 1, RoundInterval: 3}, 3, validators, map[*validator][]beacon.KeyFile{})}
	f := newFixture(t, g, 1)
	at := func(height int64, now string) fixture {
		when, err := time.Parse(time.RFC3339, now)
		require.NoError(t, err)
		f := f
		f.ctx = f.ctx.WithBlockHeight(height).WithBlockTime(when)
		return f
	}
	audit := func(period string, ids []string) *types.MsgCommitAudit {
		m := audit(period, ids)
		m.SampleSize = 1
		return m
	}
	refused := func(f fixture, text string, m *types.MsgCommitAudit) {
		t.Helper()
		_, _, err := f.k.CommitAudit(f.ctx, m)
		require.ErrorContains(t, err, text)
	}
	for _, b := range []struct {
		height int64
		now    string
	}{{5, "2026-12-31T23:59:50Z"}, {6, "2026-12-31T23:59:59Z"}, {7, "2027-01-01T00:00:00Z"}, {8, "2027-01-15T00:00:00Z"}, {9, "2027-01-31T23:59:59Z"}, {10, "2027-02-01T00:00:00Z"}} {
		f := at(b.height, b.now)
		require.NoError(t, f.k.BeginBlocker(f.ctx))
	}
	months, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Equal(t, []types.Month{{Period: "2026-12", FirstHeight: 1}, {Period: "2027-01", FirstHeight: 7}, {Period: "2027-02", FirstHeight: 10}}, months.Months)

	f = at(11, "2027-02-01T00:00:06Z")
	refused(f, "funded at height 8", audit("2026-12", []string{"demo/H6", "demo/H8"}))
	refused(f, "funded at height 7", audit("2026-12", []string{"demo/H7"}))
	refused(f, "funded at height 6", audit("2027-01", []string{"demo/H6"}))
	refused(f, "funded at height 10", audit("2027-01", []string{"demo/H10"}))
	refused(f, "has not ended", audit("2027-02", []string{"demo/H10"}))
	refused(at(11, "2027-02-28T23:59:59Z"), "has not ended", audit("2027-02", []string{"demo/H10"}))
	refused(f, "no block is known", audit("2001-01", []string{"demo/H6"}))
	refused(at(12, "2027-03-01T00:00:00Z"), "is not known", audit("2027-02", []string{"demo/H10"}))

	december := []string{"demo/H1", "demo/H6"}
	_, _, err = f.k.CommitAudit(f.ctx, audit("2026-12", december))
	require.NoError(t, err)
	refused(f, "different content", audit("2026-12", december[:1]))
	for _, period := range []string{"2026-11", "2027-01", "2027-02"} {
		_, _, err := f.k.CommitAudit(f.ctx, audit(period, december))
		require.Error(t, err, period)
	}
	other := audit("2026-12", december)
	other.Funder = owner
	refused(f, "with funder", other)
	// The fixture's policy has one namespace, whose name is part of every ID.
	other = audit("2026-12", december)
	other.Namespace = "nobody"
	refused(f, "not found", other)
	refused(f, "not in namespace", audit("2027-01", []string{"other/H8"}))

	// February is over with the first block of March, and its last block counts.
	f = at(12, "2027-03-01T00:00:00Z")
	require.NoError(t, f.k.BeginBlocker(f.ctx))
	refused(f, "funded at height 9", audit("2027-02", []string{"demo/H9"}))
	refused(f, "funded at height 12", audit("2027-02", []string{"demo/H11", "demo/H12"}))
	_, _, err = f.k.CommitAudit(f.ctx, audit("2027-02", []string{"demo/H10", "demo/H11"}))
	require.NoError(t, err)

	// One list in two audits cannot be imported either.
	g2, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.NoError(t, g2.Verify(chainID, 12))
	imported := newFixture(t, *g2, 12)
	again, err := imported.k.ExportGenesis(imported.ctx)
	require.NoError(t, err)
	require.Equal(t, g2, again)
	twice := &g2.Audits[1].Population
	twice.Members, twice.Count = december, 2
	g2.Draws[1].Request.InputCommitment = twice.Commitment()
	require.ErrorContains(t, g2.Verify(chainID, 12), "is in audits")
}
