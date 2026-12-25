package pledgeway_test

import (
	"fmt"
	"testing"

	errorsmod "cosmossdk.io/errors"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/pledgeway"
)

func TestTerminalKeepsTheRegisteredCode(t *testing.T) {
	err := fmt.Errorf("outer: %w", pledgeway.Terminal(errorsmod.Wrap(pledgeway.ErrExpired, "intent")))
	require.True(t, pledgeway.IsTerminal(err))
	require.ErrorIs(t, err, pledgeway.ErrExpired)
	require.False(t, pledgeway.IsTerminal(pledgeway.ErrHeld))
	require.NoError(t, pledgeway.Terminal(nil))

	space, code, _ := errorsmod.ABCIInfo(pledgeway.Terminal(errorsmod.Wrap(pledgeway.ErrExpired, "intent")), false)
	require.Equal(t, pledgeway.ErrExpired.Codespace(), space)
	require.Equal(t, pledgeway.ErrExpired.ABCICode(), code)
}

func TestReasonsSurviveWrapping(t *testing.T) {
	held := pledgeway.WithReasons(errorsmod.Wrap(pledgeway.ErrHeld, "vault"), "paused", "feed_stale")
	err := errorsmod.Wrap(fmt.Errorf("consume: %w", held), "fund")
	require.Equal(t, []string{"paused", "feed_stale"}, pledgeway.Reasons(err))
	require.ErrorIs(t, err, pledgeway.ErrHeld)
	_, code, _ := errorsmod.ABCIInfo(errorsmod.Wrap(held, "fund"), false)
	require.Equal(t, pledgeway.ErrHeld.ABCICode(), code)
	require.Nil(t, pledgeway.Reasons(pledgeway.ErrHeld))
	require.NoError(t, pledgeway.WithReasons(nil, "paused"))
}
