package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/dispatch/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	topicstypes "github.com/terra-money/core/v2/x/topics/types"
)

// SendCall records a call and queues it, or does neither. It runs nothing, so
// a money path that sends a call never hands control to a contract. The
// sender is the message's signer.
func (k *Keeper) SendCall(ctx sdk.Context, msg *types.MsgSendCall) (types.MsgSendCallResponse, error) {
	var res types.MsgSendCallResponse
	if _, err := pledgeway.Address("sender", msg.Sender); err != nil {
		return res, err
	}
	err := k.Operations.Once(ctx, msg.Sender, msg.OperationId, msg, &res, func() error {
		c, err := k.newCall(ctx, msg)
		if err != nil {
			return err
		}
		return atomic(ctx, func(ctx sdk.Context) error {
			target, err := k.binding(ctx, c.Terms.Target)
			if err != nil {
				return err
			}
			if err := k.ByOrigin.Set(ctx, collections.Join(c.Terms.Origin, c.Id)); err != nil {
				return err
			}
			if c, err = k.enqueueCall(ctx, c, target); err != nil {
				return err
			}
			res = types.MsgSendCallResponse{Call: c.Id, Command: c.Command}
			return nil
		})
	})
	return res, err
}

// newCall checks a request against both bindings and fixes its terms.
func (k *Keeper) newCall(ctx sdk.Context, msg *types.MsgSendCall) (types.Call, error) {
	fail := func(err error) (types.Call, error) { return types.Call{}, err }
	params, err := k.Params.Get(ctx)
	if err != nil {
		return fail(err)
	}
	origin, _, err := k.usable(ctx, msg.Origin)
	if err != nil {
		return fail(errorsmod.Wrap(err, "origin"))
	}
	// This is the only proof of origin there is: the binding's address signed.
	if !origin.CanSend() || origin.Address != msg.Sender {
		return fail(errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s is not the origin that %s names", msg.Sender, origin.Id))
	}
	target, rt, err := k.usable(ctx, msg.Target)
	if err != nil {
		return fail(errorsmod.Wrap(err, "target"))
	}
	switch {
	case !target.CanReceive():
		return fail(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "binding %s receives no calls", target.Id))
	case target.Interface != msg.Interface:
		return fail(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "%s has interface %s, not %.80q", target.Id, target.Interface, msg.Interface))
	case !target.Has(msg.Method):
		return fail(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "%s does not list method %.80q", target.Id, msg.Method))
	case len(msg.Args) > int(target.MaxArgsBytes):
		return fail(errorsmod.Wrapf(pledgeway.ErrLimit, "the arguments are longer than the %d bytes %s takes", target.MaxArgsBytes, target.Id))
	case msg.GasLimit == 0 || msg.GasLimit > min(target.MaxGas, params.MaxGas):
		return fail(errorsmod.Wrapf(pledgeway.ErrLimit, "gas_limit must be between 1 and %d", min(target.MaxGas, params.MaxGas)))
	}
	if msg.ReplyMethod == "" {
		if msg.ReplyGasLimit != 0 {
			return fail(errorsmod.Wrap(pledgeway.ErrNotAllowed, "a reply gas limit needs a reply method"))
		}
	} else if !origin.CanReceive() || !origin.Has(msg.ReplyMethod) {
		return fail(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "%s does not list reply method %.80q", origin.Id, msg.ReplyMethod))
	} else if msg.ReplyGasLimit == 0 || msg.ReplyGasLimit > min(origin.MaxGas, params.MaxGas) {
		return fail(errorsmod.Wrapf(pledgeway.ErrLimit, "reply_gas_limit must be between 1 and %d", min(origin.MaxGas, params.MaxGas)))
	}
	if err := msg.Deadline.Validate(); err != nil {
		return fail(err)
	}
	if !msg.Deadline.IsSet() {
		return fail(errorsmod.Wrap(pledgeway.ErrNotAllowed, "a call needs a deadline"))
	}
	if msg.Deadline.Reached(ctx) {
		return fail(errorsmod.Wrap(pledgeway.ErrExpired, "the call"))
	}

	terms := types.CallTerms{
		ChainId: ctx.ChainID(), Origin: origin.Id, OriginRuntime: origin.Runtime, OriginAddress: msg.Sender,
		Target: target.Id, Interface: msg.Interface, Method: msg.Method, ArgsHash: pledgeway.Hash(msg.Args),
		Deadline: msg.Deadline, GasLimit: msg.GasLimit, ReplyMethod: msg.ReplyMethod, ReplyGasLimit: msg.ReplyGasLimit,
		OperationId: msg.OperationId,
	}
	if parent, ok := delivering(ctx); ok {
		terms.Parent, terms.Depth = parent.Id, parent.Terms.Depth+1
		if terms.Depth > params.MaxDepth {
			return fail(errorsmod.Wrapf(pledgeway.ErrLimit, "more than %d calls were sent from inside each other", params.MaxDepth))
		}
	}
	id, err := terms.ID()
	if err != nil {
		return fail(err)
	}
	c := types.Call{
		Id: id, Terms: terms, Args: msg.Args, SentHeight: ctx.BlockHeight(),
		State: types.CallState_CALL_STATE_QUEUED, ReplyState: types.ReplyState_REPLY_STATE_RECEIPT,
	}
	return c, rt.Validate(ctx, invocation(c, target))
}

func invocation(c types.Call, target types.Binding) Invocation {
	return Invocation{
		Binding: target, Call: c.Id, OriginRuntime: c.Terms.OriginRuntime, Origin: c.Terms.OriginAddress,
		Method: c.Terms.Method, Args: c.Args,
	}
}

