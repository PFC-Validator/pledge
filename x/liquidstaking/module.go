package liquidstaking

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	bankkeeper "github.com/cosmos/cosmos-sdk/x/bank/keeper"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distrkeeper "github.com/cosmos/cosmos-sdk/x/distribution/keeper"
	stakingkeeper "github.com/cosmos/cosmos-sdk/x/staking/keeper"
	"github.com/cosmos/gogoproto/proto"
	"github.com/grpc-ecosystem/grpc-gateway/runtime"
)

type AppModuleBasic struct{}

func (AppModuleBasic) Name() string                                                { return ModuleName }
func (AppModuleBasic) RegisterGRPCGatewayRoutes(client.Context, *runtime.ServeMux) {}
func (AppModuleBasic) RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgStake{}, "pledge/MsgStake", nil)
	c.RegisterConcrete(&MsgSetParams{}, "pledge/MsgSetLiquidStakingParams", nil)
}
func (AppModuleBasic) RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil), &MsgStake{}, &MsgSetParams{})
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
func (AppModuleBasic) DefaultGenesis(c codec.JSONCodec) json.RawMessage {
	return c.MustMarshalJSON(&Params{})
}
func (AppModuleBasic) ValidateGenesis(c codec.JSONCodec, _ client.TxEncodingConfig, b json.RawMessage) error {
	var p Params
	if err := c.UnmarshalJSON(b, &p); err != nil {
		return err
	}
	_, err := validatedTargets(p)
	return err
}

type AppModule struct {
	AppModuleBasic
	key       *storetypes.KVStoreKey
	bank      bankkeeper.Keeper
	staking   *stakingkeeper.Keeper
	distr     distrkeeper.Keeper
	authority string
}

func NewAppModule(key *storetypes.KVStoreKey, bank bankkeeper.Keeper, staking *stakingkeeper.Keeper, distr distrkeeper.Keeper, authority string) AppModule {
	return AppModule{key: key, bank: bank, staking: staking, distr: distr, authority: authority}
}

func (AppModule) IsAppModule()             {}
func (AppModule) IsOnePerModuleType()      {}
func (AppModule) ConsensusVersion() uint64 { return 1 }
func (m AppModule) RegisterServices(c module.Configurator) {
	RegisterMsgServer(c.MsgServer(), m)
	RegisterQueryServer(c.QueryServer(), m)
}

// The bank, staking and distribution modules own the backing and supply.
// This store only needs the frozen roster and the issuance switch.
var paramsKey = []byte{1}

func (m AppModule) params(ctx sdk.Context) (Params, error) {
	raw := ctx.KVStore(m.key).Get(paramsKey)
	var p Params
	if raw == nil {
		return p, errors.New("liquid staking parameters have not been initialized")
	}
	err := p.Unmarshal(raw)
	return p, err
}

func paramsFromTargets(enabled bool, targets []Target) Params {
	p := Params{Enabled: enabled, Targets: make([]ValidatorWeight, len(targets))}
	for i, target := range targets {
		p.Targets[i] = ValidatorWeight{Validator: target.Validator.String(), Weight: target.Weight}
	}
	return p
}

func (m AppModule) saveParams(ctx sdk.Context, p Params) error {
	raw, err := p.Marshal()
	if err != nil {
		return err
	}
	ctx.KVStore(m.key).Set(paramsKey, raw)
	return nil
}

func (m AppModule) InitGenesis(ctx sdk.Context, c codec.JSONCodec, b json.RawMessage) {
	var p Params
	c.MustUnmarshalJSON(b, &p)
	targets, err := validatedTargets(p)
	if err != nil {
		panic(err)
	}
	if err := m.saveParams(ctx, paramsFromTargets(p.Enabled, targets)); err != nil {
		panic(err)
	}
	// A pre-existing denomination must never be rebranded by an upgrade.
	if p.Enabled {
		if err := m.ensureMetadata(ctx); err != nil {
			panic(err)
		}
	}
}

func (m AppModule) ExportGenesis(ctx sdk.Context, c codec.JSONCodec) json.RawMessage {
	p, err := m.params(ctx)
	if err != nil {
		panic(err)
	}
	return c.MustMarshalJSON(&p)
}

