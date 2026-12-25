package keeper_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/stretchr/testify/require"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	"github.com/terra-money/core/v2/x/obligations"
	"github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

func codecFor() codec.Codec {
	return moduletestutil.MakeTestEncodingConfig(obligations.AppModuleBasic{}).Codec
}

// used is a state with one of everything in it.
func used(t *testing.T) *fixture {
	f := newFixture(t)
	f.funded(r1)
	f.open(r2)
	f.approve(r2)
	require.NoError(t, f.k.FundHandler().Open(f.ctx, f.intent(r2)))
	receipt := f.receipt(100_000)
	require.NoError(t, f.collect(receipt, to(r1, 80_000)))
	_, err := f.remit(f.send(funder, 50_000), to(r1, 30_000))
	require.NoError(t, err)
	f.invalidate(receipt, attestation.ReasonRevoked)
	require.NoError(t, f.resolve(1, true))
	return f
}

func TestGenesisKeepsRetriesAndOrder(t *testing.T) {
	f := used(t)
	pay := &types.MsgTransfer{Payer: servicer, OperationId: "pay", Beneficiary: funder, Amount: sdk.NewInt64Coin(denom, 7)}
	first, err := f.msgs.Transfer(f.ctx, pay)
	require.NoError(t, err)
	next := f.restart()
	again, err := next.msgs.Transfer(next.ctx, pay)
	require.NoError(t, err)
	require.Equal(t, first, again)
	require.Equal(t, f.has(funder), next.has(funder), "a retry after a restart pays nothing")
	require.NoError(t, next.resolve(2, false))
	id, err := next.msgs.Dispute(next.ctx, &types.MsgDispute{Signer: funder, Obligation: r1, Reason: "x"})
	require.NoError(t, err)
	require.Equal(t, uint64(3), id.ExceptionId)
	next.check()
}

func TestGenesisRefusesInconsistentState(t *testing.T) {
	good := used(t).check()
	cdc := codecFor()
	one := sdkmath.OneInt()
	for name, change := range map[string]func(*types.GenesisState){
		"params":               func(g *types.GenesisState) { g.Params.MaxPageSize = 0 },
		"duplicate obligation": func(g *types.GenesisState) { g.Obligations = append(g.Obligations, g.Obligations[0]) },
		"cleared":              func(g *types.GenesisState) { g.Obligations[0].Cleared = one },
		"remitted":             func(g *types.GenesisState) { g.Obligations[0].Remitted = one },
		"state":                func(g *types.GenesisState) { g.Obligations[0].State = closed },
		"funding":              func(g *types.GenesisState) { g.Obligations[0].Funding = nil },
		"approval":             func(g *types.GenesisState) { g.Obligations[0].Approval = "" },
		"open exceptions":      func(g *types.GenesisState) { g.Obligations[0].OpenExceptions = 0 },
		"terms":                func(g *types.GenesisState) { g.Obligations[1].Terms.Supplier = stranger },
		"commitment":           func(g *types.GenesisState) { g.Obligations[0].Commitment = pledgeway.Hash(nil) },
		"tier payment":         func(g *types.GenesisState) { g.TierPayments[0].Paid = one },
		"missing tier payment": func(g *types.GenesisState) { g.TierPayments = nil },
		"unknown tier":         func(g *types.GenesisState) { g.TierPayments[0].Tier = 9 },
		"missing entry":        func(g *types.GenesisState) { g.Entries = g.Entries[1:] },
		"orphan entry":         func(g *types.GenesisState) { g.Entries[0].Obligation = "ns/none" },
		"missing source":       func(g *types.GenesisState) { g.SourceUses = g.SourceUses[1:] },
		"source allocated":     func(g *types.GenesisState) { g.SourceUses[0].Allocated = one },
		"allocation of a source": func(g *types.GenesisState) {
			g.SourceUses[0].Allocations = nil
			g.SourceUses[0].Allocated = sdkmath.ZeroInt()
		},
		"unmarked reversal": func(g *types.GenesisState) {
			g.SourceUses[0].Allocations[0].ReversedBy = 0
			g.SourceUses[0].Allocated = g.SourceUses[0].Allocations[0].Amount
		},
		"transfer amount":       func(g *types.GenesisState) { g.Transfers[0].Amount.Amount = one },
		"missing transfer":      func(g *types.GenesisState) { g.Transfers = nil },
		"exception order":       func(g *types.GenesisState) { g.Exceptions[0].Id = 9 },
		"next exception":        func(g *types.GenesisState) { g.NextExceptionId = 1 },
		"missing exception":     func(g *types.GenesisState) { g.Exceptions = g.Exceptions[:1] },
		"repeated operation":    func(g *types.GenesisState) { g.Operations = append(g.Operations, g.Operations[0]) },
		"repeated open funding": func(g *types.GenesisState) { g.OpenFundings = append(g.OpenFundings, g.OpenFundings[0]) },
	} {
		var g types.GenesisState
		cdc.MustUnmarshalJSON(cdc.MustMarshalJSON(good), &g)
		if name != "params" {
			require.NoError(t, g.Validate())
		}
		change(&g)
		f := bareFixture(t)
		require.Error(t, f.k.InitGenesis(f.ctx, g), name)
	}
	for name, sweep := range map[string]types.Sweep{
		"a source in use": {Source: good.Transfers[0].Id, Kind: types.KindReceiptRevoked}, "an unknown source": {Source: "x", Kind: types.KindReceiptRevoked},
		"an unknown kind": {Source: good.SourceUses[0].Source, Kind: types.KindDispute},
	} {
		g := *good
		g.Sweeps = []types.Sweep{sweep}
		require.Error(t, bareFixture(t).k.InitGenesis(bareFixture(t).ctx, g), name)
	}
	other := bareFixture(t)
	require.ErrorContains(t, other.k.InitGenesis(other.ctx.WithChainID("Pledgeway-2"), *good), "commitment")
	require.NoError(t, other.k.InitGenesis(other.ctx, *good))
}