// enqueue stores the call with its next command and puts that command in the
// binding's topic. The command has no deadline of its own: x/topics would end
// it without telling this module.
func (k *Keeper) enqueue(ctx sdk.Context, c types.Call, topic, publisher, handler string, body pledgeway.Marshaler, command func(*types.Call) *string) (types.Call, error) {
	raw, err := body.Marshal()
	if err != nil {
		return c, err
	}
	c.Commands++
	id := types.CommandID(c.Id, c.Commands)
	*command(&c) = id
	if err := k.setCall(ctx, c); err != nil {
		return c, err
	}
	_, err = k.queue.Enqueue(ctx, &topicstypes.MsgEnqueue{
		Publisher: publisher, Topic: topic, CommandId: id, Handler: handler, HandlerVersion: types.HandlerVersion, Body: raw,
	})
	return c, err
}

func (k *Keeper) enqueueCall(ctx sdk.Context, c types.Call, target types.Binding) (types.Call, error) {
	c, err := k.enqueue(ctx, c, target.Topic, c.Terms.OriginAddress, types.HandlerCall, &types.DeliverCall{Call: c.Id},
		func(c *types.Call) *string { return &c.Command })
	if err != nil {
		return c, err
	}
	emit(ctx, types.EventCallQueued, c.Id, c.Terms.OperationId,
		sdk.NewAttribute("command", c.Command),
		sdk.NewAttribute("topic", target.Topic),
		sdk.NewAttribute("origin", c.Terms.Origin),
		sdk.NewAttribute("origin_address", c.Terms.OriginAddress),
		sdk.NewAttribute("target", c.Terms.Target),
		sdk.NewAttribute("method", c.Terms.Method),
		sdk.NewAttribute("parent", c.Terms.Parent))
	return c, nil
}

func (k *Keeper) enqueueReply(ctx sdk.Context, c types.Call, origin types.Binding) (types.Call, error) {
	hash, err := c.Receipt.Hash()
	if err != nil {
		return c, err
	}
	c, err = k.enqueue(ctx, c, origin.Topic, types.Replier().String(), types.HandlerReply, &types.DeliverResult{Call: c.Id, Receipt: hash},
		func(c *types.Call) *string { return &c.ReplyCommand })
	if err != nil {
		return c, err
	}
	emit(ctx, types.EventReplyQueued, c.Id, c.Terms.OperationId,
		sdk.NewAttribute("command", c.ReplyCommand),
		sdk.NewAttribute("topic", origin.Topic))
	return c, nil
}

// CancelCall withdraws a call that has not run. The record is authoritative,
// because delivery is local: a queued call has certainly had no effect.
func (k *Keeper) CancelCall(ctx sdk.Context, sender, id string) error {
	c, err := k.call(ctx, id)
	if err != nil {
		return err
	}
	if sender != c.Terms.OriginAddress {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s did not send call %s", sender, id)
	}
	if c.State == types.CallState_CALL_STATE_CANCELLED {
		return nil
	}
	if running, ok := delivering(ctx); c.State != types.CallState_CALL_STATE_QUEUED || ok && running.Id == id {
		return errorsmod.Wrapf(pledgeway.ErrState, "call %s is running or %s", id, c.State)
	}
	c.State = types.CallState_CALL_STATE_CANCELLED
	if err := k.setCall(ctx, c); err != nil {
		return err
	}
	emit(ctx, types.EventCallCancelled, id, c.Terms.OperationId, sdk.NewAttribute("command", c.Command))
	return nil
}

// RequeueCall replaces a command that ended, or was never made, although its
// step is still to be done. A new command cannot repeat an effect, since the
// call's own state decides what may run.
func (k *Keeper) RequeueCall(ctx sdk.Context, signer, id string) (string, error) {
	c, err := k.call(ctx, id)
	if err != nil {
		return "", err
	}
	origin, err := k.binding(ctx, c.Terms.Origin)
	if err != nil {
		return "", err
	}
	target, err := k.binding(ctx, c.Terms.Target)
	if err != nil {
		return "", err
	}
	step, to, current := k.enqueueCall, target, c.Command
	// The origin alone decides whether its call may still run. A reply changes
	// nothing at the destination, so both owners may help it along.
	reply := c.ReplyState == types.ReplyState_REPLY_STATE_PENDING
	allowed := signer == c.Terms.OriginAddress || reply && (signer == origin.Owner || signer == target.Owner)
	if reply {
		step, to, current = k.enqueueReply, origin, c.ReplyCommand
	}
	if !reply && c.State != types.CallState_CALL_STATE_QUEUED {
		return "", errorsmod.Wrapf(pledgeway.ErrState, "nothing is left to do for call %s", id)
	}
	if !allowed {
		return "", errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s may not queue call %s again", signer, id)
	}
	if current != "" {
		res, err := k.queue.Command(ctx, &topicstypes.QueryCommandRequest{Topic: to.Topic, CommandId: current})
		if err != nil && !errors.Is(err, pledgeway.ErrNotFound) {
			return "", err
		}
		if err == nil && res.Command.State == topicstypes.CommandState_COMMAND_STATE_PENDING {
			return "", errorsmod.Wrapf(pledgeway.ErrState, "command %s of %s is still pending", current, to.Topic)
		}
	}
	err = atomic(ctx, func(ctx sdk.Context) error {
		c, err = step(ctx, c, to)
		return err
	})
	if reply {
		return c.ReplyCommand, err
	}
	return c.Command, err
}

// atomic runs do in a cached context and keeps its writes and events only
// when it succeeds.
func atomic(ctx sdk.Context, do func(sdk.Context) error) error {
	cache, write := ctx.CacheContext()
	if err := do(cache); err != nil {
		return err
	}
	write()
	return nil
}
