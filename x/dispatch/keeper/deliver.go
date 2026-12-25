package keeper

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/dispatch/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

// deliveryKey carries the call being delivered in the context of everything
// that the delivery runs.
type deliveryKey struct{}

func delivering(ctx sdk.Context) (types.Call, bool) {
	c, ok := ctx.Value(deliveryKey{}).(types.Call)
	return c, ok
}

// topLevel refuses a delivery that something else would wait for. The caller
// could be a contract or module halfway through moving money.
func topLevel(ctx sdk.Context) error {
	if c, ok := delivering(ctx); ok {
		return errorsmod.Wrapf(pledgeway.ErrState, "call %s is being delivered", c.Id)
	}
	if depth, ok := wasmtypes.CallDepth(ctx); ok && depth > 0 {
		return errorsmod.Wrap(pledgeway.ErrState, "a contract cannot run a delivery")
	}
	return nil
}

// invoke runs one delivery with exactly the gas it was sent with, so that an
// executor's own limit cannot change the outcome. retry is an error that says
// nothing about the destination. Without an error, commit keeps the effects.
func (k *Keeper) invoke(ctx sdk.Context, rt Runtime, c types.Call, in Invocation, gas uint64) (result []byte, effects []pledgeway.EffectRef, used uint64, commit func(), failure, retry error) {
	if left := ctx.GasMeter().GasRemaining(); left <= gas {
		return nil, nil, 0, nil, nil, errorsmod.Wrapf(pledgeway.ErrInsufficient, "the delivery needs %d gas and the transaction has %d left", gas, left)
	}
	meter := storetypes.NewGasMeter(gas)
	cache, commit := ctx.CacheContext()
	func() {
		defer func() {
			switch r := recover().(type) {
			case nil:
			case storetypes.ErrorOutOfGas, storetypes.ErrorGasOverflow:
				failure = errorsmod.Wrapf(sdkerrors.ErrOutOfGas, "the delivery used its %d gas", gas)
			default:
				panic(r)
			}
		}()
		result, effects, failure = rt.Invoke(cache.WithGasMeter(meter).WithValue(deliveryKey{}, c), in)
	}()
	used = meter.GasConsumedToLimit()
	ctx.GasMeter().ConsumeGas(used, "dispatch delivery")
	if failure == nil && len(result) > int(in.Binding.MaxResultBytes) {
		failure = errorsmod.Wrapf(pledgeway.ErrLimit, "the result is longer than %d bytes", in.Binding.MaxResultBytes)
	}
	return result, effects, used, commit, failure, nil
}

type callHandler struct{ k *Keeper }

// CallHandler delivers queued calls. It is registered in x/topics under
// types.HandlerCall. The command names a call and nothing else, so whoever
// publishes or executes it cannot change the origin or the content.
func (k *Keeper) CallHandler() expected.CommandHandler { return callHandler{k} }

func (h callHandler) Validate(ctx sdk.Context, _ uint32, body []byte) error {
	var d types.DeliverCall
	if err := pledgeway.DecodeCanonical(body, &d); err != nil {
		return err
	}
	_, err := h.k.call(ctx, d.Call)
	return err
}

