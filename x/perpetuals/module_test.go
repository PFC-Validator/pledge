package perpetuals_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/perpetuals"
	"github.com/terra-money/core/v2/x/perpetuals/types"
)

func TestModuleBasics(t *testing.T) {
	cfg := testutil.MakeTestEncodingConfig(perpetuals.AppModuleBasic{})
	require.NoError(t, cfg.InterfaceRegistry.SigningContext().Validate())
	require.NoError(t, msgservice.ValidateProtoAnnotations(cfg.InterfaceRegistry))

	signer := sdk.AccAddress(make([]byte, 20))
	a, one := signer.String(), sdkmath.OneInt()
	for _, msg := range []sdk.Msg{
		&types.MsgCreateMarket{Owner: a, Terms: types.Terms{Lot: one, Tick: one}, Config: types.Config{MinInsurance: one, LiquidationCost: one}},
		&types.MsgActivateMarket{Authority: a},
		&types.MsgProposeConfig{Owner: a, Config: types.Config{MinInsurance: one, LiquidationCost: one}},
		&types.MsgApproveConfig{RiskAuthority: a},
		&types.MsgCancelConfig{Signer: a},
		&types.MsgFundInsurance{Payer: a, Amount: one},
		&types.MsgWithdrawInsurance{Owner: a},
		&types.MsgDeposit{Payer: a, Amount: one},
		&types.MsgWithdraw{Trader: a, Amount: one},
		&types.MsgSettleFills{Executor: a},
		&types.MsgCancelOrder{Trader: a},
		&types.MsgLiquidate{Liquidator: a},
		&types.MsgSettleLoss{Signer: a},
		&types.MsgAccrueFunding{Signer: a},
		&types.MsgEndMarket{Authority: a},
		&types.MsgSetFinalPrice{SettlementAuthority: a},
		&types.MsgUpdateParams{Authority: a},
	} {
		signers, _, err := cfg.Codec.GetMsgV1Signers(msg)
		require.NoError(t, err)
		require.Equal(t, [][]byte{signer}, signers)
		_, err = cfg.Amino.MarshalJSON(msg)
		require.NoError(t, err)
	}

	raw := perpetuals.AppModuleBasic{}.DefaultGenesis(cfg.Codec)
	require.NoError(t, perpetuals.AppModuleBasic{}.ValidateGenesis(cfg.Codec, cfg.TxConfig, raw))
	require.Contains(t, string(raw), `"markets":[]`, "no market exists by default")
}
