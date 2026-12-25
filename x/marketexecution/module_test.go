package marketexecution_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/marketexecution"
	"github.com/terra-money/core/v2/x/marketexecution/types"
)

func TestModuleBasics(t *testing.T) {
	cfg := testutil.MakeTestEncodingConfig(marketexecution.AppModuleBasic{})
	require.NoError(t, cfg.InterfaceRegistry.SigningContext().Validate())
	require.NoError(t, msgservice.ValidateProtoAnnotations(cfg.InterfaceRegistry))

	signer := sdk.AccAddress(make([]byte, 20))
	one := sdkmath.OneInt()
	for _, msg := range []sdk.Msg{
		&types.MsgCreateMarket{Owner: signer.String(), Lot: one, Tick: one},
		&types.MsgPauseMarket{Owner: signer.String()},
		&types.MsgSetMinLots{Owner: signer.String()},
		&types.MsgSettleBatch{Executor: signer.String()},
		&types.MsgSettleQuote{Executor: signer.String()},
		&types.MsgCancelOrder{Principal: signer.String()},
		&types.MsgResumeOrder{Principal: signer.String()},
		&types.MsgUpdateParams{Authority: signer.String()},
	} {
		signers, _, err := cfg.Codec.GetMsgV1Signers(msg)
		require.NoError(t, err)
		require.Equal(t, [][]byte{signer}, signers)
		_, err = cfg.Amino.MarshalJSON(msg)
		require.NoError(t, err)
	}

	raw := marketexecution.AppModuleBasic{}.DefaultGenesis(cfg.Codec)
	require.NoError(t, marketexecution.AppModuleBasic{}.ValidateGenesis(cfg.Codec, cfg.TxConfig, raw))
}
