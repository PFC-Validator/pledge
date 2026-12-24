package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// storedFill finds a committed fill. A fill ID that was used for another
// quantity can never be used for this one.
func (k *Keeper) storedFill(ctx sdk.Context, c types.FillCommand) (types.Fill, bool, error) {
	f, err := k.Fills.Get(ctx, collections.Join(c.IntentId, c.FillId))
	switch {
	case errors.Is(err, collections.ErrNotFound):
		return f, false, nil
	case err != nil:
		return f, false, err
	case !f.Quantity.Equal(c.Quantity):
		return f, false, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrConflict, "fill %s was for %s", c.FillId, f.Quantity))
	}
	return f, true, nil
}

// Fill performs part or all of an intent through its handler. An exact retry
// returns the committed fill, whatever became of the intent since.
func (k *Keeper) Fill(ctx sdk.Context, executor string, c types.FillCommand) (fill types.Fill, existing bool, err error) {
	if _, err := pledgeway.Address("executor", executor); err != nil {
		return fill, false, err
	}
	if err := c.Validate(); err != nil {
		return fill, false, pledgeway.Terminal(err)
	}
	fill, existing, err = k.storedFill(ctx, c)
	if err != nil {
		return types.Fill{}, false, err
	}
	if existing {
		if fill.Executor != executor {
			return types.Fill{}, false, errorsmod.Wrapf(pledgeway.ErrConflict, "fill %s was made by %s", c.FillId, fill.Executor)
		}
		return fill, true, nil
	}
	if err := refuseReentry(ctx, c.IntentId); err != nil {
		return types.Fill{}, false, err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return types.Fill{}, false, err
	}
	if err := pledgeway.ValidateID(c.FillId, params.MaxIdLength); err != nil {
		return types.Fill{}, false, err
	}
	before, err := k.GetIntent(ctx, c.IntentId)
	if err != nil {
		return types.Fill{}, false, err
	}
	t, h, err := k.handlerOf(ctx, before)
	if err != nil {
		return types.Fill{}, false, err
	}
	if err := checkFill(ctx, before, t.FillRule, executor, c.Quantity); err != nil {
		return types.Fill{}, false, err
	}

	err = atomically(ctx, func(ctx sdk.Context) error {
		// The quantity is used before the handler runs, so nothing the
		// handler calls can see it as still available.
		after := before
		after.Remaining = before.Remaining.Sub(c.Quantity)
		after.State = types.IntentState_INTENT_STATE_PARTIALLY_FILLED
		if after.Remaining.IsZero() {
			after.State, after.ClosedHeight = types.IntentState_INTENT_STATE_FILLED, ctx.BlockHeight()
		}
		if err := k.Intents.Set(ctx, after.Id, after); err != nil {
			return err
		}
		// The handler gets the intent as it was, with this fill's quantity
		// still in what remains.
		effects, err := h.Fill(busy(ctx, after.Id), before, expected.FillRequest{FillID: c.FillId, Executor: executor, Quantity: c.Quantity})
		if err != nil {
			return err
		}
		fill = types.Fill{
			IntentId: after.Id, FillId: c.FillId, Executor: executor, Quantity: c.Quantity, Effects: effects, Height: ctx.BlockHeight(),
		}
		if err := k.Fills.Set(ctx, collections.Join(after.Id, c.FillId), fill); err != nil {
			return err
		}
		emit(ctx, types.EventFilled, after.Id,
			sdk.NewAttribute(types.AttributeOperationID, c.FillId),
			sdk.NewAttribute(types.AttributeExecutor, executor),
			sdk.NewAttribute(types.AttributeQuantity, c.Quantity.String()),
			sdk.NewAttribute(types.AttributeRemaining, after.Remaining.String()),
		)
		if after.IsOpen() {
			return nil
		}
		return closed(ctx, h, after)
	})
	if err != nil {
		return types.Fill{}, false, err
	}
	return fill, false, nil
}

// checkFill decides whether a new fill may run now. What no later block can
// change is Terminal, and is checked first so that a queue stops trying.
func checkFill(ctx sdk.Context, i types.Intent, rule types.FillRule, executor string, quantity sdkmath.Int) error {
	switch {
	case !i.IsOpen():
		class := pledgeway.ErrState
		if i.State == types.IntentState_INTENT_STATE_EXPIRED {
			class = pledgeway.ErrExpired
		}
		return pledgeway.Terminal(errorsmod.Wrapf(class, "intent %s is %s", i.Id, stateName(i.State)))
	case i.Doc.Deadline.Reached(ctx):
		return pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrExpired, "intent %s", i.Id))
	case i.Doc.ChainId != ctx.ChainID():
		// A chain started from another's exported state must not perform
		// what was signed for the first.
		return pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrNotAllowed, "intent %s is for chain %s", i.Id, i.Doc.ChainId))
	case rule == types.FillRule_FILL_RULE_EXACT && !quantity.Equal(i.Doc.Quantity):
		return pledgeway.Terminal(errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "intent %s must be filled with exactly %s", i.Id, i.Doc.Quantity))
	case quantity.GT(i.Remaining):
		return pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrInsufficient, "intent %s has %s left", i.Id, i.Remaining))
	case !i.Doc.AllowsExecutor(executor):
		// Another executor may still run the same command.
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s may not fill intent %s", executor, i.Id)
	case ctx.BlockTime().Unix() < i.Doc.NotBeforeUnixTime:
		return errorsmod.Wrapf(pledgeway.ErrState, "intent %s starts at %d", i.Id, i.Doc.NotBeforeUnixTime)
	}
	return nil
}
