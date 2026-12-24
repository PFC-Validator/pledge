package keeper

import (
	"strconv"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/marketprivacy/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

func (k *Keeper) venue(ctx sdk.Context, id string) (types.Venue, error) {
	v, err := k.Venues.Get(ctx, id)
	return v, market.NotFound(err, "sealed market", id)
}

// checkVenue compares a venue with its market and its intent type. Neither
// can change later in what is compared here.
func (k *Keeper) checkVenue(ctx sdk.Context, v types.Venue) error {
	m, err := k.execution.Market(ctx, v.Market)
	if err != nil {
		return err
	}
	if m.Owner != v.Owner {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own market %s", v.Owner, m.Id)
	}
	// Otherwise the last batch could keep the next round from being settled.
	if m.BatchBlocks > v.Terms.CommitBlocks+v.Terms.RevealBlocks {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "market %s waits %d blocks between batches, which is longer than the commit and reveal phases", m.Id, m.BatchBlocks)
	}
	t, err := k.intents.GetType(ctx, v.Terms.IntentType, v.Terms.IntentVersion)
	if err != nil {
		return err
	}
	if t.Handler != expected.HandlerOrder || t.FillRule != intents.FillRule_FILL_RULE_PARTIAL {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "intents of %s are not orders", t.Name)
	}
	return nil
}

// checkTime requires a settle phase in which a round full of orders can be
// settled with the limits of today. It is not asked of exported venues, because
// the limits can have changed since.
func (k *Keeper) checkTime(ctx sdk.Context, v types.Venue, p types.Params) error {
	orders, err := k.execution.MaxBatchOrders(ctx)
	if err != nil {
		return err
	}
	if least := v.Terms.LeastSettleBlocks(p.MaxStep, orders); v.Terms.SettleBlocks < least {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "after %d blocks full of reveals a round can take %d blocks to settle, and settle_blocks is %d",
			v.Terms.RevealBlocks, least, v.Terms.SettleBlocks)
	}
	return nil
}

// RegisterVenue seals a market for good. The same request again changes
// nothing.
func (k *Keeper) RegisterVenue(ctx sdk.Context, msg *types.MsgRegisterVenue) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	v := types.Venue{Market: msg.Market, Owner: msg.Owner, Terms: msg.Terms, RegisteredHeight: ctx.BlockHeight()}
	if err := v.Validate(params); err != nil {
		return err
	}
	if old, found, err := market.Lookup(ctx, k.Venues, v.Market); err != nil {
		return err
	} else if found {
		if old.Owner != v.Owner || old.Terms != v.Terms {
			return errorsmod.Wrapf(pledgeway.ErrConflict, "market %s is sealed on other terms", v.Market)
		}
		return nil
	}
	if err := k.checkVenue(ctx, v); err != nil {
		return err
	}
	if err := k.checkTime(ctx, v, params); err != nil {
		return err
	}
	// An order that came in the open would sit in the book next to sealed ones.
	if m, err := k.execution.Market(ctx, v.Market); err != nil {
		return err
	} else if m.LastSequence > 0 {
		return errorsmod.Wrapf(pledgeway.ErrState, "market %s has had open orders", m.Id)
	}
	emit(ctx, types.EventVenueRegistered, v.Market)
	return k.Venues.Set(ctx, v.Market, v)
}

// SetVenueActive starts the venue's rounds with the next block, or stops new
// commitments. Orders that are already sealed can still be revealed and
// settled.
func (k *Keeper) SetVenueActive(ctx sdk.Context, msg *types.MsgSetVenueActive) error {
	if msg.Authority != k.authority {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s may activate a venue", k.authority)
	}
	v, err := k.venue(ctx, msg.Market)
	if err != nil {
		return err
	}
	if msg.Active {
		params, err := k.Params.Get(ctx)
		if err != nil {
			return err
		}
		if err := k.checkTime(ctx, v, params); err != nil {
			return err
		}
	}
	v.Active = msg.Active
	if v.Active && v.StartHeight == 0 {
		v.StartHeight = ctx.BlockHeight() + 1
	}
	emit(ctx, types.EventVenueActive, v.Market, attribute(types.AttributeActive, strconv.FormatBool(v.Active)))
	return k.Venues.Set(ctx, v.Market, v)
}
