// Package keeper identifies assets and values them from committed data.
package keeper

import (
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/marketdata/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

const (
	moduleVersion = "1"
	// VenueSimulated is the provider name of the simulated pools.
	VenueSimulated = "simulated"
)

type versionKey = collections.Pair[string, uint64]

// Keeper owns the registry. It never moves funds.
type Keeper struct {
	oracle    expected.PriceOracle
	rates     map[string]types.RateProvider
	venues    map[string]types.QuoteProvider
	authority string

	Schema         collections.Schema
	Params         collections.Item[types.Params]
	Assets         collections.Map[versionKey, types.Asset]
	Sources        collections.Map[versionKey, types.Source]
	Calendars      collections.Map[versionKey, types.Calendar]
	Halts          collections.Map[string, types.Halt]
	Pins           collections.Map[collections.Pair[string, string], types.Pin]
	SimulatedPools collections.Map[string, types.SimulatedPool]
}

var _ expected.MarketData = (*Keeper)(nil)

// NewKeeper wires the keeper. rates are the committed redemption rates, and
// venues the pools that can be asked for a quote, by the names that sources use.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, oracle expected.PriceOracle, rates map[string]types.RateProvider, venues map[string]types.QuoteProvider, authority string) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	version := collections.PairKeyCodec(collections.StringKey, collections.Uint64Key)
	k := &Keeper{
		oracle: oracle, rates: rates, venues: map[string]types.QuoteProvider{}, authority: authority,
		Params:    collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Assets:    collections.NewMap(sb, types.AssetsKey, "assets", version, codec.CollValue[types.Asset](cdc)),
		Sources:   collections.NewMap(sb, types.SourcesKey, "sources", version, codec.CollValue[types.Source](cdc)),
		Calendars: collections.NewMap(sb, types.CalendarsKey, "calendars", version, codec.CollValue[types.Calendar](cdc)),
		Halts:     collections.NewMap(sb, types.HaltsKey, "halts", collections.StringKey, codec.CollValue[types.Halt](cdc)),
		Pins: collections.NewMap(sb, types.PinsKey, "pins",
			collections.PairKeyCodec(collections.StringKey, collections.StringKey), codec.CollValue[types.Pin](cdc)),
		SimulatedPools: collections.NewMap(sb, types.SimulatedPoolsKey, "simulated_pools", collections.StringKey, codec.CollValue[types.SimulatedPool](cdc)),
	}
	k.venues[VenueSimulated] = simulatedPools{k}
	for name, v := range venues {
		k.venues[name] = v
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

func lookup[K, V any](ctx sdk.Context, m collections.Map[K, V], key K) (V, bool, error) {
	v, err := m.Get(ctx, key)
	if errors.Is(err, collections.ErrNotFound) {
		return v, false, nil
	}
	return v, err == nil, err
}

// get returns one version, or the latest one for version zero.
func get[V any](ctx sdk.Context, m collections.Map[versionKey, V], kind string, ref types.Ref) (V, error) {
	if ref.Version != 0 {
		v, found, err := lookup(ctx, m, collections.Join(ref.Id, ref.Version))
		if err == nil && !found {
			err = errorsmod.Wrapf(pledgeway.ErrNotFound, "%s %.80q version %d", kind, ref.Id, ref.Version)
		}
		return v, err
	}
	v, _, found, err := latest(ctx, m, ref.Id)
	if err == nil && !found {
		err = errorsmod.Wrapf(pledgeway.ErrNotFound, "%s %.80q", kind, ref.Id)
	}
	return v, err
}

func latest[V any](ctx sdk.Context, m collections.Map[versionKey, V], id string) (v V, version uint64, found bool, err error) {
	err = m.Walk(ctx, collections.NewPrefixedPairRange[string, uint64](id).Descending(), func(key versionKey, value V) (bool, error) {
		v, version, found = value, key.K2(), true
		return true, nil
	})
	return v, version, found, err
}

func (k *Keeper) authorize(signer string) error {
	if signer != k.authority {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s changes the registry", k.authority)
	}
	return nil
}

func emit(ctx sdk.Context, name, object string, version uint64, attributes ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(name, append([]sdk.Attribute{
		sdk.NewAttribute("module_version", moduleVersion),
		sdk.NewAttribute("object_id", object),
		sdk.NewAttribute("version", strconv.FormatUint(version, 10)),
	}, attributes...)...))
}
