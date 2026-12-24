package keeper

import (
	"strings"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

func stateName(s types.IntentState) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), "INTENT_STATE_"))
}

// closed tells the handler that nothing more can be filled. Its callers have
// stored the closed state, and a closed intent never reopens, so it runs
// once for an intent.
func closed(ctx sdk.Context, h expected.IntentHandler, i types.Intent) error {
	if err := h.Closed(busy(ctx, i.Id), i); err != nil {
		return err
	}
	emit(ctx, types.EventClosed, i.Id,
		sdk.NewAttribute(types.AttributeState, stateName(i.State)),
		sdk.NewAttribute(types.AttributeRemaining, i.Remaining.String()),
	)
	return nil
}

// closeUnfilled ends an open intent. What was not filled stays on the record
// as remaining, and can no longer be used.
func (k *Keeper) closeUnfilled(ctx sdk.Context, i types.Intent, state types.IntentState) error {
	if err := refuseReentry(ctx, i.Id); err != nil {
		return err
	}
	if !i.IsOpen() {
		return errorsmod.Wrapf(pledgeway.ErrState, "intent %s is already %s", i.Id, stateName(i.State))
	}
	_, h, err := k.handlerOf(ctx, i)
	if err != nil {
		return err
	}
	i.State, i.ClosedHeight = state, ctx.BlockHeight()
	return atomically(ctx, func(ctx sdk.Context) error {
		if err := k.Intents.Set(ctx, i.Id, i); err != nil {
			return err
		}
		return closed(ctx, h, i)
	})
}

// Cancel withdraws the unfilled part and returns it. Committed fills stay.
func (k *Keeper) Cancel(ctx sdk.Context, principal, id string) (sdkmath.Int, error) {
	i, err := k.GetIntent(ctx, id)
	if err != nil {
		return sdkmath.Int{}, err
	}
	if i.Doc.Principal != principal {
		return sdkmath.Int{}, errorsmod.Wrap(pledgeway.ErrUnauthorized, "only the principal may cancel an intent")
	}
	if err := k.closeUnfilled(ctx, i, types.IntentState_INTENT_STATE_CANCELLED); err != nil {
		return sdkmath.Int{}, err
	}
	return i.Remaining, nil
}

// Expire closes an intent whose deadline has come.
func (k *Keeper) Expire(ctx sdk.Context, id string) error {
	i, err := k.GetIntent(ctx, id)
	if err != nil {
		return err
	}
	if i.IsOpen() && !i.Doc.Deadline.Reached(ctx) {
		return errorsmod.Wrapf(pledgeway.ErrState, "the deadline of intent %s has not come", id)
	}
	return k.closeUnfilled(ctx, i, types.IntentState_INTENT_STATE_EXPIRED)
}
