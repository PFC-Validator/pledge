package agents_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/agents"
	"github.com/terra-money/core/v2/x/agents/types"
	intentstypes "github.com/terra-money/core/v2/x/intents/types"
)

func TestModuleBasics(t *testing.T) {
	cfg := testutil.MakeTestEncodingConfig(agents.AppModuleBasic{})
	require.NoError(t, cfg.InterfaceRegistry.SigningContext().Validate())
	require.NoError(t, msgservice.ValidateProtoAnnotations(cfg.InterfaceRegistry))

	signer := sdk.AccAddress(make([]byte, 20))
	for _, msg := range []sdk.Msg{
		&types.MsgSetAdministrator{Principal: signer.String()},
		&types.MsgGrantMandate{Granter: signer.String()},
		&types.MsgReduceMandate{Signer: signer.String()},
		&types.MsgRevokeMandate{Signer: signer.String()},
		&types.MsgSubmitDelegated{Submitter: signer.String(), Doc: intentstypes.IntentDoc{Quantity: sdkmath.OneInt()}},
		&types.MsgCancelDelegated{Delegate: signer.String()},
		&types.MsgUpdateParams{Authority: signer.String()},
	} {
		signers, _, err := cfg.Codec.GetMsgV1Signers(msg)
		require.NoError(t, err)
		require.Equal(t, [][]byte{signer}, signers)
		_, err = cfg.Amino.MarshalJSON(msg)
		require.NoError(t, err)
	}

	raw := agents.AppModuleBasic{}.DefaultGenesis(cfg.Codec)
	require.NoError(t, agents.AppModuleBasic{}.ValidateGenesis(cfg.Codec, cfg.TxConfig, raw))
}