func (h callHandler) Handle(ctx sdk.Context, req expected.CommandRequest) ([]pledgeway.EffectRef, error) {
	k := h.k
	var d types.DeliverCall
	if err := pledgeway.DecodeCanonical(req.Body, &d); err != nil {
		return nil, pledgeway.Terminal(err)
	}
	c, err := k.call(ctx, d.Call)
	if err != nil {
		return nil, err
	}
	target, err := k.binding(ctx, c.Terms.Target)
	if err != nil {
		return nil, err
	}
	if req.Topic != target.Topic || req.CommandID != c.Command || c.State != types.CallState_CALL_STATE_QUEUED {
		return nil, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrState, "command %s of %s does not deliver call %s, which is %s", req.CommandID, req.Topic, c.Id, c.State))
	}
	if err := topLevel(ctx); err != nil {
		return nil, err
	}
	r := types.Receipt{Executor: req.Executor, Command: req.CommandID}
	if c.Terms.Deadline.Reached(ctx) {
		return k.resolve(ctx, c, r, types.CallState_CALL_STATE_EXPIRED, pledgeway.ErrExpired)
	}

	origin, err := k.binding(ctx, c.Terms.Origin)
	if err != nil {
		return nil, err
	}
	for _, b := range []types.Binding{origin, target} {
		if b.State == types.BindingState_BINDING_STATE_DISABLED {
			return k.resolve(ctx, c, r, types.CallState_CALL_STATE_FAILED, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "binding %s is disabled", b.Id))
		}
	}
	target, rt, err := k.usable(ctx, target.Id)
	if err != nil {
		return nil, err
	}
	address, err := pledgeway.Address("origin", c.Terms.OriginAddress)
	if err != nil {
		return nil, err
	}
	if err := k.principal(ctx, address); err != nil {
		return nil, err
	}
	if err := k.authorize(ctx, c, target, req.Executor); err != nil {
		return nil, err
	}

	result, effects, used, commit, failure, err := k.invoke(ctx, rt, c, invocation(c, target), c.Terms.GasLimit)
	if err != nil {
		return nil, err
	}
	r.GasUsed, r.Authentication = used, rt.Info().Authentication
	switch {
	case failure == nil:
		commit()
		r.Result, r.Effects = result, effects
		return k.resolve(ctx, c, r, types.CallState_CALL_STATE_SUCCEEDED, nil)
	case errors.Is(failure, pledgeway.ErrHeld) || errors.Is(failure, pledgeway.ErrDenied):
		// A policy can change its mind, so this is no answer yet.
		return nil, failure
	}
	return k.resolve(ctx, c, r, types.CallState_CALL_STATE_FAILED, failure)
}

// authorize asks the target's policy, which can pause a binding, limit it to
// some origins, or budget the gas of its calls.
func (k *Keeper) authorize(ctx sdk.Context, c types.Call, target types.Binding, executor string) error {
	recipient := target.Address
	if recipient == "" {
		recipient = types.Replier().String()
	}
	decision, err := k.policy.Authorize(ctx, policytypes.Action{
		Scope: target.Id, Action: types.ActionCall, Principal: c.Terms.OriginAddress, Signer: executor,
		Denom: types.GasDenom, Amount: sdkmath.NewIntFromUint64(c.Terms.GasLimit), Recipient: recipient,
		Operation: types.ActionCall + "/" + c.Id,
	})
	if err != nil {
		return err
	}
	return decision.Err()
}

// resolve records the final outcome in the same writes as the destination's
// effect, and queues the reply. If the reply cannot be queued now the outcome
// still stands, and RequeueCall can queue it later.
func (k *Keeper) resolve(ctx sdk.Context, c types.Call, r types.Receipt, state types.CallState, failure error) ([]pledgeway.EffectRef, error) {
	r.Call, r.State, r.Error, r.Height = c.Id, state, describe(failure), ctx.BlockHeight()
	c.State, c.Receipt = state, &r
	if c.Terms.ReplyMethod != "" {
		c.ReplyState = types.ReplyState_REPLY_STATE_PENDING
	}
	if err := k.setCall(ctx, c); err != nil {
		return nil, err
	}
	hash, err := r.Hash()
	if err != nil {
		return nil, err
	}
	emit(ctx, types.EventDestinationResolved, c.Id, c.Terms.OperationId,
		sdk.NewAttribute("command", r.Command),
		sdk.NewAttribute("state", state.String()),
		sdk.NewAttribute("error", r.Error),
		sdk.NewAttribute("receipt", fmt.Sprintf("%x", hash)),
		sdk.NewAttribute("gas_used", strconv.FormatUint(r.GasUsed, 10)))
	if c.ReplyState == types.ReplyState_REPLY_STATE_PENDING {
		origin, err := k.binding(ctx, c.Terms.Origin)
		if err != nil {
			return nil, err
		}
		if err := atomic(ctx, func(ctx sdk.Context) error { _, err := k.enqueueReply(ctx, c, origin); return err }); err != nil {
			ctx.Logger().Info("reply not queued", "module", "x/"+types.ModuleName, "call", c.Id, "error", err)
		}
	}
	return append([]pledgeway.EffectRef{pledgeway.NewEffect(ctx, types.ModuleName, types.EffectCall, c.Id)}, r.Effects...), nil
}

