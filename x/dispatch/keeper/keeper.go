// Package keeper sends calls between the chain's runtimes. A call is recorded
// and queued in one transaction, runs once in a later one, and its result
// goes back in a third.
package keeper

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/dispatch/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	topicskeeper "github.com/terra-money/core/v2/x/topics/keeper"
	topicstypes "github.com/terra-money/core/v2/x/topics/types"
)

const moduleVersion = "1"

// Queue is the part of x/topics the module uses.
type Queue interface {
	Enqueue(ctx context.Context, msg *topicstypes.MsgEnqueue) (*topicstypes.MsgEnqueueResponse, error)
	Command(ctx context.Context, req *topicstypes.QueryCommandRequest) (*topicstypes.QueryCommandResponse, error)
}

// Topics is x/topics as a Queue.
func Topics(k *topicskeeper.Keeper) Queue {
	return struct {
		topicstypes.MsgServer
		topicstypes.QueryServer
	}{topicskeeper.NewMsgServerImpl(k), topicskeeper.NewQueryServerImpl(k)}
}

// Keeper owns the bindings, the calls and their receipts.
type Keeper struct {
	authority string
	policy    expected.Policy
	queue     Queue
	runtimes  map[types.Runtime]Runtime
	native    native
	principal func(sdk.Context, sdk.AccAddress) error

	Schema   collections.Schema
	Params   collections.Item[types.Params]
	Bindings collections.Map[string, types.Binding]
	// Calls are kept for ever, with their receipts.
	Calls collections.Map[string, types.Call]
	// ByOrigin lists the calls of an origin binding.
	ByOrigin   collections.KeySet[collections.Pair[string, string]]
	Operations pledgeway.Operations
}

// NewKeeper wires the keeper. It reaches native handlers only, until EnableWasm
// is called.
func NewKeeper(cdc codec.BinaryCodec, store corestore.KVStoreService, policy expected.Policy, queue Queue, authority string) *Keeper {
	sb := collections.NewSchemaBuilder(store)
	n := native{map[string]NativeHandler{}}
	k := &Keeper{
		authority: authority, policy: policy, queue: queue, native: n,
		principal: func(sdk.Context, sdk.AccAddress) error { return nil },
		runtimes: map[types.Runtime]Runtime{
			types.Runtime_RUNTIME_NATIVE: n,
			types.Runtime_RUNTIME_WASM:   unavailable{types.Runtime_RUNTIME_WASM, "the application did not enable contracts"},
			types.Runtime_RUNTIME_EVM:    unavailable{types.Runtime_RUNTIME_EVM, "this chain has no EVM"},
		},
		Params:   collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Bindings: collections.NewMap(sb, types.BindingsKey, "bindings", collections.StringKey, codec.CollValue[types.Binding](cdc)),
		Calls:    collections.NewMap(sb, types.CallsKey, "calls", collections.StringKey, codec.CollValue[types.Call](cdc)),
		ByOrigin: collections.NewKeySet(sb, types.ByOriginKey, "calls_by_origin",
			collections.PairKeyCodec(collections.StringKey, collections.StringKey)),
		Operations: pledgeway.NewOperations(sb, types.OperationsKey, cdc),
	}
	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// RegisterNative adds a native handler while the application is wired. It
// panics on a repeated or invalid one.
func (k *Keeper) RegisterNative(name string, h NativeHandler) {
	if err := pledgeway.ValidateID(name, types.Ceilings().MaxIdLength); err != nil {
		panic(err)
	}
	if _, dup := k.native.handlers[name]; dup || h == nil {
		panic(fmt.Sprintf("dispatch: native handler %s is repeated or invalid", name))
	}
	k.native.handlers[name] = h
}

// EnableWasm lets calls reach contracts. The application must also add
// GuardMessenger to the same contracts.
func (k *Keeper) EnableWasm(contracts Contracts, router MessageRouter) {
	k.runtimes[types.Runtime_RUNTIME_WASM] = wasm{contracts, router}
}

// SetPrincipalCheck adds a check of a call's origin at delivery, for lists
// that the ante handler applies to the signers of a transaction only.
func (k *Keeper) SetPrincipalCheck(check func(sdk.Context, sdk.AccAddress) error) {
	k.principal = check
}

func (k *Keeper) runtime(r types.Runtime) (Runtime, error) {
	rt, ok := k.runtimes[r]
	if !ok {
		return nil, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "unknown runtime %d", r)
	}
	return rt, nil
}

func missing(err error, kind, id string) error {
	if errors.Is(err, collections.ErrNotFound) {
		return errorsmod.Wrapf(pledgeway.ErrNotFound, "%s %.80q", kind, id)
	}
	return err
}

func (k *Keeper) binding(ctx context.Context, id string) (types.Binding, error) {
	b, err := k.Bindings.Get(ctx, id)
	return b, missing(err, "binding", id)
}

func (k *Keeper) call(ctx context.Context, id string) (types.Call, error) {
	c, err := k.Calls.Get(ctx, id)
	return c, missing(err, "call", id)
}

func (k *Keeper) setCall(ctx context.Context, c types.Call) error { return k.Calls.Set(ctx, c.Id, c) }

// usable returns a binding that can take part in a call now.
func (k *Keeper) usable(ctx sdk.Context, id string) (types.Binding, Runtime, error) {
	b, err := k.binding(ctx, id)
	if err != nil {
		return b, nil, err
	}
	if b.State != types.BindingState_BINDING_STATE_ACTIVE {
		return b, nil, errorsmod.Wrapf(pledgeway.ErrState, "binding %s is %s", id, b.State)
	}
	rt, err := k.runtime(b.Runtime)
	if err != nil {
		return b, nil, err
	}
	return b, rt, rt.Check(ctx, b)
}