func validatedTargets(p Params) ([]Target, error) {
	if len(p.Targets) > MaxTargets || (p.Enabled && len(p.Targets) == 0) {
		return nil, fmt.Errorf("enabled deposits require 1 to %d targets", MaxTargets)
	}
	targets := make([]Target, len(p.Targets))
	for i, t := range p.Targets {
		addr, err := sdk.ValAddressFromBech32(t.Validator)
		if err != nil {
			return nil, err
		}
		if addr.String() != t.Validator || t.Weight == 0 {
			return nil, errors.New("invalid validator address or weight")
		}
		targets[i] = Target{Validator: addr, Weight: t.Weight}
	}
	slices.SortFunc(targets, func(a, b Target) int { return bytes.Compare(a.Validator, b.Validator) })
	for i := 1; i < len(targets); i++ {
		if bytes.Equal(targets[i-1].Validator, targets[i].Validator) {
			return nil, errors.New("duplicate validator")
		}
	}
	return targets, nil
}

func (m AppModule) ensureMetadata(ctx sdk.Context) error {
	want := banktypes.Metadata{
		Description: "Native liquid staking receipt", Base: ReceiptDenom, Display: "xluna",
		Name: "Staked LUNA", Symbol: "xLUNA",
		DenomUnits: []*banktypes.DenomUnit{{Denom: ReceiptDenom}, {Denom: "xluna", Exponent: 6}},
	}
	if prev, ok := m.bank.GetDenomMetaData(ctx, ReceiptDenom); ok {
		if !proto.Equal(&prev, &want) {
			return errors.New("receipt denom already has different bank metadata")
		}
		return nil
	}
	m.bank.SetDenomMetaData(ctx, want)
	return nil
}

func (m AppModule) SetParams(goCtx context.Context, msg *MsgSetParams) (*MsgSetParamsResponse, error) {
	if msg.Authority != m.authority {
		return nil, errors.New("only governance can configure liquid staking")
	}
	targets, err := validatedTargets(msg.Params)
	if err != nil {
		return nil, err
	}
	ctx := sdk.UnwrapSDKContext(goCtx)
	prev, err := m.params(ctx)
	if err != nil {
		return nil, err
	}
	params := paramsFromTargets(msg.Params.Enabled, targets)
	if len(prev.Targets) > 0 && !slices.Equal(prev.Targets, params.Targets) {
		return nil, errors.New("the liquid staking roster and weights are immutable")
	}
	if len(prev.Targets) == 0 && len(targets) > 0 && !m.bank.GetSupply(ctx, ReceiptDenom).IsZero() {
		return nil, errors.New("receipt denom already has a supply")
	}
	if msg.Params.Enabled {
		for _, t := range targets {
			v, err := m.staking.GetValidator(ctx, t.Validator)
			if err != nil {
				return nil, err
			}
			if !v.IsBonded() || v.Jailed || v.InvalidExRate() {
				return nil, fmt.Errorf("validator %s cannot accept stake", t.Validator)
			}
		}
		if err := m.ensureMetadata(ctx); err != nil {
			return nil, err
		}
	}
	if err := m.saveParams(ctx, params); err != nil {
		return nil, err
	}
	return &MsgSetParamsResponse{}, nil
}

func (m AppModule) Stake(goCtx context.Context, msg *MsgStake) (*MsgStakeResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	p, err := m.params(ctx)
	if err != nil {
		return nil, err
	}
	if !p.Enabled {
		return nil, errors.New("liquid staking deposits are disabled")
	}
	depositor, err := sdk.AccAddressFromBech32(msg.Depositor)
	if err != nil {
		return nil, err
	}
	min, ok := math.NewIntFromString(msg.MinShares)
	if !ok {
		return nil, errors.New("invalid minimum shares")
	}
	targets, err := validatedTargets(p)
	if err != nil {
		return nil, err
	}
	keeper, err := NewKeeper(m.bank, m.staking, m.distr, targets)
	if err != nil {
		return nil, err
	}
	minted, err := keeper.Stake(ctx, depositor, msg.Deposit, min, msg.DeadlineHeight)
	if err != nil {
		return nil, err
	}
	return &MsgStakeResponse{MintedShares: minted.String()}, nil
}

func (m AppModule) Params(ctx context.Context, _ *QueryParamsRequest) (*QueryParamsResponse, error) {
	p, err := m.params(sdk.UnwrapSDKContext(ctx))
	if err != nil {
		return nil, err
	}
	return &QueryParamsResponse{Params: p, PoolAddress: authtypes.NewModuleAddress(ModuleName).String()}, nil
}
