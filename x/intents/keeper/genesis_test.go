package keeper_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/intents"
	"github.com/terra-money/core/v2/x/intents/keeper"
	"github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

func pageKey(key []byte) *query.PageRequest { return &query.PageRequest{Key: key} }

// lived is a module with an intent in every state.
func lived(t *testing.T) (f *fixture, partly string) {
	f = newFixture(t)
	f.submit(f.doc(fundType, 10))
	filled, cancelled, expired := f.submit(f.doc(fundType, 10)), f.submit(f.doc(claimType, 10)), f.submit(f.doc(partType, 10))
	d := f.doc(partType, 10)
	d.Deadline.Height, d.Executors = 1_000, []string{f.servicer.addr}
	partly = f.submit(d)
	for _, id := range []string{filled, partly, expired} {
		quantity := int64(4)
		if id == filled {
			quantity = 10
		}
		_, err := f.fill(f.servicer, id, "a", quantity)
		require.NoError(t, err)
	}
	require.NoError(t, f.cancel(f.funder, cancelled))
	f.ctx = f.ctx.WithBlockHeight(100)
	require.NoError(t, f.expire(expired))
	return f, partly
}

func TestGenesisRoundTrip(t *testing.T) {
	f, partly := lived(t)
	module := intents.NewAppModule(f.k)
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	raw := module.ExportGenesis(f.ctx, cdc)
	require.NoError(t, module.ValidateGenesis(cdc, nil, raw))
	height := f.ctx.BlockHeight()

	f.boot()
	f.ctx = f.ctx.WithBlockHeight(height)
	module = intents.NewAppModule(f.k)
	module.InitGenesis(f.ctx, cdc, raw)
	require.JSONEq(t, string(raw), string(module.ExportGenesis(f.ctx, cdc)))

	// The open intent resumes: its fill is remembered and the rest is left.
	again, err := f.fill(f.servicer, partly, "a", 4)
	require.NoError(t, err)
	require.True(t, again.Existing)
	require.Zero(t, f.credit())
	f.refuses(pledgeway.ErrInsufficient, true, f.try(f.servicer, partly, "b", 7))
	_, err = f.fill(f.servicer, partly, "b", 6)
	require.NoError(t, err)
	require.Equal(t, int64(1), f.closedCalls(partly))
}

func TestGenesisRefusesInconsistentState(t *testing.T) {
	f, partly := lived(t)
	find := func(g *types.GenesisState, state types.IntentState) *types.Intent {
		for i := range g.Intents {
			if g.Intents[i].State == state {
				return &g.Intents[i]
			}
		}
		t.Fatal("no such intent")
		return nil
	}
	const open, part = types.IntentState_INTENT_STATE_OPEN, types.IntentState_INTENT_STATE_PARTIALLY_FILLED
	const filled, cancelled = types.IntentState_INTENT_STATE_FILLED, types.IntentState_INTENT_STATE_CANCELLED
	for name, corrupt := range map[string]func(*types.GenesisState){
		"params":              func(g *types.GenesisState) { g.Params.MaxPageSize = 0 },
		"type twice":          func(g *types.GenesisState) { g.Types = append(g.Types, g.Types[0]) },
		"type schema":         func(g *types.GenesisState) { g.Types[0].Schema += "x" },
		"type missing":        func(g *types.GenesisState) { g.Types = g.Types[1:] },
		"type rule":           func(g *types.GenesisState) { g.Types[0].FillRule = 0 },
		"type publisher":      func(g *types.GenesisState) { g.Types[0].Publisher = "" },
		"type handler":        func(g *types.GenesisState) { g.Types[0].Handler = "missing" },
		"intent twice":        func(g *types.GenesisState) { g.Intents = append(g.Intents, g.Intents[0]) },
		"intent terms":        func(g *types.GenesisState) { g.Intents[0].Doc.Payload = []byte("x") },
		"intent ID":           func(g *types.GenesisState) { g.Intents[0].Id = pledgeway.HashHex(nil) },
		"refilled":            func(g *types.GenesisState) { find(g, part).Remaining = sdkmath.NewInt(10) },
		"no remaining":        func(g *types.GenesisState) { find(g, part).Remaining = sdkmath.Int{} },
		"reopened":            func(g *types.GenesisState) { i := find(g, filled); i.State, i.ClosedHeight = open, 0 },
		"cancelled reopened":  func(g *types.GenesisState) { find(g, cancelled).State = open },
		"open called partial": func(g *types.GenesisState) { find(g, open).State = part },
		"open called filled":  func(g *types.GenesisState) { find(g, open).State = filled },
		"no state":            func(g *types.GenesisState) { find(g, open).State = 0 },
		"open but closed":     func(g *types.GenesisState) { find(g, open).ClosedHeight = 20 },
		"closed too early":    func(g *types.GenesisState) { find(g, cancelled).ClosedHeight = 1 },
		"fill twice":          func(g *types.GenesisState) { g.Fills = append(g.Fills, g.Fills[0]) },
		"fill lost":           func(g *types.GenesisState) { g.Fills = g.Fills[1:] },
		"fill without intent": func(g *types.GenesisState) { g.Fills[0].IntentId = pledgeway.HashHex(nil) },
		"fill too large":      func(g *types.GenesisState) { g.Fills[0].Quantity = sdkmath.NewInt(11) },
		"fill negative":       func(g *types.GenesisState) { g.Fills[0].Quantity = sdkmath.NewInt(-1) },
		"fill too early":      func(g *types.GenesisState) { g.Fills[0].Height = 9 },
		"fill executor": func(g *types.GenesisState) {
			for i := range g.Fills {
				if g.Fills[i].IntentId == partly {
					g.Fills[i].Executor = f.stranger.addr
				}
			}
		},
		"nonce lost":    func(g *types.GenesisState) { g.Nonces = g.Nonces[1:] },
		"nonce twice":   func(g *types.GenesisState) { g.Nonces[0] = g.Nonces[1] },
		"nonce renamed": func(g *types.GenesisState) { g.Nonces[0].Nonce = "free" },
	} {
		t.Run(name, func(t *testing.T) {
			g, err := f.k.ExportGenesis(f.ctx)
			require.NoError(t, err)
			corrupt(g)
			fresh := newFixture(t)
			fresh.boot()
			require.Error(t, fresh.k.InitGenesis(fresh.ctx, *g))
		})
	}
}

func TestGenesisNeedsTheHandlers(t *testing.T) {
	f, _ := lived(t)
	g, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContextWithKeys(map[string]*storetypes.KVStoreKey{types.StoreKey: key}, nil, nil)
	bare := keeper.NewKeeper(codec.NewProtoCodec(codectypes.NewInterfaceRegistry()), runtime.NewKVStoreService(key), owners{}, authority)
	require.ErrorIs(t, bare.InitGenesis(ctx, *g), pledgeway.ErrNotAllowed)
}