// RegisterBinding proposes a binding. It is active at once when its owner is
// also who has to accept it.
func (k *Keeper) RegisterBinding(ctx sdk.Context, msg *types.MsgRegisterBinding) (types.BindingState, error) {
	fail := func(err error) (types.BindingState, error) { return 0, err }
	owner, err := pledgeway.Address("owner", msg.Owner)
	if err != nil {
		return fail(err)
	}
	b := msg.Binding.Settings()
	b.Owner = msg.Owner
	if old, err := k.Bindings.Get(ctx, b.Id); err == nil {
		if same, err := equal(old.Settings(), b); err != nil || same {
			return old.State, err
		}
		return fail(errorsmod.Wrapf(pledgeway.ErrConflict, "binding %s", b.Id))
	} else if !errors.Is(err, collections.ErrNotFound) {
		return fail(err)
	}
	// The runtime comes first, so that one that does not exist is refused as
	// such and not for how it was described.
	rt, err := k.runtime(b.Runtime)
	if err != nil {
		return fail(err)
	}
	if info := rt.Info(); !info.Available {
		return fail(rt.Check(ctx, b))
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return fail(err)
	}
	if err := b.Validate(params); err != nil {
		return fail(err)
	}
	if b.ChainId != ctx.ChainID() {
		return fail(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "no adapter reaches chain %.80q: only bindings on %s are possible", b.ChainId, ctx.ChainID()))
	}
	switch current, err := k.policy.NamespaceOwner(ctx, pledgeway.Namespace(b.Id)); {
	case err != nil:
		return fail(err)
	case !current.Equals(owner):
		return fail(errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own the namespace of %s", msg.Owner, b.Id))
	}
	b.State, b.CreatedHeight = types.BindingState_BINDING_STATE_PROPOSED, ctx.BlockHeight()
	switch code, err := rt.Accept(ctx, b, msg.Owner); {
	case err == nil:
		b.State, b.CodeId, b.AcceptedBy = types.BindingState_BINDING_STATE_ACTIVE, code, msg.Owner
	case !errors.Is(err, pledgeway.ErrUnauthorized):
		return fail(err)
	}
	if err := k.policy.ClaimScope(ctx, b.Id, owner); err != nil {
		return fail(err)
	}
	if err := k.Bindings.Set(ctx, b.Id, b); err != nil {
		return fail(err)
	}
	emit(ctx, types.EventBindingRegistered, b.Id, "", bindingAttributes(b)...)
	return b.State, nil
}

func equal(a, b types.Binding) (bool, error) {
	x, err := a.Marshal()
	if err != nil {
		return false, err
	}
	y, err := b.Marshal()
	return slices.Equal(x, y), err
}

// AcceptBinding activates a binding for the target's code of this moment.
func (k *Keeper) AcceptBinding(ctx sdk.Context, signer, id string) error {
	b, err := k.binding(ctx, id)
	if err != nil {
		return err
	}
	if b.State == types.BindingState_BINDING_STATE_DISABLED {
		return errorsmod.Wrapf(pledgeway.ErrState, "binding %s is disabled for good", id)
	}
	if b.Handler != "" {
		return errorsmod.Wrapf(pledgeway.ErrState, "binding %s needs no acceptance", id)
	}
	rt, err := k.runtime(b.Runtime)
	if err != nil {
		return err
	}
	code, err := rt.Accept(ctx, b, signer)
	if err != nil {
		return err
	}
	b.State, b.CodeId, b.AcceptedBy = types.BindingState_BINDING_STATE_ACTIVE, code, signer
	if err := k.Bindings.Set(ctx, id, b); err != nil {
		return err
	}
	emit(ctx, types.EventBindingAccepted, id, "", bindingAttributes(b)...)
	return nil
}

// DisableBinding ends a binding. Calls to it that have not run will fail, and
// calls from it too.
func (k *Keeper) DisableBinding(ctx sdk.Context, signer, id string) error {
	b, err := k.binding(ctx, id)
	if err != nil {
		return err
	}
	if signer != b.Owner {
		rt, err := k.runtime(b.Runtime)
		if err != nil {
			return err
		}
		if b.Handler != "" {
			return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own %s", signer, id)
		}
		if _, err := rt.Accept(ctx, b, signer); err != nil {
			return err
		}
	}
	if b.State == types.BindingState_BINDING_STATE_DISABLED {
		return nil
	}
	b.State = types.BindingState_BINDING_STATE_DISABLED
	if err := k.Bindings.Set(ctx, id, b); err != nil {
		return err
	}
	emit(ctx, types.EventBindingDisabled, id, "", bindingAttributes(b)...)
	return nil
}

func bindingAttributes(b types.Binding) []sdk.Attribute {
	return []sdk.Attribute{
		sdk.NewAttribute("state", b.State.String()),
		sdk.NewAttribute("runtime", b.Runtime.String()),
		sdk.NewAttribute("address", b.Address),
		sdk.NewAttribute("handler", b.Handler),
		sdk.NewAttribute("code_id", fmt.Sprint(b.CodeId)),
		sdk.NewAttribute("accepted_by", b.AcceptedBy),
	}
}

func emit(ctx sdk.Context, kind, object, operation string, attrs ...sdk.Attribute) {
	e := sdk.NewEvent(kind, sdk.NewAttribute("module_version", moduleVersion), sdk.NewAttribute("object_id", object))
	if operation != "" {
		e = e.AppendAttributes(sdk.NewAttribute("operation_id", operation))
	}
	ctx.EventManager().EmitEvent(e.AppendAttributes(attrs...))
}
