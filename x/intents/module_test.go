package intents_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/intents"
	"github.com/terra-money/core/v2/x/intents/types"
)

func TestModuleBasics(t *testing.T) {
	cfg := testutil.MakeTestEncodingConfig(intents.AppModuleBasic{})
	require.NoError(t, cfg.InterfaceRegistry.SigningContext().Validate())
	require.NoError(t, msgservice.ValidateProtoAnnotations(cfg.InterfaceRegistry))

	signer := sdk.AccAddress(make([]byte, 20))
	for _, msg := range []sdk.Msg{
		&types.MsgRegisterType{Publisher: signer.String()}, &types.MsgDeprecateType{Publisher: signer.String()},
		&types.MsgSubmitIntent{Submitter: signer.String(), Doc: types.IntentDoc{Quantity: sdkmath.OneInt()}},
		&types.MsgFill{Executor: signer.String(), Quantity: sdkmath.OneInt()},
		&types.MsgCancelIntent{Principal: signer.String()}, &types.MsgExpireIntent{Signer: signer.String()},
		&types.MsgUpdateParams{Authority: signer.String()},
	} {
		signers, _, err := cfg.Codec.GetMsgV1Signers(msg)
		require.NoError(t, err)
		require.Equal(t, [][]byte{signer}, signers)
		_, err = cfg.Amino.MarshalJSON(msg)
		require.NoError(t, err)
	}

	raw := intents.AppModuleBasic{}.DefaultGenesis(cfg.Codec)
	require.NoError(t, intents.AppModuleBasic{}.ValidateGenesis(cfg.Codec, cfg.TxConfig, raw))
}
