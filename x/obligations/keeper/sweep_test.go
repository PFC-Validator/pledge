package keeper_test

import (
	"fmt"
	"strings"
	"testing"

	sdkmath "cosmossdk.io/math"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/stretchr/testify/require"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	"github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// One receipt covers 2,000 claims and is revoked when half of them have
// closed. Nothing else closes on it, the exceptions follow in later blocks, and the state is exported and imported on the way.
func TestWideReceiptRevoked(t *testing.T) {
	f := newFixture(t)
	const wide = 2_000
	// IDs of the greatest length make this the most expensive case.
	longest := int(types.Ceilings().MaxIdLength)
	_, err := f.msgs.UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: authority, Params: types.Ceilings()})
	require.NoError(t, err)
	namespace := strings.Repeat("n", longest)
	for _, name := range []string{"/buyer", "/bank"} {
		f.w.issuers[namespace+name] = f.w.issuers["ns"+name]
	}
	var all []types.Allocation
	for i := range wide {
		id := fmt.Sprintf("%s/%0*d", namespace, longest, i)
		f.funded(id, func(t *types.Terms) {
			t.BuyerIssuer, t.ServicerIssuer = namespace+"/buyer", namespace+"/bank"
			t.Face, t.Advance = sdkmath.NewInt(2), sdkmath.NewInt(1)
		})
		all = append(all, to(id, 2))
	}
	receipt := f.attest(namespace+"/bank", types.SchemaClearedReceipt, "statement", "", &types.ClearedReceipt{Currency: "USD", Amount: sdkmath.NewInt(2*wide + 10)})
	require.NoError(t, f.collect(receipt, all[:1_000]...))
	require.NoError(t, f.collect(receipt, all[1_000:]...))
	done, err := f.remit(f.send(funder, wide), all[wide/2:]...)
	require.NoError(t, err)
	require.Len(t, done, wide/2)

	before := f.ctx
	f.ctx = f.ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	f.invalidate(receipt, attestation.ReasonKeyCompromised)
	gas := f.ctx.GasMeter().GasConsumed()
	f.ctx = before
	t.Logf("the hook cost %d gas", gas)
	require.Less(t, gas, uint64(attestation.HookGasLimit)*3/4)
	require.Len(t, f.check().Exceptions, types.SweepFirstPage)
	require.ErrorIs(t, f.collect(receipt, to(all[0].Obligation, 1)), pledgeway.ErrEvidence)

	// Paid in full before the sweep came by, so its exception opens now.
	last := all[wide/2-1]
	done, err = f.remit(f.send(funder, 2), last)
	require.NoError(t, err)
	require.Empty(t, done)
	_, err = f.msgs.Close(f.ctx, &types.MsgClose{Signer: servicer, Obligation: last.Obligation})
	require.ErrorIs(t, err, pledgeway.ErrState)
	unclean := func(id string) {
		t.Helper()
		require.Zero(t, f.get(id).OpenExceptions)
		o, err := f.query.Obligation(f.ctx, &types.QueryObligationRequest{Id: id})
		require.NoError(t, err)
		require.Equal(t, uint32(1), o.Obligation.OpenExceptions)
		e, err := f.query.Exceptions(f.ctx, &types.QueryExceptionsRequest{Obligation: id})
		require.NoError(t, err)
		require.Equal(t, []string{receipt}, e.PendingSources)
	}
	require.Equal(t, uint32(1), f.get(last.Obligation).OpenExceptions)
	unclean(all[wide/2-2].Obligation)
	unclean(all[wide-1].Obligation) // closed before the revocation
	list, err := f.query.Obligations(f.ctx, &types.QueryObligationsRequest{Namespace: namespace, Pagination: &query.PageRequest{Reverse: true, Limit: 3}})
	require.NoError(t, err)
	for _, o := range list.Obligations {
		require.Equal(t, uint32(1), o.OpenExceptions)
	}

	blocks := 0
	for {
		if sweeping, err := f.k.Sweeps.Has(f.ctx, receipt); err != nil || !sweeping {
			require.NoError(t, err)
			break
		}
		require.NoError(t, f.k.EndBlocker(f.ctx))
		if blocks == 8 {
			f = f.restart()
			unclean(all[wide-1].Obligation)
		}
		blocks++
	}
	require.Equal(t, wide/types.SweepBlockPage, blocks)
	require.Len(t, f.check().Exceptions, wide)
	for _, a := range all {
		require.Equal(t, uint32(1), f.get(a.Obligation).OpenExceptions)
	}
	require.NoError(t, f.k.EndBlocker(f.ctx))
	require.NoError(t, f.resolve(f.exceptions(last.Obligation)[0].Id, false))
	requireState(t, f, last.Obligation, closed)

	// The query pages through every allocation once.
	seen, page := 0, &query.PageRequest{}
	for page != nil {
		res, err := f.query.Unallocated(f.ctx, &types.QueryUnallocatedRequest{Source: receipt, Pagination: page})
		require.NoError(t, err)
		require.True(t, res.Use.Superseded)
		require.Equal(t, "10", res.Unallocated.String())
		seen, page = seen+len(res.Use.Allocations), nil
		if next := res.Pagination.NextKey; len(next) > 0 {
			page = &query.PageRequest{Key: next}
		}
	}
	require.Equal(t, wide, seen)
}