// describe gives an error's registered code and fixed text. The rest of the
// message may differ between nodes, except where the wasm runtime marked what
// the contract itself returned as deterministic.
func describe(err error) string {
	if err == nil {
		return ""
	}
	s := "unregistered error"
	var registered *errorsmod.Error
	var contract wasmtypes.DeterministicError
	if errors.As(err, &registered) {
		s = fmt.Sprintf("%s/%d: %s", registered.Codespace(), registered.ABCICode(), registered.Error())
	}
	if errors.As(err, &contract) {
		s += " (" + contract.Error() + ")"
	}
	return strings.ToValidUTF8(s[:min(len(s), types.MaxErrorBytes)], "")
}

// reply is what a contract's reply method gets.
type reply struct {
	Version   uint32 `json:"version"`
	Call      string `json:"call"`
	Operation string `json:"operation"`
	Target    string `json:"target"`
	Succeeded bool   `json:"succeeded"`
	Result    []byte `json:"result"`
	Error     string `json:"error"`
}

type replyHandler struct{ k *Keeper }

// ReplyHandler delivers results to origins. It is registered in x/topics
// under types.HandlerReply. A callback that fails leaves its command pending,
// and never touches the destination again.
func (k *Keeper) ReplyHandler() expected.CommandHandler { return replyHandler{k} }

func (h replyHandler) Validate(ctx sdk.Context, _ uint32, body []byte) error {
	var d types.DeliverResult
	if err := pledgeway.DecodeCanonical(body, &d); err != nil {
		return err
	}
	_, err := h.k.call(ctx, d.Call)
	return err
}

func (h replyHandler) Handle(ctx sdk.Context, req expected.CommandRequest) ([]pledgeway.EffectRef, error) {
	k := h.k
	var d types.DeliverResult
	if err := pledgeway.DecodeCanonical(req.Body, &d); err != nil {
		return nil, pledgeway.Terminal(err)
	}
	c, err := k.call(ctx, d.Call)
	if err != nil {
		return nil, err
	}
	origin, err := k.binding(ctx, c.Terms.Origin)
	if err != nil {
		return nil, err
	}
	if req.Topic != origin.Topic || req.CommandID != c.ReplyCommand || c.ReplyState != types.ReplyState_REPLY_STATE_PENDING {
		return nil, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrState, "command %s of %s does not answer call %s", req.CommandID, req.Topic, c.Id))
	}
	hash, err := c.Receipt.Hash()
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(hash, d.Receipt) {
		return nil, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrConflict, "the reply is not the receipt of call %s", c.Id))
	}
	if err := topLevel(ctx); err != nil {
		return nil, err
	}
	if origin.State == types.BindingState_BINDING_STATE_DISABLED {
		return nil, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "binding %s is disabled", origin.Id))
	}
	origin, rt, err := k.usable(ctx, origin.Id)
	if err != nil {
		return nil, err
	}
	args, err := json.Marshal(reply{
		Version: types.ReplyVersion, Call: c.Id, Operation: c.Terms.OperationId, Target: c.Terms.Target,
		Succeeded: c.State == types.CallState_CALL_STATE_SUCCEEDED, Result: c.Receipt.Result, Error: c.Receipt.Error,
	})
	if err != nil {
		return nil, err
	}
	_, _, _, commit, failure, err := k.invoke(ctx, rt, c, Invocation{
		Binding: origin, Call: c.Id, Method: c.Terms.ReplyMethod, Args: args, Reply: true,
	}, c.Terms.ReplyGasLimit)
	if err = errors.Join(err, failure); err != nil {
		return nil, err
	}
	commit()
	c.ReplyState, c.RepliedHeight = types.ReplyState_REPLY_STATE_DELIVERED, ctx.BlockHeight()
	if err := k.setCall(ctx, c); err != nil {
		return nil, err
	}
	emit(ctx, types.EventReplyDelivered, c.Id, c.Terms.OperationId,
		sdk.NewAttribute("command", c.ReplyCommand),
		sdk.NewAttribute("origin", c.Terms.Origin))
	return []pledgeway.EffectRef{pledgeway.NewEffect(ctx, types.ModuleName, types.EffectReply, c.Id)}, nil
}
