package keeper_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	"github.com/cosmos/cosmos-sdk/codec/address"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	txsigning "github.com/cosmos/cosmos-sdk/x/tx/signing"

	"github.com/terra-money/core/v2/x/operationalrisk/types"
)

// busy is a state with something of every kind in it.
func busy(t *testing.T) *fixture {
	f := newFixture(t)
	v := watched()
	v.Triggers = append(v.Triggers, budgetTrigger(9_000, 0))
	f.register(v)
	f.observe(observation(gap, 1, f.now(), 100))
	f.observe(observation(gap, 2, f.now(), 0))
	f.reconcile("books", 0)
	id := f.request(normal, "books")
	f.approve(id, rec1, rec2)
	f.advance(10)
	f.NoError(f.finalize(id))
	f.NoError(f.settle(f.app, request(pay, "paid", 1_000), false))
	_, _, err := f.app.ReserveRisk(f.ctx, async("remote", "leg", 8_000))
	f.NoError(err)
	f.guard(restricted)
	f.reconcile("books", 1)
	f.approve(f.request(normal, "books"), rec1)
	looser := v
	looser.Budgets = []types.Budget{rolling(outflow, usd, 20_000, 20, 5)}
	f.approveVersion(vault, f.update(looser).Commitment, rec1)
	return f
}

func TestGenesisRefusesInconsistentState(t *testing.T) {
	f := busy(t)
	good, err := f.k.ExportGenesis(f.ctx)
	f.NoError(err)
	f.NoError(good.Validate())
	f.NotEmpty(good.Reached)
	f.NotEmpty(good.Due)

	for name, change := range map[string]func(*types.GenesisState){
		"scope twice":            func(g *types.GenesisState) { g.Scopes = append(g.Scopes, g.Scopes[0]) },
		"no version":             func(g *types.GenesisState) { g.Versions = nil },
		"state without incident": func(g *types.GenesisState) { g.Scopes[0].State = halted },
		"quietly recovered":      func(g *types.GenesisState) { g.Scopes[0].State = normal },
		"forgotten incident":     func(g *types.GenesisState) { g.Scopes[0].ActiveIncidents = nil },
		"cleared by nothing":     func(g *types.GenesisState) { g.Incidents[0].Recovery = 9 },
		"incident removed":       func(g *types.GenesisState) { g.Incidents = g.Incidents[:1] },
		"incident ID reused":     func(g *types.GenesisState) { g.NextIncidentId = 2 },
		"recovery ID reused":     func(g *types.GenesisState) { g.NextRecoveryId = 2 },
		"recovery forgotten":     func(g *types.GenesisState) { g.Scopes[0].PendingRecovery = 0 },
		"stranger approved":      func(g *types.GenesisState) { g.Recoveries[1].Approvals[0].Member = stranger },
		"approved twice": func(g *types.GenesisState) {
			g.Recoveries[1].Approvals = append(g.Recoveries[1].Approvals, g.Recoveries[1].Approvals[0])
		},
		"reservation released":     func(g *types.GenesisState) { g.Usages[0].Reserved = sdkmath.ZeroInt() },
		"usage dropped":            func(g *types.GenesisState) { g.Usages = nil },
		"usage in another window":  func(g *types.GenesisState) { g.Usages[0].Window = 10 },
		"negative usage":           func(g *types.GenesisState) { g.Usages[0].Buckets[0].Used = sdkmath.NewInt(-1) },
		"reservation miscounted":   func(g *types.GenesisState) { g.Scopes[0].OpenReservations = 0 },
		"operation twice":          func(g *types.GenesisState) { g.Operations = append(g.Operations, g.Operations[0]) },
		"digest cut":               func(g *types.GenesisState) { g.Operations[0].Digest = g.Operations[0].Digest[:8] },
		"observation rewritten":    func(g *types.GenesisState) { g.SignalRecords[1].Observation.Value = sdkmath.NewInt(7) },
		"observation dropped":      func(g *types.GenesisState) { g.SignalRecords = g.SignalRecords[:1] },
		"stream dropped":           func(g *types.GenesisState) { g.Streams = nil },
		"waiting version swapped":  func(g *types.GenesisState) { g.PendingVersions[0].Next.Budgets[0].Capacity = sdkmath.NewInt(1 << 40) },
		"loosening not disclosed":  func(g *types.GenesisState) { g.PendingVersions[0].Loosens = nil },
		"unknown trigger marked":   func(g *types.GenesisState) { g.Reached[0].Trigger = "none" },
		"due for an unknown scope": func(g *types.GenesisState) { g.Due[0].Scope = "vault/acme/none" },
		"from the future": func(g *types.GenesisState) {
			g.Recoveries[1].RequestedHeight, g.Recoveries[1].EarliestHeight = 121, 122
		},
		"another chain":       func(g *types.GenesisState) { g.Scopes[0].ChainId = "Pledgeway-2" },
		"unusable parameters": func(g *types.GenesisState) { g.Params.MaxPageSize = 0 },
	} {
		g, err := f.k.ExportGenesis(f.ctx)
		f.NoError(err)
		change(g)
		next := emptyFixture(t)
		next.ctx = next.ctx.WithBlockHeight(f.ctx.BlockHeight()).WithBlockTime(f.ctx.BlockTime())
		f.Error(next.k.InitGenesis(next.ctx, *g), name)
		_, err = next.k.Params.Get(next.ctx)
		f.Error(err, "%s: nothing may be written before the state is refused", name)
	}
}

