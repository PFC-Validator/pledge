package keeper_test

import (
	"fmt"
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	"github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

func (f *fixture) close(id string) (closed bool, err error) {
	err = f.tx(func(ctx sdk.Context) error {
		res, err := f.msgs.Close(ctx, &types.MsgClose{Signer: servicer, Obligation: id})
		if err == nil {
			closed = res.Closed
		}
		return err
	})
	return closed, err
}

// pending returns the evidence that the queries report as invalid before its
// exception is open.
func (f *fixture) pending(id string) []string {
	f.t.Helper()
	res, err := f.query.Exceptions(f.ctx, &types.QueryExceptionsRequest{Obligation: id})
	require.NoError(f.t, err)
	o, err := f.query.Obligation(f.ctx, &types.QueryObligationRequest{Id: id})
	require.NoError(f.t, err)
	require.Equal(f.t, f.get(id).OpenExceptions+uint32(len(res.PendingSources)), o.Obligation.OpenExceptions)
	list, err := f.query.Obligations(f.ctx, &types.QueryObligationsRequest{})
	require.NoError(f.t, err)
	for _, l := range list.Obligations {
		if l.Id == id {
			require.Equal(f.t, o.Obligation.OpenExceptions, l.OpenExceptions)
		}
	}
	return res.PendingSources
}

func inEuro(t *types.Terms) { t.SameUnit, t.Currency = false, "EUR" }

func (f *fixture) conversion(amount int64) string {
	return f.attest("ns/bank", types.SchemaConversion, "trade", "", &types.ConversionRecord{
		Currency: "EUR", CurrencyAmount: sdkmath.NewInt(amount), Denom: denom, DenomAmount: sdkmath.NewInt(amount), Fee: sdkmath.ZeroInt()})
}

func converted(obligation string, amount int64, conversion string) types.Allocation {
	a := to(obligation, amount)
	a.SettlementAmount, a.Conversion = sdkmath.NewInt(amount), conversion
	return a
}

// x/attestation already calls the evidence invalid but has not told this
// module. Whatever would close the obligation finds out for itself.
func TestCloseVerifiesEvidence(t *testing.T) {
	const face = 100_000
	for name, c := range map[string]struct {
		lost   func(approval, receipt, conversion string) string
		reason string
		kind   string
	}{
		"approval":             {func(a, _, _ string) string { return a }, attestation.ReasonKeyCompromised, types.KindApprovalRevoked},
		"receipt":              {func(_, r, _ string) string { return r }, attestation.ReasonKeyCompromised, types.KindReceiptRevoked},
		"corrected receipt":    {func(_, r, _ string) string { return r }, attestation.ReasonCorrected, types.KindReceiptCorrected},
		"conversion":           {func(_, _, c string) string { return c }, attestation.ReasonKeyCompromised, types.KindConversionRevoked},
		"corrected conversion": {func(_, _, c string) string { return c }, attestation.ReasonCorrected, types.KindConversionCorrected},
	} {
		prepare := func(t *testing.T) (*fixture, string) {
			f := newFixture(t)
			approval := f.funded(r1, inEuro)
			receipt := f.attest("ns/bank", types.SchemaClearedReceipt, "statement", "", &types.ClearedReceipt{Currency: "EUR", Amount: sdkmath.NewInt(face)})
			conversion := f.conversion(face)
			require.NoError(t, f.collect(receipt, converted(r1, face, conversion)))
			return f, c.lost(approval, receipt, conversion)
		}
		// opened checks the one exception, that the late news adds none, and
		// that the resolver's decision lets the obligation close.
		opened := func(t *testing.T, f *fixture, lost string) {
			t.Helper()
			requireState(t, f, r1, types.ObligationState_OBLIGATION_STATE_FUNDED)
			require.Empty(t, f.pending(r1))
			f = f.restart()
			f.invalidate(lost, c.reason)
			require.NoError(t, f.k.EndBlocker(f.ctx))
			all := f.exceptions(r1)
			require.Len(t, all, 1)
			require.Equal(t, []string{c.kind, lost, c.reason, attestation.ModuleName}, []string{all[0].Kind, all[0].Reference, all[0].Reason, all[0].OpenedBy})
			_, err := f.close(r1)
			requireErr(t, err, pledgeway.ErrState, false)
			f.check()
			require.NoError(t, f.resolve(all[0].Id, false))
			requireState(t, f, r1, closed)
			require.Empty(t, f.pending(r1))
			f.check()
		}
		t.Run(name+"/remittance", func(t *testing.T) {
			f, lost := prepare(t)
			f.w.invalid[lost] = c.reason
			require.Equal(t, []string{lost}, f.pending(r1))
			done, err := f.remit(f.send(funder, face), to(r1, face))
			require.NoError(t, err)
			require.Empty(t, done)
			require.Equal(t, int64(face), f.get(r1).Remitted.Int64())
			opened(t, f, lost)
		})
		t.Run(name+"/message", func(t *testing.T) {
			f, lost := prepare(t)
			// A last charge keeps the remittance from closing it, and taking
			// the charge back leaves that to MsgClose.
			adjust := func(amount int64) {
				_, err := f.msgs.Adjust(f.ctx, &types.MsgAdjust{Resolver: resolver, OperationId: f.next("adjust"), Obligation: r1, Amount: sdkmath.NewInt(amount), Kind: types.AdjustCharge, Reason: "x"})
				require.NoError(t, err)
			}
			adjust(-1)
			_, err := f.remit(f.send(funder, face), to(r1, face))
			require.NoError(t, err)
			adjust(1)
			f.w.invalid[lost] = c.reason
			done, err := f.close(r1)
			require.NoError(t, err)
			require.False(t, done)
			opened(t, f, lost)
		})
		t.Run(name+"/resolution", func(t *testing.T) {
			f, lost := prepare(t)
			_, err := f.msgs.Dispute(f.ctx, &types.MsgDispute{Signer: supplier, Obligation: r1, Reason: "x"})
			require.NoError(t, err)
			_, err = f.remit(f.send(funder, face), to(r1, face))
			require.NoError(t, err)
			f.w.invalid[lost] = c.reason
			dispute := f.exceptions(r1)[0].Id
			require.NoError(t, f.resolve(dispute, false))
			requireState(t, f, r1, types.ObligationState_OBLIGATION_STATE_FUNDED)
			require.Equal(t, uint32(1), f.get(r1).OpenExceptions)
			require.Equal(t, lost, f.exceptions(r1)[1].Reference)
		})
		t.Run(name+"/after closing", func(t *testing.T) {
			f, lost := prepare(t)
			done, err := f.remit(f.send(funder, face), to(r1, face))
			require.NoError(t, err)
			require.Equal(t, []string{r1}, done)
			f.w.invalid[lost] = c.reason
			require.Equal(t, []string{lost}, f.pending(r1))
			f.invalidate(lost, c.reason)
			require.Empty(t, f.pending(r1))
			require.Len(t, f.exceptions(r1), 1)
			requireState(t, f, r1, closed)
		})
	}
}

// Evidence that expired after it was used was valid when it counted.
func TestExpiredEvidenceCloses(t *testing.T) {
	f := newFixture(t)
	approval := f.funded(r1)
	receipt := f.receipt(100_000)
	require.NoError(t, f.collect(receipt, to(r1, 100_000)))
	f.w.invalid[approval], f.w.invalid[receipt] = attestation.ReasonExpired, attestation.ReasonExpired
	require.Empty(t, f.pending(r1))
	done, err := f.remit(f.send(funder, 100_000), to(r1, 100_000))
	require.NoError(t, err)
	require.Equal(t, []string{r1}, done)
	require.Empty(t, f.exceptions(r1))
}

// A posting that was reversed no longer supports the obligation.
func TestReversedEvidenceIsNotVerified(t *testing.T) {
	f := newFixture(t)
	f.funded(r1)
	bad, good := f.receipt(100_000), f.receipt(100_000)
	require.NoError(t, f.collect(bad, to(r1, 60_000)))
	require.NoError(t, f.collect(bad, to(r1, 40_000)))
	f.w.invalid[bad] = attestation.ReasonKeyCompromised
	done, err := f.remit(f.send(funder, 100_000), to(r1, 100_000))
	require.NoError(t, err)
	require.Empty(t, done)
	require.NoError(t, f.resolve(f.exceptions(r1)[0].Id, true))
	f = f.restart()
	require.NoError(t, f.resolve(f.exceptions(r1)[1].Id, false), "overpaid until the money is collected again")
	require.NoError(t, f.collect(good, to(r1, 100_000)))
	requireState(t, f, r1, closed)
	require.Len(t, f.exceptions(r1), 2)
}

func TestMaxSources(t *testing.T) {
	f := newFixture(t)
	f.funded(r1, inEuro)
	var receipts []string
	receipt := func() string {
		return f.attest("ns/bank", types.SchemaClearedReceipt, "statement", "", &types.ClearedReceipt{Currency: "EUR", Amount: sdkmath.NewInt(10)})
	}
	for range types.MaxSources / 2 {
		receipts = append(receipts, receipt())
		require.NoError(t, f.collect(receipts[len(receipts)-1], converted(r1, 1, f.conversion(1))))
	}
	requireErr(t, f.collect(receipt(), converted(r1, 1, f.conversion(1))), pledgeway.ErrLimit, false)
	requireErr(t, f.collect(receipts[0], converted(r1, 1, f.conversion(1))), pledgeway.ErrLimit, false)
	f = f.restart()
	requireErr(t, f.collect(receipt(), converted(r1, 1, f.conversion(1))), pledgeway.ErrLimit, false)

	f.invalidate(receipts[0], attestation.ReasonRevoked)
	require.NoError(t, f.resolve(f.exceptions(r1)[0].Id, true))
	require.NoError(t, f.collect(receipt(), converted(r1, 1, f.conversion(1))))

	// One more posting that the limit would have refused.
	g := f.check()
	o := &g.Obligations[0]
	for _, id := range []string{receipt(), f.conversion(1)} {
		g.SourceUses = append(g.SourceUses, types.SourceUse{Source: id, Unit: "EUR", Total: sdkmath.NewInt(1), Allocated: sdkmath.NewInt(1),
			Allocations: []types.Allocation{converted(r1, 1, "")}})
	}
	n := len(g.SourceUses)
	g.SourceUses[n-2].Allocations[0].Conversion = g.SourceUses[n-1].Source
	for i := n - 2; i < n; i++ {
		g.SourceUses[i].Allocations[0].Entry = o.NextEntry
	}
	g.Entries = append(g.Entries, types.JournalEntry{Obligation: r1, Sequence: o.NextEntry, Kind: types.EntryKind_ENTRY_KIND_COLLECTED, Height: 1, Unit: "EUR",
		Amount: sdkmath.OneInt(), SettlementAmount: sdkmath.OneInt(), Reference: g.SourceUses[n-2].Source, Note: g.SourceUses[n-1].Source})
	o.NextEntry++
	o.Cleared, o.Collected = o.Cleared.AddRaw(1), o.Collected.AddRaw(1)
	require.ErrorContains(t, g.Validate(), fmt.Sprintf("more than %d receipts", types.MaxSources))
}
