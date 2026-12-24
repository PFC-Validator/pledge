package jobs_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/jobs"
	"github.com/terra-money/core/v2/x/jobs/types"
)

func TestModuleBasics(t *testing.T) {
	cfg := testutil.MakeTestEncodingConfig(jobs.AppModuleBasic{})
	require.NoError(t, cfg.InterfaceRegistry.SigningContext().Validate())
	require.NoError(t, msgservice.ValidateProtoAnnotations(cfg.InterfaceRegistry))

	signer := sdk.AccAddress(make([]byte, 20))
	for _, msg := range []sdk.Msg{
		&types.MsgCreateClock{Owner: signer.String()},
		&types.MsgCreateLedger{Owner: signer.String()},
		&types.MsgSetWeights{Owner: signer.String()},
		&types.MsgCreateJob{Owner: signer.String(), Terms: types.Terms{Reward: sdkmath.OneInt()}},
		&types.MsgFundJob{Owner: signer.String()},
		&types.MsgCancelJob{Owner: signer.String()},
		&types.MsgRunJob{Keeper: signer.String()},
		&types.MsgClaimShare{Member: signer.String()},
		&types.MsgUpdateParams{Authority: signer.String()},
	} {
		signers, _, err := cfg.Codec.GetMsgV1Signers(msg)
		require.NoError(t, err)
		require.Equal(t, [][]byte{signer}, signers)
		_, err = cfg.Amino.MarshalJSON(msg)
		require.NoError(t, err)
	}

	raw := jobs.AppModuleBasic{}.DefaultGenesis(cfg.Codec)
	require.NoError(t, jobs.AppModuleBasic{}.ValidateGenesis(cfg.Codec, cfg.TxConfig, raw))
}
