// Package keeper prices the effects of other modules, collects the fees, and
// keeps the public calculation of how the collected revenue is earmarked.
package keeper

import (
	"context"
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"
	distrkeeper "github.com/cosmos/cosmos-sdk/x/distribution/keeper"

	"github.com/terra-money/core/v2/x/fees/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

const moduleVersion = "1"

type (
	pairKey   = collections.Pair[string, string]
	tripleKey = collections.Triple[string, string, string]
	awardKey  = collections.Triple[uint64, string, int32]
	periodKey = collections.Pair[string, uint64]
)

// Keeper owns the schedules, the receipts, the reserved fees and the
// allocation register.
type Keeper struct {
	bank      expected.Bank
	pool      types.CommunityPool
	authority string
	// collectors are the modules whose code asks for fees.
	collectors map[string]bool

	Schema       collections.Schema
	Params       collections.Item[types.Params]
	Schedules    collections.Map[uint64, types.Schedule]
	LastRevision collections.Item[uint64]
	Receipts     collections.Map[tripleKey, types.Receipt] // by module, operation and fill
	Series       collections.Map[pairKey, types.Series]    // by module and operation
	Reservations collections.Map[pairKey, types.Reservation]
	// Held is the sum of the reservations by denom.
	Held collections.Map[string, sdkmath.Int]

	Calendar   collections.Item[types.Calendar]
	Policies   collections.Map[uint64, types.AllocationPolicy]
	LastPolicy collections.Item[uint64]
	Pauses     collections.Map[int64, bool]
	Closes     collections.Map[uint64, types.Close]
	Awards     collections.Map[awardKey, types.Award] // by period, denom and leg
	OpenAwards collections.Map[string, sdkmath.Int]   // by denom
	Drifts     collections.Map[awardKey, types.Drift] // by revision, denom and leg
	Credits    collections.Map[periodKey, sdkmath.Int]
	Releases   collections.Map[periodKey, sdkmath.Int]
	Operations pledgeway.Operations
}

// NewKeeper wires the keeper. The application has a module account with the
// module's name and no permissions.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, bank expected.Bank, pool types.CommunityPool, authority string) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	pair := collections.PairKeyCodec(collections.StringKey, collections.StringKey)
	award := collections.TripleKeyCodec(collections.Uint64Key, collections.StringKey, collections.Int32Key)
	period := collections.PairKeyCodec(collections.StringKey, collections.Uint64Key)
	k := &Keeper{
		bank: bank, pool: pool, authority: authority, collectors: map[string]bool{},
		Params:       collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Schedules:    collections.NewMap(sb, types.SchedulesKey, "schedules", collections.Uint64Key, codec.CollValue[types.Schedule](cdc)),
		LastRevision: collections.NewItem(sb, types.LastRevisionKey, "last_revision", collections.Uint64Value),
		Receipts: collections.NewMap(sb, types.ReceiptsKey, "receipts",
			collections.TripleKeyCodec(collections.StringKey, collections.StringKey, collections.StringKey), codec.CollValue[types.Receipt](cdc)),
		Series:       collections.NewMap(sb, types.SeriesKey, "series", pair, codec.CollValue[types.Series](cdc)),
		Reservations: collections.NewMap(sb, types.ReservationsKey, "reservations", pair, codec.CollValue[types.Reservation](cdc)),
		Held:         collections.NewMap(sb, types.HeldKey, "held", collections.StringKey, sdk.IntValue),
		Calendar:     collections.NewItem(sb, types.CalendarKey, "calendar", codec.CollValue[types.Calendar](cdc)),
		Policies:     collections.NewMap(sb, types.PoliciesKey, "policies", collections.Uint64Key, codec.CollValue[types.AllocationPolicy](cdc)),
		LastPolicy:   collections.NewItem(sb, types.LastPolicyKey, "last_policy", collections.Uint64Value),
		Pauses:       collections.NewMap(sb, types.PausesKey, "pauses", collections.Int64Key, collections.BoolValue),
		Closes:       collections.NewMap(sb, types.ClosesKey, "closes", collections.Uint64Key, codec.CollValue[types.Close](cdc)),
		Awards:       collections.NewMap(sb, types.AwardsKey, "awards", award, codec.CollValue[types.Award](cdc)),
		OpenAwards:   collections.NewMap(sb, types.OpenAwardsKey, "open_awards", collections.StringKey, sdk.IntValue),
		Drifts:       collections.NewMap(sb, types.DriftsKey, "drifts", award, codec.CollValue[types.Drift](cdc)),
		Credits:      collections.NewMap(sb, types.CreditsKey, "credits", period, sdk.IntValue),
		Releases:     collections.NewMap(sb, types.ReleasesKey, "releases", period, sdk.IntValue),
		Operations:   pledgeway.NewOperations(sb, types.OperationsKey, cdc),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// Distribution is the community pool of x/distribution.
type Distribution struct{ Keeper *distrkeeper.Keeper }

// Balance reads the pool's ledger and not the account that backs it.
func (d Distribution) Balance(ctx context.Context, denom string) (sdkmath.LegacyDec, error) {
	pool, err := d.Keeper.FeePool.Get(ctx)
	return pool.CommunityPool.AmountOf(denom), err
}

func (d Distribution) FundCommunityPool(ctx context.Context, amount sdk.Coins, sender sdk.AccAddress) error {
	return d.Keeper.FundCommunityPool(ctx, amount, sender)
}

func find[K, V any](ctx sdk.Context, m collections.Map[K, V], key K) (V, bool, error) {
	v, err := m.Get(ctx, key)
	if errors.Is(err, collections.ErrNotFound) {
		return v, false, nil
	}
	return v, err == nil, err
}

// amount returns a stored sum, or zero.
func amount[K any](ctx sdk.Context, m collections.Map[K, sdkmath.Int], key K) (sdkmath.Int, error) {
	v, ok, err := find(ctx, m, key)
	if !ok {
		v = sdkmath.ZeroInt()
	}
	return v, err
}

// add changes a stored sum and removes one that becomes zero.
func add[K any](ctx sdk.Context, m collections.Map[K, sdkmath.Int], key K, by sdkmath.Int) error {
	v, err := amount(ctx, m, key)
	if err != nil {
		return err
	}
	if v = v.Add(by); v.IsZero() {
		return m.Remove(ctx, key)
	}
	return m.Set(ctx, key, v)
}

// item returns a stored item, or its zero value.
func item[V any](ctx sdk.Context, i collections.Item[V]) (V, bool, error) {
	v, err := i.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return v, false, nil
	}
	return v, err == nil, err
}

// atomically keeps the writes and events of do only when it succeeds, so a
// caller that carries on after an error commits nothing of it.
func atomically(ctx sdk.Context, do func(sdk.Context) error) error {
	cached, write := ctx.CacheContext()
	if err := do(cached); err != nil {
		return err
	}
	write()
	return nil
}

func (k *Keeper) authorize(signer string) error {
	if signer != k.authority {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s decides on fees", k.authority)
	}
	return nil
}

func emit(ctx sdk.Context, name, object string, attributes ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(name, append([]sdk.Attribute{
		sdk.NewAttribute("module_version", moduleVersion),
		sdk.NewAttribute("object_id", object),
	}, attributes...)...))
}

func text(name, value string) sdk.Attribute { return sdk.NewAttribute(name, value) }

func number[N int64 | uint64](name string, n N) sdk.Attribute {
	return sdk.NewAttribute(name, decimal(n))
}

func decimal[N int64 | uint64](n N) string { return strconv.FormatInt(int64(n), 10) }
