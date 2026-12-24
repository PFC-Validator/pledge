package keeper_test

import (
	"errors"
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// TestGenesisOfCollectedOrders restores a market in the middle of a search. The
// clearing account has the money by then.
func TestGenesisOfCollectedOrders(t *testing.T) {
	f := newFixture(t)
	bought, sold := f.buy(alice, 10, 100), f.sell(bob, 4, 90)
	f.block()
	s := &types.PriceSearch{}
	price, done, err := f.k.SearchPrice(f.ctx, solver.Addr, venue, 2, s)
	require.NoError(t, err)
	require.True(t, done)
	require.EqualValues(t, 100, price)
	_, err = f.cancel(alice, bought)
	require.ErrorIs(t, err, pledgeway.ErrHeld)
	load := func(change func(*types.GenesisState)) error {
		g, err := f.k.ExportGenesis(f.ctx)
		require.NoError(t, err)
		change(g)
		ctx, _ := f.ctx.CacheContext()
		require.NoError(t, errors.Join(f.k.Uses.Clear(ctx, nil), f.k.Orders.Clear(ctx, nil), f.k.Book.Clear(ctx, nil)))
		return f.k.InitGenesis(ctx, *g)
	}
	require.NoError(t, load(func(*types.GenesisState) {}))
	one := sdkmath.OneInt()
	for name, change := range map[string]func(o *types.Order){
		"less held":       func(o *types.Order) { o.Held = o.Held.Sub(one) },
		"more held":       func(o *types.Order) { o.Held = o.Held.Add(one) },
		"owed for no buy": func(o *types.Order) { o.Owed = one },
		"not collected":   func(o *types.Order) { o.Collected, o.Held = false, sdkmath.ZeroInt() },
		"held for nobody": func(o *types.Order) { o.Collected = false },
		"nil held":        func(o *types.Order) { o.Held = sdkmath.Int{} },
	} {
		require.Error(t, load(func(g *types.GenesisState) { change(&g.Orders[0]) }), name)
	}
	message, broken := f.k.Invariant(f.ctx)
	require.False(t, broken, message)

	res, err := f.k.SettleAt(f.ctx, solver.Addr, venue, 2, price)
	require.NoError(t, err)
	require.False(t, res.More)
	require.EqualValues(t, 4, res.Batch.Lots)
	require.Equal(t, types.OrderState_ORDER_STATE_FILLED, f.get(sold).State)
	require.NoError(t, load(func(*types.GenesisState) {}))
	require.NoError(t, f.k.EndCollected(f.ctx, bought))
	require.Equal(t, types.OrderState_ORDER_STATE_EXPIRED, f.get(bought).State)
	require.True(t, f.get(bought).Held.IsZero())
	require.NoError(t, load(func(*types.GenesisState) {}))
}

func TestGenesisRefusesWhatDoesNotFit(t *testing.T) {
	f := newFixture(t)
	f.buy(alice, 10, 100)
	f.sell(bob, 4, 100)
	f.block()
	_, err := f.settle(1)
	require.NoError(t, err)
	f.sell(bob, 3, 200)
	_, err = f.cancel(carol, pledgeway.HashHex([]byte("later")))
	require.NoError(t, err)
	one := sdkmath.OneInt()
	// The bank, policy, collateral and intents stay. Only this module starts
	// again.
	load := func(change func(*types.GenesisState)) error {
		g, err := f.k.ExportGenesis(f.ctx)
		require.NoError(t, err)
		change(g)
		ctx, _ := f.ctx.CacheContext()
		require.NoError(t, errors.Join(f.k.Uses.Clear(ctx, nil), f.k.Orders.Clear(ctx, nil), f.k.Book.Clear(ctx, nil)))
		return f.k.InitGenesis(ctx, *g)
	}
	require.NoError(t, load(func(*types.GenesisState) {}))
	partial := func(g *types.GenesisState) *types.Order {
		for i := range g.Orders {
			if g.Orders[i].Filled == 4 && g.Orders[i].IsOpen() {
				return &g.Orders[i]
			}
		}
		t.Fatal("no order")
		return nil
	}
	for name, change := range map[string]func(*types.GenesisState){
		"params":          func(g *types.GenesisState) { g.Params.MaxFailures = 0 },
		"repeated market": func(g *types.GenesisState) { g.Markets = append(g.Markets, g.Markets[0]) },
		"no market":       func(g *types.GenesisState) { g.Markets = nil },
		"more batches":    func(g *types.GenesisState) { g.Markets[0].LastBatch = 2 },
		"old sequence":    func(g *types.GenesisState) { g.Markets[0].LastSequence = 1 },
		"order terms":     func(g *types.GenesisState) { partial(g).Terms.Price++ },
		"principal":       func(g *types.GenesisState) { partial(g).Principal = carol.Addr },
		"beneficiary":     func(g *types.GenesisState) { partial(g).Terms.Beneficiary = carol.Addr },
		"less filled":     func(g *types.GenesisState) { partial(g).Filled-- },
		"less spent":      func(g *types.GenesisState) { o := partial(g); o.Spent = o.Spent.Sub(one) },
		"less fee":        func(g *types.GenesisState) { o := partial(g); o.Fee = o.Fee.Sub(one) },
		"closed":          func(g *types.GenesisState) { o := partial(g); o.State, o.ClosedHeight = cancelled, 1 },
		"repeated order":  func(g *types.GenesisState) { g.Orders = append(g.Orders, g.Orders[0]) },
		"missing order":   func(g *types.GenesisState) { g.Orders = g.Orders[1:] },
		"batch fee":       func(g *types.GenesisState) { g.Batches[0].BaseFee = g.Batches[0].BaseFee.Add(one) },
		"batch lots":      func(g *types.GenesisState) { g.Batches[0].Lots++ },
		"missing fill":    func(g *types.GenesisState) { g.Fills = g.Fills[1:] },
		"fill price":      func(g *types.GenesisState) { g.Fills[0].Price++ },
		"repeated fill":   func(g *types.GenesisState) { g.Fills = append(g.Fills, g.Fills[0]) },
		"missing use":     func(g *types.GenesisState) { g.Uses = g.Uses[1:] },
		"repeated use":    func(g *types.GenesisState) { g.Uses = append(g.Uses, g.Uses[0]) },
		"unknown use": func(g *types.GenesisState) {
			g.Uses = append(g.Uses, types.Use{Reservation: "bob/x", IntentId: g.Orders[0].Id})
		},
		"repeated mark":    func(g *types.GenesisState) { g.CancelMarks = append(g.CancelMarks, g.CancelMarks[0]) },
		"mark of no order": func(g *types.GenesisState) { g.CancelMarks[0].OrderId = "x" },
		"nil amount":       func(g *types.GenesisState) { g.Orders[0].Spent = sdkmath.Int{} },
	} {
		require.Error(t, load(change), name)
	}
}
