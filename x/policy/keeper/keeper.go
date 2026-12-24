// Package keeper decides whether an outbound action may run and charges it to
// the budgets of the scopes that apply.
package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/policy/types"
)

// Keeper owns namespaces, rules, restrictions, budgets and wallet feeds.
type Keeper struct {
	authority string
	feeds     types.WalletFeeds

	Schema     collections.Schema
	Params     collections.Item[types.Params]
	Namespaces collections.Map[string, types.Namespace]
	// Claims names the owner of each object, by its scope.
	Claims collections.Map[string, types.ScopeClaim]
	// Rules keeps every version. RulesVersions names each scope's current one.
	Rules          collections.Map[collections.Pair[string, uint64], types.Rules]
	RulesVersions  collections.Map[string, uint64]
	Pauses         collections.Map[collections.Pair[string, string], types.Pause]
	BlockedWallets collections.Map[blockedWalletKey, types.BlockedWallet]
	Beneficiaries  collections.Map[collections.Pair[string, string], types.Beneficiary]
	Changes        collections.Map[uint64, types.PendingChange]
	NextChange     collections.Item[uint64]
	Feeds          collections.Map[string, types.Feed]
	FeedEntries    collections.Map[collections.Pair[string, string], types.FeedEntry]
	// Budgets are keyed by scope and denom. A budget without an entry has not
	// been used and is full.
	Budgets collections.Map[collections.Pair[string, string], types.BudgetState]
	Holds   collections.Map[string, types.BudgetHold]
}

var _ expected.Policy = (*Keeper)(nil)

// NewKeeper wires the keeper to the wallet feeds it stores itself.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, authority string) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	pair := collections.PairKeyCodec(collections.StringKey, collections.StringKey)
	k := &Keeper{
		authority:     authority,
		Params:        collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Namespaces:    collections.NewMap(sb, types.NamespacesKey, "namespaces", collections.StringKey, codec.CollValue[types.Namespace](cdc)),
		Claims:        collections.NewMap(sb, types.ScopeClaimsKey, "scope_claims", collections.StringKey, codec.CollValue[types.ScopeClaim](cdc)),
		Rules:         collections.NewMap(sb, types.RulesKey, "rules", collections.PairKeyCodec(collections.StringKey, collections.Uint64Key), codec.CollValue[types.Rules](cdc)),
		RulesVersions: collections.NewMap(sb, types.RulesVersionsKey, "rules_versions", collections.StringKey, collections.Uint64Value),
		Pauses:        collections.NewMap(sb, types.PausesKey, "pauses", pair, codec.CollValue[types.Pause](cdc)),
		BlockedWallets: collections.NewMap(sb, types.BlockedWalletsKey, "blocked_wallets",
			collections.TripleKeyCodec(collections.StringKey, collections.StringKey, collections.Int32Key), codec.CollValue[types.BlockedWallet](cdc)),
		Beneficiaries: collections.NewMap(sb, types.BeneficiariesKey, "beneficiaries", pair, codec.CollValue[types.Beneficiary](cdc)),
		Changes:       collections.NewMap(sb, types.ChangesKey, "changes", collections.Uint64Key, codec.CollValue[types.PendingChange](cdc)),
		NextChange:    collections.NewItem(sb, types.NextChangeKey, "next_change", collections.Uint64Value),
		Feeds:         collections.NewMap(sb, types.FeedsKey, "feeds", collections.StringKey, codec.CollValue[types.Feed](cdc)),
		FeedEntries:   collections.NewMap(sb, types.FeedEntriesKey, "feed_entries", pair, codec.CollValue[types.FeedEntry](cdc)),
		Budgets:       collections.NewMap(sb, types.BudgetsKey, "budgets", pair, codec.CollValue[types.BudgetState](cdc)),
		Holds:         collections.NewMap(sb, types.HoldsKey, "holds", collections.StringKey, codec.CollValue[types.BudgetHold](cdc)),
	}
	k.feeds = storedFeeds{k}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// SetWalletFeeds replaces where wallets are looked up.
func (k *Keeper) SetWalletFeeds(feeds types.WalletFeeds) { k.feeds = feeds }

// WalletFeeds returns what looks wallets up now, so that a replacement can
// fall back to it.
func (k *Keeper) WalletFeeds() types.WalletFeeds { return k.feeds }

// NamespaceOwner returns the owner, or pledgeway.ErrNotFound.
func (k *Keeper) NamespaceOwner(ctx sdk.Context, namespace string) (sdk.AccAddress, error) {
	n, err := k.namespace(ctx, namespace)
	if err != nil {
		return nil, err
	}
	return sdk.AccAddressFromBech32(n.Owner)
}

// ClaimScope records who owns a new object. A second claim is refused, even
// by the same owner, because an object is created once.
func (k *Keeper) ClaimScope(ctx sdk.Context, scope string, owner sdk.AccAddress) error {
	claim := types.ScopeClaim{Scope: scope, Owner: owner.String(), Height: ctx.BlockHeight()}
	if err := claim.Validate(); err != nil {
		return err
	}
	if _, err := k.namespace(ctx, pledgeway.Namespace(scope)); err != nil {
		return err
	}
	if claimed, err := k.Claims.Has(ctx, scope); err != nil {
		return err
	} else if claimed {
		return errorsmod.Wrapf(pledgeway.ErrConflict, "%s already has an owner", scope)
	}
	return k.Claims.Set(ctx, scope, claim)
}

// scopeOwner returns who may write a scope's first rules: governance for the
// chain, the owner of a namespace, or the owner of an object. A namespace's
// owner gets no say in an object that is someone else's.
func (k *Keeper) scopeOwner(ctx sdk.Context, scope string) (string, error) {
	if scope == pledgeway.ChainScope {
		return k.authority, nil
	}
	if pledgeway.Namespace(scope) != scope {
		claim, err := k.Claims.Get(ctx, scope)
		return claim.Owner, notFound(err, "object %.80q", scope)
	}
	n, err := k.namespace(ctx, scope)
	return n.Owner, err
}

func (k *Keeper) namespace(ctx sdk.Context, name string) (types.Namespace, error) {
	n, err := k.Namespaces.Get(ctx, name)
	return n, notFound(err, "namespace %.80q", name)
}

// rules returns a scope's current rules.
func (k *Keeper) rules(ctx sdk.Context, scope string) (types.Rules, error) {
	version, err := k.RulesVersions.Get(ctx, scope)
	if err != nil {
		return types.Rules{}, notFound(err, "rules for %.80q", scope)
	}
	return k.Rules.Get(ctx, collections.Join(scope, version))
}

// find returns the zero value and false for a missing entry.
func find[K, V any](ctx sdk.Context, m collections.Map[K, V], key K) (V, bool, error) {
	v, err := m.Get(ctx, key)
	if errors.Is(err, collections.ErrNotFound) {
		return v, false, nil
	}
	return v, err == nil, err
}

// notFound turns a missing entry into the shared error.
func notFound(err error, format string, args ...any) error {
	if errors.Is(err, collections.ErrNotFound) {
		return errorsmod.Wrapf(pledgeway.ErrNotFound, format, args...)
	}
	return err
}