func TestGenesisContinues(t *testing.T) {
	f := busy(t)
	f.restart()
	f.advance(1)
	f.Len(f.incidents(), 3, "the marked budget trigger is recorded after the restart")
	_, _, err := f.app.CommitRisk(f.ctx, settlement("remote", 0))
	f.NoError(err)
	_, _, err = f.app.ReserveRisk(f.ctx, async("remote-2", "leg", 1))
	f.Error(err)
	f.Equal(int64(1_000), f.budget().Remaining.Int64())
}

func TestTripSurvivesALaterRollback(t *testing.T) {
	f := newFixture(t)
	f.register(watched())
	paid := f.total(f.ctx)
	tx, write := f.ctx.CacheContext()
	_, err := f.msg.SubmitSignal(tx, &types.MsgSubmitSignal{Producer: producer, Scope: vault, Observation: observation(gap, 1, f.now(), 100)})
	f.NoError(err)
	write()
	f.Error(f.settle(f.app, request(pay, "x", 1), true))
	_, own := f.state(vault)
	f.Equal(exitOnly, own)
	f.Equal(paid, f.total(f.ctx))
}

func TestMessagesNameTheirSigners(t *testing.T) {
	registry, err := codectypes.NewInterfaceRegistryWithOptions(codectypes.InterfaceRegistryOptions{
		ProtoFiles: proto.HybridResolver,
		SigningOptions: txsigning.Options{
			AddressCodec:          address.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix()),
			ValidatorAddressCodec: address.NewBech32Codec(sdk.GetConfig().GetBech32ValidatorAddrPrefix()),
		},
	})
	require.NoError(t, err)
	types.RegisterInterfaces(registry)
	require.NoError(t, msgservice.ValidateProtoAnnotations(proto.HybridResolver))
	cdc := codec.NewProtoCodec(registry)
	signers, _, err := cdc.GetMsgV1Signers(&types.MsgRegisterScope{Owner: owner, NamespaceOwner: nsOwner, Version: vaultVersion()})
	require.NoError(t, err)
	require.Len(t, signers, 2)
	signers, _, err = cdc.GetMsgV1Signers(&types.MsgTrip{Signer: guardian, Scope: vault})
	require.NoError(t, err)
	require.Equal(t, guardian, sdk.AccAddress(signers[0]).String())
}
