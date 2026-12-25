package keeper_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/vaults/types"
	. "github.com/terra-money/core/v2/x/vaults/vaultstest"
)

func TestGenesisRefusesWhatDoesNotFit(t *testing.T) {
	f := newSuite(t, LendingTerms())
	shares := f.deposit(Alice, 1_000_000).Shares
	f.deposit(Bob, 500_000)
	f.setLine(500_000, 10_000)
	f.EndBlock(100)
	require.NoError(t, f.draw(400_000))
	f.redeem(Alice, shares.QuoRaw(2))
	f.EndBlock(50)
	_, err := f.Msg.CreateIssuer(f.Ctx, &types.MsgCreateIssuer{Owner: Manager, Id: "desk/credit", Ceiling: amount(100)})
	require.NoError(t, err)
	_, err = f.Msg.SetMinter(f.Ctx, &types.MsgSetMinter{Owner: Manager, Issuer: "desk/credit", Minter: Bob, Ceiling: amount(50)})
	require.NoError(t, err)
	_, err = f.Msg.Mint(f.Ctx, &types.MsgMint{Minter: Bob, OperationId: "m", Issuer: "desk/credit", Amount: amount(30)})
	require.NoError(t, err)
	one := sdkmath.OneInt()
	load := func(change func(*types.GenesisState)) error {
		g, err := f.Keeper.ExportGenesis(f.Ctx)
		require.NoError(t, err)
		change(g)
		ctx, _ := f.Ctx.CacheContext()
		require.NoError(t, f.Keeper.Requests.Clear(ctx, nil))
		require.NoError(t, f.Keeper.Operations.Map.Clear(ctx, nil))
		return f.Keeper.InitGenesis(ctx, *g)
	}
	require.NoError(t, load(func(*types.GenesisState) {}))
	pending := func(g *types.GenesisState) *types.Request { return &g.Requests[len(g.Requests)-1] }
	for name, change := range map[string]func(*types.GenesisState){
		"params":        func(g *types.GenesisState) { g.Params.MaxPageSize = 0 },
		"repeated pool": func(g *types.GenesisState) { g.Pools = append(g.Pools, g.Pools[0]) },
		"more cash":     func(g *types.GenesisState) { g.Pools[0].Cash = g.Pools[0].Cash.Add(one) },
		"reserve":       func(g *types.GenesisState) { g.Pools[0].Reserve = one },
		"custody":       func(g *types.GenesisState) { g.Pools[0].Custody = types.CustodyVault("desk/other") },
		"terms":         func(g *types.GenesisState) { g.Pools[0].Terms.ExitDelaySeconds = 0 },
		"more shares":   func(g *types.GenesisState) { g.Shares[0].Amount = g.Shares[0].Amount.Add(one) },
		"another's shares": func(g *types.GenesisState) {
			g.Shares[0].Owner, g.Shares[1].Owner = g.Shares[1].Owner, g.Shares[0].Owner
		},
		"repeated shares":  func(g *types.GenesisState) { g.Shares = append(g.Shares, g.Shares[0]) },
		"exit remaining":   func(g *types.GenesisState) { r := pending(g); r.Remaining = r.Remaining.Sub(one) },
		"exit payable":     func(g *types.GenesisState) { pending(g).Payable = one },
		"exit settled":     func(g *types.GenesisState) { pending(g).State = types.RequestState_REQUEST_STATE_SETTLED },
		"missing request":  func(g *types.GenesisState) { g.Requests = g.Requests[1:] },
		"repeated request": func(g *types.GenesisState) { g.Requests[0] = g.Requests[1] },
		"line principal":   func(g *types.GenesisState) { g.Lines[0].Principal = g.Lines[0].Principal.Sub(one) },
		"line index":       func(g *types.GenesisState) { g.Lines[0].DebtIndex = g.Pools[0].DebtIndex.Add(one) },
		"missing line":     func(g *types.GenesisState) { g.Lines = nil },
		"issuer owes less": func(g *types.GenesisState) {
			g.Issuers[0].Outstanding = amount(29)
			g.Minters[0].Outstanding = amount(29)
		},
		"minter owes less":  func(g *types.GenesisState) { g.Minters[0].Outstanding = amount(29) },
		"another's denom":   func(g *types.GenesisState) { g.Issuers[0].Denom = USD },
		"repeated receipts": func(g *types.GenesisState) { g.Operations = append(g.Operations, g.Operations[0]) },
		"nil amount":        func(g *types.GenesisState) { g.Pools[0].Cash = sdkmath.Int{} },
		"negative debt":     func(g *types.GenesisState) { g.Lines[0].Interest = one.Neg() },
	} {
		require.Error(t, load(change), name)
	}
}

// x/crisis checks the invariant before this module has its genesis.
func TestInvariantBeforeGenesis(t *testing.T) {
	f := Bare(t)
	message, broken := f.Keeper.Invariant(f.Ctx)
	require.False(t, broken, message)

	f = newPool(t, SimpleTerms())
	require.NoError(t, f.Keeper.Params.Remove(f.Ctx))
	_, broken = f.Keeper.Invariant(f.Ctx)
	require.True(t, broken)
}
