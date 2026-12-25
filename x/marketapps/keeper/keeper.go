// Package keeper registers the applications that use the shared markets and
// holds their intents to the rules of the version that issued them. An intent
// belongs to a version through its type, which its principal signed. Everyone
// else trades in the same markets as if this module was not there.
package keeper

import (
	"context"
	"slices"
	"strconv"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/marketapps/types"
	marketexecutionkeeper "github.com/terra-money/core/v2/x/marketexecution/keeper"
	marketexecution "github.com/terra-money/core/v2/x/marketexecution/types"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

// Intents tells what an intent type is.
type Intents interface {
	GetType(ctx sdk.Context, name string, version uint32) (intents.IntentType, error)
}

// Markets tells what a market trades.
type Markets interface {
	Market(ctx sdk.Context, id string) (marketexecution.Market, error)
}

// MarketsOf adapts the keeper of x/marketexecution.
func MarketsOf(k *marketexecutionkeeper.Keeper) Markets { return markets{k} }

type markets struct{ k *marketexecutionkeeper.Keeper }

func (m markets) Market(ctx sdk.Context, id string) (marketexecution.Market, error) {
	found, err := m.k.Markets.Get(ctx, id)
	return found, market.NotFound(err, "market", id)
}

// Contracts tells what code a contract runs now.
type Contracts interface {
	// ContractCode returns false for an account that is not a contract.
	ContractCode(ctx sdk.Context, address sdk.AccAddress) (id uint64, checksum []byte, found bool)
}

// ContractInfos is the part of the wasm keeper that WasmContracts needs.
type ContractInfos interface {
	GetContractInfo(ctx context.Context, address sdk.AccAddress) *wasmtypes.ContractInfo
	GetCodeInfo(ctx context.Context, codeID uint64) *wasmtypes.CodeInfo
}

// WasmContracts adapts x/wasm.
func WasmContracts(wasm ContractInfos) Contracts { return wasmContracts{wasm} }

type wasmContracts struct{ wasm ContractInfos }

func (w wasmContracts) ContractCode(ctx sdk.Context, address sdk.AccAddress) (uint64, []byte, bool) {
	contract := w.wasm.GetContractInfo(ctx, address)
	if contract == nil {
		return 0, nil, false
	}
	code := w.wasm.GetCodeInfo(ctx, contract.CodeID)
	if code == nil {
		return 0, nil, false
	}
	return contract.CodeID, code.CodeHash, true
}

type (
	versionKey = collections.Pair[string, uint32]
	// typeKey is an intent type and its version.
	typeKey = collections.Pair[string, uint32]
)

// Keeper owns the registry.
type Keeper struct {
	authority string
	policy    expected.Policy
	risk      expected.OperationalRisk
	intents   Intents
	markets   Markets
	contracts Contracts

	Schema   collections.Schema
	Params   collections.Item[types.Params]
	Apps     collections.Map[string, types.App]
	Versions collections.Map[versionKey, types.Version]
	Bindings collections.Map[typeKey, types.Binding]
	// OpenIntents remember the version whose rules an intent was opened under.
	OpenIntents collections.Map[string, types.OpenIntent]
}

// NewKeeper wires the keeper. Its guards go around the handlers that
// x/marketexecution registers with x/intents.
func NewKeeper(
	cdc codec.BinaryCodec, store corestore.KVStoreService, policy expected.Policy, risk expected.OperationalRisk,
	intents Intents, markets Markets, contracts Contracts, authority string,
) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	numbered := collections.PairKeyCodec(collections.StringKey, collections.Uint32Key)
	k := &Keeper{
		authority: authority, policy: policy, risk: risk, intents: intents, markets: markets, contracts: contracts,
		Params:      collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Apps:        collections.NewMap(sb, types.AppsKey, "apps", collections.StringKey, codec.CollValue[types.App](cdc)),
		Versions:    collections.NewMap(sb, types.VersionsKey, "versions", numbered, codec.CollValue[types.Version](cdc)),
		Bindings:    collections.NewMap(sb, types.BindingsKey, "bindings", numbered, codec.CollValue[types.Binding](cdc)),
		OpenIntents: collections.NewMap(sb, types.OpenIntentsKey, "open_intents", collections.StringKey, codec.CollValue[types.OpenIntent](cdc)),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

func (k *Keeper) version(ctx context.Context, app string, n uint32) (types.Version, error) {
	v, err := k.Versions.Get(ctx, collections.Join(app, n))
	return v, market.NotFound(err, "version", app+"/"+number(n))
}

// owner returns the app that an intent type belongs to, or nothing. All
// versions of a type belong to one app.
func (k *Keeper) owner(ctx context.Context, intentType string) (app string, err error) {
	err = k.Bindings.Walk(ctx, collections.NewPrefixedPairRange[string, uint32](intentType), func(_ typeKey, b types.Binding) (bool, error) {
		app = b.App
		return true, nil
	})
	return app, err
}

// stopped lists why a version takes no new intents now.
func (k *Keeper) stopped(ctx sdk.Context, v types.Version) ([]string, error) {
	var reasons []string
	if v.Retired {
		reasons = append(reasons, types.ReasonRetired)
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	if !v.Listed && slices.ContainsFunc(v.Release.Limits, func(l types.Limit) bool { return !slices.Contains(params.FixtureDenoms, l.Denom) }) {
		reasons = append(reasons, types.ReasonUnlisted)
	}
	if k.checkCode(ctx, v.Release) != nil {
		reasons = append(reasons, types.ReasonCode)
	}
	return reasons, nil
}

func number(i uint32) string { return strconv.FormatUint(uint64(i), 10) }

func attribute(key, value string) sdk.Attribute { return sdk.NewAttribute(key, value) }

func emit(ctx sdk.Context, event, object string, attributes ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(event, append([]sdk.Attribute{
		attribute(types.AttributeModuleVersion, types.ModuleVersion),
		attribute(types.AttributeObjectID, object),
	}, attributes...)...))
}
