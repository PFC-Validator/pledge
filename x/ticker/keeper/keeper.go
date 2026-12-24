// Package keeper calls registered contracts on a schedule at the end of a
// block. It holds no funds and grants no authority.
package keeper

import (
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/ticker/types"
)

const moduleVersion = "1"

// Keeper owns the targets.
type Keeper struct {
	wasm      types.Wasm
	authority string

	Schema  collections.Schema
	Params  collections.Item[types.Params]
	Targets collections.Map[uint64, types.Target]
	NextID  collections.Item[uint64]
}

// NewKeeper wires the keeper.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, wasm types.Wasm, authority string) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	k := &Keeper{
		wasm:      wasm,
		authority: authority,
		Params:    collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Targets:   collections.NewMap(sb, types.TargetsKey, "targets", collections.Uint64Key, codec.CollValue[types.Target](cdc)),
		NextID:    collections.NewItem(sb, types.NextIDKey, "next_id", collections.Uint64Value),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

func (k *Keeper) target(ctx sdk.Context, id uint64) (types.Target, error) {
	t, err := k.Targets.Get(ctx, id)
	if errors.Is(err, collections.ErrNotFound) {
		return t, errorsmod.Wrapf(pledgeway.ErrNotFound, "target %d", id)
	}
	return t, err
}

func (k *Keeper) targets(ctx sdk.Context) ([]types.Target, error) {
	it, err := k.Targets.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	return it.Values()
}

// CheckCapacity reports whether every enabled target fits into a block. An
// upgrade that changes the parameters or the targets has to call it.
func (k *Keeper) CheckCapacity(ctx sdk.Context) (types.Capacity, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return types.Capacity{}, err
	}
	targets, err := k.targets(ctx)
	if err != nil {
		return types.Capacity{}, err
	}
	return types.Admit(params, targets)
}

func emit(ctx sdk.Context, name string, target uint64, attributes ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(name, append([]sdk.Attribute{
		sdk.NewAttribute("module_version", moduleVersion),
		sdk.NewAttribute("object_id", strconv.FormatUint(target, 10)),
	}, attributes...)...))
}

func number[N int64 | uint64 | uint32](name string, n N) sdk.Attribute {
	return sdk.NewAttribute(name, strconv.FormatInt(int64(n), 10))
}
