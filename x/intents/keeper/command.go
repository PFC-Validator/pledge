package keeper

import (
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

type commandHandler struct{ k *Keeper }

// CommandHandler lets x/topics fill intents. It is registered there under
// expected.HandlerIntentFill.
func (k *Keeper) CommandHandler() expected.CommandHandler { return commandHandler{k} }

func decodeCommand(body []byte) (types.FillCommand, error) {
	var c types.FillCommand
	if err := pledgeway.DecodeCanonical(body, &c); err != nil {
		return c, pledgeway.Terminal(err)
	}
	return c, pledgeway.Terminal(c.Validate())
}

// Validate checks the body. The intent may still be submitted after the
// command is queued, so its absence is no error here.
func (h commandHandler) Validate(_ sdk.Context, _ uint32, body []byte) error {
	_, err := decodeCommand(body)
	return err
}

// Handle fills the intent as the executor. A command does not name its
// executor, so once the fill is committed any executor gets its effects.
func (h commandHandler) Handle(ctx sdk.Context, req expected.CommandRequest) ([]pledgeway.EffectRef, error) {
	c, err := decodeCommand(req.Body)
	if err != nil {
		return nil, err
	}
	fill, found, err := h.k.storedFill(ctx, c)
	if err != nil {
		return nil, err
	}
	if !found {
		if fill, _, err = h.k.Fill(ctx, req.Executor, c); err != nil {
			return nil, err
		}
	}
	return fill.Effects, nil
}