// A posting that was reversed before the sweep came by needs no exception.
func TestSweepSkipsWhatWasReversed(t *testing.T) {
	f := newFixture(t)
	eur := func(t *types.Terms) { t.SameUnit, t.Currency = false, "EUR" }
	receipt := f.attest("ns/bank", types.SchemaClearedReceipt, "statement", "", &types.ClearedReceipt{Currency: "EUR", Amount: sdkmath.NewInt(100)})
	var conversion, last string
	for i := range types.SweepFirstPage + 2 {
		last = fmt.Sprintf("ns/E%02d", i)
		f.funded(last, eur)
		conversion = f.attest("ns/bank", types.SchemaConversion, last, "", &types.ConversionRecord{
			Currency: "EUR", CurrencyAmount: sdkmath.NewInt(5), Denom: denom, DenomAmount: sdkmath.NewInt(6), Fee: sdkmath.ZeroInt()})
		a := to(last, 5)
		a.SettlementAmount, a.Conversion = sdkmath.NewInt(6), conversion
		require.NoError(t, f.collect(receipt, a))
	}
	f.invalidate(receipt, attestation.ReasonRevoked)
	f.invalidate(conversion, attestation.ReasonRevoked)
	require.NoError(t, f.resolve(f.exceptions(last)[0].Id, true))
	require.NoError(t, f.k.EndBlocker(f.ctx))
	require.Len(t, f.exceptions(last), 1)
	require.Len(t, f.exceptions("ns/E10"), 1)
	require.Empty(t, f.check().Sweeps)
}

// The most postings of one receipt to one obligation can still be reversed.
func TestManyPostingsReverse(t *testing.T) {
	f := newFixture(t)
	f.funded(r1)
	receipt := f.receipt(1_000)
	for range types.MaxPostings {
		require.NoError(t, f.collect(receipt, to(r1, 1)))
	}
	require.ErrorIs(t, f.collect(receipt, to(r1, 1)), pledgeway.ErrLimit)
	f.invalidate(receipt, attestation.ReasonRevoked)
	before := f.ctx
	f.ctx = f.ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	require.NoError(t, f.resolve(f.exceptions(r1)[0].Id, true))
	t.Logf("reversing cost %d gas", f.ctx.GasMeter().GasConsumed())
	f.ctx = before
	require.True(t, f.get(r1).Cleared.IsZero())
	f.check()
}

func TestUnallocatedBeforeFirstUse(t *testing.T) {
	f := newFixture(t)
	f.funded(r1)
	ask := func(source string) (types.SourceUse, string) {
		res, err := f.query.Unallocated(f.ctx, &types.QueryUnallocatedRequest{Source: source})
		require.NoError(t, err)
		return res.Use, res.Unallocated.String()
	}
	first := f.receipt(100_000)
	use, left := ask(first)
	require.Equal(t, "100000", left)
	require.Equal(t, types.SourceUse{Source: first, Unit: "USD", Total: sdkmath.NewInt(100_000), Allocated: sdkmath.ZeroInt()}, use)

	require.NoError(t, f.collect(first, to(r1, 40_000)))
	second := f.correction(90_000, first)
	use, left = ask(second)
	require.False(t, use.Superseded)
	require.Equal(t, "50000", left, "the first record's posting still stands")
	f.w.invalid[second] = attestation.ReasonRevoked
	use, _ = ask(second)
	require.True(t, use.Superseded)
	for _, source := range []string{f.get(r1).Approval, pledgeway.HashHex(nil), "none"} {
		_, err := f.query.Unallocated(f.ctx, &types.QueryUnallocatedRequest{Source: source})
		require.ErrorContains(t, err, "NotFound", source)
	}
}
