package marketapps_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/marketapps"
	"github.com/terra-money/core/v2/x/marketapps/types"
)

func TestModuleBasics(t *testing.T) {
	cfg := testutil.MakeTestEncodingConfig(marketapps.AppModuleBasic{})
	require.NoError(t, cfg.InterfaceRegistry.SigningContext().Validate())
	require.NoError(t, msgservice.ValidateProtoAnnotations(cfg.InterfaceRegistry))

	signer := sdk.AccAddress(make([]byte, 20))
	for _, msg := range []sdk.Msg{
		&types.MsgPublishVersion{Owner: signer.String()},
		&types.MsgRetireVersion{Owner: signer.String()},
		&types.MsgSetListing{Authority: signer.String()},
		&types.MsgUpdateParams{Authority: signer.String()},
	} {
		signers, _, err := cfg.Codec.GetMsgV1Signers(msg)
		require.NoError(t, err)
		require.Equal(t, [][]byte{signer}, signers)
		_, err = cfg.Amino.MarshalJSON(msg)
		require.NoError(t, err)
	}

	raw := marketapps.AppModuleBasic{}.DefaultGenesis(cfg.Codec)
	require.NoError(t, marketapps.AppModuleBasic{}.ValidateGenesis(cfg.Codec, cfg.TxConfig, raw))
}
