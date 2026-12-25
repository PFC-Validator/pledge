// Package vaults runs pooled funds with shares, and issuers with ceilings.
package vaults

import (
	"context"
	"encoding/json"

	"cosmossdk.io/core/appmodule"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	"github.com/grpc-ecosystem/grpc-gateway/runtime"

	"github.com/terra-money/core/v2/x/vaults/keeper"
	"github.com/terra-money/core/v2/x/vaults/types"
)

// ConsensusVersion is the version of the stored state.
const ConsensusVersion = 1

var (
	_ module.AppModuleBasic      = AppModuleBasic{}
	_ module.HasGenesis          = AppModule{}
	_ module.HasServices         = AppModule{}
	_ appmodule.AppModule        = AppModule{}
	_ module.HasConsensusVersion = AppModule{}
	_ appmodule.HasEndBlocker    = AppModule{}
)

type AppModuleBasic struct{}

func (AppModuleBasic) Name() string { return types.ModuleName }

func (AppModuleBasic) RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	types.RegisterLegacyAminoCodec(c)
}

func (AppModuleBasic) RegisterInterfaces(r codectypes.InterfaceRegistry) {
	types.RegisterInterfaces(r)
}

func (AppModuleBasic) RegisterGRPCGatewayRoutes(ctx client.Context, mux *runtime.ServeMux) {
	if err := types.RegisterQueryHandlerClient(context.Background(), mux, types.NewQueryClient(ctx)); err != nil {
		panic(err)
	}
}

func (AppModuleBasic) DefaultGenesis(c codec.JSONCodec) json.RawMessage {
	return c.MustMarshalJSON(types.DefaultGenesis())
}

func (AppModuleBasic) ValidateGenesis(c codec.JSONCodec, _ client.TxEncodingConfig, raw json.RawMessage) error {
	var g types.GenesisState
	if err := c.UnmarshalJSON(raw, &g); err != nil {
		return err
	}
	return g.Validate()
}

type AppModule struct {
	AppModuleBasic
	keeper *keeper.Keeper
}

func NewAppModule(k *keeper.Keeper) AppModule { return AppModule{keeper: k} }

func (AppModule) IsAppModule()             {}
func (AppModule) IsOnePerModuleType()      {}
func (AppModule) ConsensusVersion() uint64 { return ConsensusVersion }

func (m AppModule) RegisterServices(c module.Configurator) {
	types.RegisterMsgServer(c.MsgServer(), keeper.NewMsgServerImpl(m.keeper))
	types.RegisterQueryServer(c.QueryServer(), keeper.NewQueryServerImpl(m.keeper))
}

// EndBlock settles the requests that are due.
func (m AppModule) EndBlock(ctx context.Context) error {
	return m.keeper.EndBlocker(sdk.UnwrapSDKContext(ctx))
}

// RegisterInvariants lets x/crisis check the pools against their custody.
func (m AppModule) RegisterInvariants(r sdk.InvariantRegistry) { //nolint:staticcheck // x/crisis still uses it
	r.RegisterRoute(types.ModuleName, "pools", m.keeper.Invariant)
}

func (m AppModule) InitGenesis(ctx sdk.Context, c codec.JSONCodec, raw json.RawMessage) {
	var g types.GenesisState
	c.MustUnmarshalJSON(raw, &g)
	if err := m.keeper.InitGenesis(ctx, g); err != nil {
		panic(err)
	}
}

func (m AppModule) ExportGenesis(ctx sdk.Context, c codec.JSONCodec) json.RawMessage {
	g, err := m.keeper.ExportGenesis(ctx)
	if err != nil {
		panic(err)
	}
	return c.MustMarshalJSON(g)
}
