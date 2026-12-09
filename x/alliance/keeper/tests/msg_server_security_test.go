package tests_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/alliance/keeper"
	"github.com/terra-money/core/v2/x/alliance/types"
)

// Protobuf permits an omitted non-nullable custom coin to decode to its Go
// zero value. Message handlers must reject it before calling math.Int methods,
// which panic on an uninitialized amount.
func TestMessagesRejectMalformedCoinsWithoutPanicking(t *testing.T) {
	app, ctx := createTestContext(t)
	server := keeper.MsgServer{Keeper: app.AllianceKeeper}

	tests := []struct {
		name string
		call func() error
	}{
		{
			name: "delegate",
			call: func() error {
				_, err := server.Delegate(ctx, &types.MsgDelegate{Amount: sdk.Coin{}})
				return err
			},
		},
		{
			name: "redelegate",
			call: func() error {
				_, err := server.Redelegate(ctx, &types.MsgRedelegate{Amount: sdk.Coin{}})
				return err
			},
		},
		{
			name: "undelegate",
			call: func() error {
				_, err := server.Undelegate(ctx, &types.MsgUndelegate{Amount: sdk.Coin{}})
				return err
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.NotPanics(t, func() {
				require.Error(t, test.call())
			})
		})
	}
}
