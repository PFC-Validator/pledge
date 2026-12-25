package keeper

import (
	"context"
	"errors"
	"fmt"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/topics/types"
)

// Outcomes a TestCommand can ask for.
const (
	outcomeSucceed = "succeed"
	outcomeReject  = "reject"
	outcomeRetry   = "retry"
)

type testHandler struct{ k *Keeper }

// TestHandler returns the handler that only counts. Register it on test
// networks alone.
func (k *Keeper) TestHandler() expected.CommandHandler { return testHandler{k} }

func (testHandler) decode(body []byte) (types.TestCommand, error) {
	var c types.TestCommand
	if err := pledgeway.DecodeCanonical(body, &c); err != nil {
		return c, err
	}
	switch c.Outcome {
	case outcomeSucceed, outcomeReject, outcomeRetry:
	default:
		return c, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "outcome must be succeed, reject or retry")
	}
	return c, pledgeway.ValidateID(c.Key, types.MaxIDLength)
}

func (h testHandler) Validate(_ sdk.Context, _ uint32, body []byte) error {
	_, err := h.decode(body)
	return err
}

// Handle counts first and fails afterwards, which shows that the write of a
// failed command is discarded.
func (h testHandler) Handle(ctx sdk.Context, req expected.CommandRequest) ([]pledgeway.EffectRef, error) {
	c, err := h.decode(req.Body)
	if err != nil {
		return nil, pledgeway.Terminal(err)
	}
	count, err := h.k.testCount(ctx, c.Key)
	if err != nil {
		return nil, err
	}
	count++
	if err := h.k.TestCounts.Set(ctx, c.Key, count); err != nil {
		return nil, err
	}
	switch c.Outcome {
	case outcomeReject:
		return nil, pledgeway.Terminal(errorsmod.Wrap(pledgeway.ErrState, "the test asked for a rejection"))
	case outcomeRetry:
		return nil, errorsmod.Wrap(pledgeway.ErrHeld, "the test asked for a retry")
	}
	return []pledgeway.EffectRef{pledgeway.NewEffect(ctx, types.ModuleName, "test_count", fmt.Sprintf("%s/%d", c.Key, count))}, nil
}

func (k *Keeper) testCount(ctx context.Context, key string) (uint64, error) {
	n, err := k.TestCounts.Get(ctx, key)
	if errors.Is(err, collections.ErrNotFound) {
		return 0, nil
	}
	return n, err
}
