// Package keeper implements mandates: bounded authority that a principal
// lends to a delegate. An intent the delegate signs is tied to its mandate
// here. When it is filled, every payment is checked and charged again at the
// moment the paying module asks x/policy for permission.
package keeper

import (
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/agents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type pairKey = collections.Pair[string, string]

// Keeper owns the mandates. It holds no funds and grants nothing itself.
type Keeper struct {
	authority string
	intents   types.Intents
	// guarded names the intent handlers that check mandates. It is written
	// while the application is built and only read after.
	guarded map[string]bool

	Schema collections.Schema
	Params collections.Item[types.Params]
	// Administrators maps a principal to its administrator.
	Administrators collections.Map[string, string]
	Mandates       collections.Map[string, types.Mandate]
	Versions       collections.Map[collections.Pair[string, uint64], types.MandateVersion]
	// Usages are keyed by mandate and denom.
	Usages collections.Map[pairKey, types.Usage]
	// Delegations are keyed by intent.
	Delegations collections.Map[string, types.Delegation]
	// RemotePayments are keyed by operation.
	RemotePayments collections.Map[string, types.RemotePayment]
	ByPrincipal    collections.KeySet[pairKey]
	ByDelegate     collections.KeySet[pairKey]
}

// NewKeeper wires the keeper. It needs SetIntents before it can be used.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, authority string) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	pair := collections.PairKeyCodec(collections.StringKey, collections.StringKey)
	k := &Keeper{
		authority:      authority,
		guarded:        map[string]bool{},
		Params:         collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Administrators: collections.NewMap(sb, types.AdministratorsKey, "administrators", collections.StringKey, collections.StringValue),
		Mandates:       collections.NewMap(sb, types.MandatesKey, "mandates", collections.StringKey, codec.CollValue[types.Mandate](cdc)),
		Versions: collections.NewMap(sb, types.VersionsKey, "versions",
			collections.PairKeyCodec(collections.StringKey, collections.Uint64Key), codec.CollValue[types.MandateVersion](cdc)),
		Usages:         collections.NewMap(sb, types.UsagesKey, "usages", pair, codec.CollValue[types.Usage](cdc)),
		Delegations:    collections.NewMap(sb, types.DelegationsKey, "delegations", collections.StringKey, codec.CollValue[types.Delegation](cdc)),
		RemotePayments: collections.NewMap(sb, types.RemotePaymentsKey, "remote_payments", collections.StringKey, codec.CollValue[types.RemotePayment](cdc)),
		ByPrincipal:    collections.NewKeySet(sb, types.ByPrincipalKey, "by_principal", pair),
		ByDelegate:     collections.NewKeySet(sb, types.ByDelegateKey, "by_delegate", pair),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// SetIntents connects x/intents, whose handlers this keeper guards.
func (k *Keeper) SetIntents(intents types.Intents) { k.intents = intents }

// GetMandate returns a mandate, or pledgeway.ErrNotFound.
func (k *Keeper) GetMandate(ctx sdk.Context, id string) (types.Mandate, error) {
	m, err := k.Mandates.Get(ctx, id)
	return m, notFound(err, "mandate %.80q", id)
}

// delegation returns false for an intent the principal signed.
func (k *Keeper) delegation(ctx sdk.Context, intent string) (types.Delegation, bool, error) {
	d, err := k.Delegations.Get(ctx, intent)
	if errors.Is(err, collections.ErrNotFound) {
		return d, false, nil
	}
	return d, err == nil, err
}

// DelegateOf returns who signed an intent in the principal's place, or an
// empty string when the principal did.
func (k *Keeper) DelegateOf(ctx sdk.Context, intent string) (string, error) {
	d, found, err := k.delegation(ctx, intent)
	if err != nil || !found {
		return "", err
	}
	m, err := k.GetMandate(ctx, d.MandateId)
	return m.Terms.Delegate, err
}

// usage returns zeros for an asset that was not used yet.
func (k *Keeper) usage(ctx sdk.Context, mandate, denom string) (types.Usage, error) {
	u, err := k.Usages.Get(ctx, collections.Join(mandate, denom))
	if errors.Is(err, collections.ErrNotFound) {
		return types.Usage{MandateId: mandate, Denom: denom, Spent: sdkmath.ZeroInt(), Reserved: sdkmath.ZeroInt()}, nil
	}
	return u, err
}

// change moves an intent's part and its mandate's total together.
func (k *Keeper) change(ctx sdk.Context, d types.Delegation, spent, reserved sdkmath.Int) (types.Usage, error) {
	u, err := k.usage(ctx, d.MandateId, d.Denom)
	if err != nil {
		return u, err
	}
	d.Spent, d.Reserved = d.Spent.Add(spent), d.Reserved.Add(reserved)
	u.Spent, u.Reserved = u.Spent.Add(spent), u.Reserved.Add(reserved)
	if d.Spent.IsNegative() || d.Reserved.IsNegative() || u.Spent.IsNegative() || u.Reserved.IsNegative() {
		return u, errorsmod.Wrapf(pledgeway.ErrInsufficient, "intent %s has %s reserved and %s spent", d.IntentId, d.Reserved.Sub(reserved), d.Spent.Sub(spent))
	}
	if err := k.Delegations.Set(ctx, d.IntentId, d); err != nil {
		return u, err
	}
	return u, k.Usages.Set(ctx, collections.Join(u.MandateId, u.Denom), u)
}

func notFound(err error, format string, args ...any) error {
	if errors.Is(err, collections.ErrNotFound) {
		return errorsmod.Wrapf(pledgeway.ErrNotFound, format, args...)
	}
	return err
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

func emit(ctx sdk.Context, event, object string, attributes ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(event, append([]sdk.Attribute{
		sdk.NewAttribute(types.AttributeModuleVersion, types.ModuleVersion),
		sdk.NewAttribute(types.AttributeObjectID, object),
	}, attributes...)...))
}

// emitUsage reports a change of a mandate's usage and the totals after it.
func emitUsage(ctx sdk.Context, event, intent string, amount sdkmath.Int, u types.Usage, attributes ...sdk.Attribute) {
	emit(ctx, event, u.MandateId, append([]sdk.Attribute{
		sdk.NewAttribute(types.AttributeIntent, intent),
		sdk.NewAttribute(types.AttributeDenom, u.Denom),
		sdk.NewAttribute(types.AttributeAmount, amount.String()),
		sdk.NewAttribute(types.AttributeSpent, u.Spent.String()),
		sdk.NewAttribute(types.AttributeReserved, u.Reserved.String()),
	}, attributes...)...)
}

func versionString(v uint64) string { return strconv.FormatUint(v, 10) }
