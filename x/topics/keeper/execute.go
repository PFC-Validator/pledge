package keeper

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	errorsmod "cosmossdk.io/errors"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/topics/types"
)

// runningKey carries, in the context a handler gets, the commands being run.
// A handler that reaches this module again cannot run or end one of them.
type runningKey struct{}

func running(ctx sdk.Context) []string {
	ids, _ := ctx.Value(runningKey{}).([]string)
	return ids
}

func (k *Keeper) idleCommand(ctx sdk.Context, topic, id string) (types.Command, error) {
	c, err := k.command(ctx, topic, id)
	if err == nil && slices.Contains(running(ctx), topic+"/"+id) {
		err = errorsmod.Wrapf(pledgeway.ErrState, "command %s is running", id)
	}
	return c, err
}

// execute runs a pending command under the topic's rules of this moment. A
// refusal by the handler is not an error here: it is recorded.
func (k *Keeper) execute(ctx sdk.Context, executor, topic, id string) (types.Command, error) {
	t, err := k.topic(ctx, topic)
	if err != nil {
		return types.Command{}, err
	}
	if !t.CanExecute(executor) {
		return types.Command{}, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s may not execute commands of %s", executor, topic)
	}
	c, err := k.idleCommand(ctx, topic, id)
	if err != nil || c.State != types.CommandState_COMMAND_STATE_PENDING {
		return c, err
	}
	if c.Deadline.Reached(ctx) {
		return k.expire(ctx, executor, c)
	}

	// The cache shares the transaction's gas meter, so discarded work is
	// still paid for. The result goes through it too, so that the handler's
	// writes and the record of success are committed together.
	cache, commit := ctx.CacheContext()
	effects, failure := k.run(cache.WithValue(runningKey{}, append(slices.Clone(running(ctx)), topic+"/"+id)), t, c, executor)
	switch {
	case failure == nil:
		c.Effects = effects
		if c, err = k.resolve(cache, executor, c, types.CommandState_COMMAND_STATE_SUCCEEDED, ""); err != nil {
			return c, err
		}
		commit()
		return c, nil
	case pledgeway.IsTerminal(failure):
		return k.resolve(ctx, executor, c, types.CommandState_COMMAND_STATE_REJECTED, reason(failure))
	}
	c.Attempts++
	c.LastAttempt = &types.Attempt{Executor: executor, Height: ctx.BlockHeight(), Reason: reason(failure)}
	if err := k.setCommand(ctx, c, c.State); err != nil {
		return c, err
	}
	emit(ctx, types.EventCommandDeferred, topic, id,
		sdk.NewAttribute("executor", executor),
		sdk.NewAttribute("attempts", strconv.FormatUint(uint64(c.Attempts), 10)),
		sdk.NewAttribute("reason", c.LastAttempt.Reason),
		sdk.NewAttribute("policy_version", strconv.FormatUint(t.PolicyVersion, 10)))
	return c, nil
}

// run calls the handler. A panic becomes a retryable failure, because a fixed
// binary may well succeed. Running out of gas is the transaction's own limit
// and still ends the transaction.
func (k *Keeper) run(ctx sdk.Context, t types.Topic, c types.Command, executor string) (effects []pledgeway.EffectRef, err error) {
	defer func() {
		switch r := recover(); r.(type) {
		case nil:
		case storetypes.ErrorOutOfGas, storetypes.ErrorGasOverflow, storetypes.ErrorNegativeGasConsumed:
			panic(r)
		default:
			effects, err = nil, errorsmod.Wrapf(types.ErrHandlerPanic, "%v", r)
		}
		if err != nil {
			// The full text may differ between nodes, so it is only logged.
			k.logger(ctx).Info("command handler failed", "topic", t.Id, "command", c.CommandId, "handler", c.Handler, "error", err)
		}
	}()
	h, err := k.handler(t, c.Handler, c.HandlerVersion)
	if err != nil {
		return nil, err
	}
	return h.Handle(ctx, expected.CommandRequest{
		Topic: c.Topic, CommandID: c.CommandId, Publisher: c.Publisher, Executor: executor, Version: c.HandlerVersion, Body: c.Body,
	})
}

func (k *Keeper) handler(t types.Topic, name string, version uint32) (expected.CommandHandler, error) {
	if !slices.Contains(t.Handlers, name) {
		return nil, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "topic %s does not list handler %.80q", t.Id, name)
	}
	h, ok := k.handlers[handlerKey{name, version}]
	if !ok {
		return nil, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "this binary has no handler %s version %d", name, version)
	}
	return h, nil
}

func (k *Keeper) expire(ctx sdk.Context, signer string, c types.Command) (types.Command, error) {
	return k.resolve(ctx, signer, c, types.CommandState_COMMAND_STATE_EXPIRED, reason(pledgeway.ErrExpired))
}

// resolve ends a pending command and adds its result to the log. The topic is
// read again because the handler may have added entries to it.
func (k *Keeper) resolve(ctx sdk.Context, signer string, c types.Command, state types.CommandState, why string) (types.Command, error) {
	t, err := k.topic(ctx, c.Topic)
	if err != nil {
		return c, err
	}
	was := c.State
	c.State, c.Reason, c.ResolvedHeight, c.ResultSequence = state, why, ctx.BlockHeight(), t.NextSequence
	if err := k.setCommand(ctx, c, was); err != nil {
		return c, err
	}
	payload, err := c.ResultPayload()
	if err != nil {
		return c, err
	}
	if _, err := k.append(ctx, t, types.Entry{
		Kind: types.EntryKind_ENTRY_KIND_RESULT, Publisher: signer, Schema: types.ResultSchema, Payload: payload, CommandId: c.CommandId,
	}, c.CommandId); err != nil {
		return c, err
	}
	emit(ctx, types.EventCommandResolved, c.Topic, c.CommandId,
		sdk.NewAttribute("state", c.State.String()),
		sdk.NewAttribute("signer", signer),
		sdk.NewAttribute("sequence", strconv.FormatUint(c.Sequence, 10)),
		sdk.NewAttribute("result_sequence", strconv.FormatUint(c.ResultSequence, 10)),
		sdk.NewAttribute("reason", c.Reason),
		sdk.NewAttribute("policy_version", strconv.FormatUint(t.PolicyVersion, 10)))
	return c, nil
}

// reason describes a failure by its registered code, its fixed text and any
// stable reason codes, such as "paused". The
// wrapped message is left out: it becomes consensus state here, and nothing
// stops a handler from putting a map or a pointer in it.
func reason(err error) string {
	var e *errorsmod.Error
	if !errors.As(err, &e) {
		return "unregistered error"
	}
	s := fmt.Sprintf("%s/%d: %s", e.Codespace(), e.ABCICode(), e.Error())
	if codes := pledgeway.Reasons(err); len(codes) > 0 {
		s += " (" + strings.Join(codes, ",") + ")"
	}
	return s[:min(len(s), types.MaxReasonBytes)]
}
