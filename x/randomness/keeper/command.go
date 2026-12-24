package keeper

import (
	"encoding/hex"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/randomness/beacon"
	"github.com/terra-money/core/v2/x/randomness/types"
)

type commandHandler struct{ k *Keeper }

// CommandHandler delivers a draw's result to a topic. It is registered there
// under expected.HandlerDrawResult. It writes nothing, and its effects depend
// only on the draw, so any number of deliveries report the same result.
func (k *Keeper) CommandHandler() expected.CommandHandler { return commandHandler{k} }

func (h commandHandler) decode(ctx sdk.Context, body []byte) (string, error) {
	var c types.DeliverDraw
	if err := pledgeway.DecodeCanonical(body, &c); err != nil {
		return "", pledgeway.Terminal(err)
	}
	params, err := h.k.Params.Get(ctx)
	if err != nil {
		return "", err
	}
	_, _, err = types.ValidateDraw(c.Draw, params.MaxIdLength)
	return c.Draw, pledgeway.Terminal(err)
}

// Validate checks the body. The draw may still be requested after the command
// is queued, so its absence is no error here.
func (h commandHandler) Validate(ctx sdk.Context, _ uint32, body []byte) error {
	_, err := h.decode(ctx, body)
	return err
}

func (h commandHandler) Handle(ctx sdk.Context, req expected.CommandRequest) ([]pledgeway.EffectRef, error) {
	id, err := h.decode(ctx, req.Body)
	if err != nil {
		return nil, err
	}
	d, err := h.k.draw(ctx, id)
	if err != nil {
		return nil, err
	}
	r, err := h.k.round(ctx, d.Request.Epoch, d.Request.Round)
	if err != nil {
		return nil, err
	}
	switch r.Status {
	case types.RoundStatus_ROUND_STATUS_READY:
	case types.RoundStatus_ROUND_STATUS_UNAVAILABLE:
		return nil, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrState, "the round of draw %s is unavailable", id))
	default:
		return nil, errorsmod.Wrapf(pledgeway.ErrHeld, "the round of draw %s is pending", id)
	}
	effect := func(kind, value string) pledgeway.EffectRef {
		return pledgeway.EffectRef{Module: types.ModuleName, Kind: kind, Id: value, Height: r.ResolvedHeight}
	}
	return []pledgeway.EffectRef{
		effect("draw", id),
		effect("seed", hex.EncodeToString(beacon.Seed(r.Output, d.Request.Commitment()))),
	}, nil
}
