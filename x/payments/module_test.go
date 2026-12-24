package payments_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
	"github.com/stretchr/testify/require"

	intentstypes "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/payments"
	"github.com/terra-money/core/v2/x/payments/types"
)

func TestModuleBasics(t *testing.T) {
	cfg := testutil.MakeTestEncodingConfig(payments.AppModuleBasic{})
	require.NoError(t, cfg.InterfaceRegistry.SigningContext().Validate())
	require.NoError(t, msgservice.ValidateProtoAnnotations(cfg.InterfaceRegistry))

	signer := sdk.AccAddress(make([]byte, 20))
	for _, msg := range []sdk.Msg{
		&types.MsgSettlePayment{Submitter: signer.String(), Doc: intentstypes.IntentDoc{Quantity: sdkmath.OneInt()}},
		&types.MsgSetOfferKey{Payee: signer.String()},
		&types.MsgUpdateParams{Authority: signer.String()},
	} {
		signers, _, err := cfg.Codec.GetMsgV1Signers(msg)
		require.NoError(t, err)
		require.Equal(t, [][]byte{signer}, signers)
		_, err = cfg.Amino.MarshalJSON(msg)
		require.NoError(t, err)
	}

	raw := payments.AppModuleBasic{}.DefaultGenesis(cfg.Codec)
	require.NoError(t, payments.AppModuleBasic{}.ValidateGenesis(cfg.Codec, cfg.TxConfig, raw))
}
