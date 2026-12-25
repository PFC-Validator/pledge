// Package keeper implements signed instructions: published types, accepted
// intents, and the fills that registered handlers perform.
package keeper

import (
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

type (
	// typeKey is the namespace, the full name and the version, so that one
	// namespace can be paged.
	typeKey = collections.Pair[string, collections.Pair[string, uint32]]
	pairKey = collections.Pair[string, string]
)

// Keeper owns the module state. It holds no funds: handlers move them.
type Keeper struct {
	authority string
	policy    expected.Policy
	// handlers is written while the application is built and only read after.
	handlers map[string]expected.IntentHandler

	Schema  collections.Schema
	Params  collections.Item[types.Params]
	Types   collections.Map[typeKey, types.IntentType]
	Intents collections.Map[string, types.Intent]
	// Fills are keyed by intent ID and fill ID.
	Fills collections.Map[pairKey, types.Fill]
	// Nonces maps a principal and nonce to the intent that used it, for ever.
	// Every intent has one, so it is also the index by principal.
	Nonces collections.Map[pairKey, string]
}

// NewKeeper wires the keeper.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, policy expected.Policy, authority string) *Keeper {
	k := &Keeper{authority: authority, policy: policy, handlers: map[string]expected.IntentHandler{}}
	sb := collections.NewSchemaBuilder(store)
	pair := collections.PairKeyCodec(collections.StringKey, collections.StringKey)
	k.Params = collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc))
	k.Types = collections.NewMap(sb, types.TypesKey, "types",
		collections.PairKeyCodec(collections.StringKey, collections.PairKeyCodec(collections.StringKey, collections.Uint32Key)),
		codec.CollValue[types.IntentType](cdc))
	k.Intents = collections.NewMap(sb, types.IntentsKey, "intents", collections.StringKey, codec.CollValue[types.Intent](cdc))
	k.Fills = collections.NewMap(sb, types.FillsKey, "fills", pair, codec.CollValue[types.Fill](cdc))
	k.Nonces = collections.NewMap(sb, types.NoncesKey, "nonces", pair, collections.StringValue)
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// RegisterHandler installs the code types name. The application calls it
// before any block runs. It panics when a name is taken.
func (k *Keeper) RegisterHandler(name string, h expected.IntentHandler) {
	if name == "" || h == nil {
		panic("intents: a handler needs a name and an implementation")
	}
	if _, ok := k.handlers[name]; ok {
		panic("intents: handler " + name + " is already registered")
	}
	k.handlers[name] = h
}

func (k *Keeper) handler(name string) (expected.IntentHandler, error) {
	h, ok := k.handlers[name]
	if !ok {
		return nil, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "handler %.80q is not in this binary", name)
	}
	return h, nil
}

func keyOfType(name string, version uint32) typeKey {
	return collections.Join(pledgeway.Namespace(name), collections.Join(name, version))
}

// GetType returns one type version, or pledgeway.ErrNotFound.
func (k *Keeper) GetType(ctx sdk.Context, name string, version uint32) (types.IntentType, error) {
	t, err := k.Types.Get(ctx, keyOfType(name, version))
	if errors.Is(err, collections.ErrNotFound) {
		return t, errorsmod.Wrapf(pledgeway.ErrNotFound, "intent type %.80q version %d", name, version)
	}
	return t, err
}

// GetIntent returns one intent, or pledgeway.ErrNotFound.
func (k *Keeper) GetIntent(ctx sdk.Context, id string) (types.Intent, error) {
	i, err := k.Intents.Get(ctx, id)
	if errors.Is(err, collections.ErrNotFound) {
		return i, errorsmod.Wrapf(pledgeway.ErrNotFound, "intent %.80q", id)
	}
	return i, err
}

// handlerOf returns the type an intent was signed for and its handler.
func (k *Keeper) handlerOf(ctx sdk.Context, i types.Intent) (types.IntentType, expected.IntentHandler, error) {
	t, err := k.GetType(ctx, i.Doc.Type, i.Doc.TypeVersion)
	if err != nil {
		return t, nil, err
	}
	h, err := k.handler(t.Handler)
	return t, h, err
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

type busyKey struct{ intent string }

// busy marks an intent while its handler runs. The mark lives in the context
// and not in the keeper, because simulations run beside the block.
func busy(ctx sdk.Context, id string) sdk.Context { return ctx.WithValue(busyKey{id}, true) }

// refuseReentry stops a handler from changing the intent it is working on.
func refuseReentry(ctx sdk.Context, id string) error {
	if ctx.Value(busyKey{id}) != nil {
		return errorsmod.Wrapf(pledgeway.ErrState, "intent %s is being handled", id)
	}
	return nil
}

func emit(ctx sdk.Context, event, object string, attributes ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(event, append([]sdk.Attribute{
		sdk.NewAttribute(types.AttributeModuleVersion, types.ModuleVersion),
		sdk.NewAttribute(types.AttributeObjectID, object),
	}, attributes...)...))
}

func versionString(v uint32) string { return strconv.FormatUint(uint64(v), 10) }
