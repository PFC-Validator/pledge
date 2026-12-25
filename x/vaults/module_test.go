package vaults_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
	"github.com/stretchr/testify/require"

	"github.com/terra-money/core/v2/x/vaults"
	"github.com/terra-money/core/v2/x/vaults/types"
)

func TestModuleBasics(t *testing.T) {
	cfg := testutil.MakeTestEncodingConfig(vaults.AppModuleBasic{})
	require.NoError(t, cfg.InterfaceRegistry.SigningContext().Validate())
	require.NoError(t, msgservice.ValidateProtoAnnotations(cfg.InterfaceRegistry))

	signer := sdk.AccAddress(make([]byte, 20))
	one := sdkmath.OneInt()
	coin := sdk.NewCoin("utestusd", one)
	for _, msg := range []sdk.Msg{
		&types.MsgCreatePool{Manager: signer.String(), Terms: types.Terms{MaxAssets: one, MinDeposit: one, MaxDailyTrade: one}},
		&types.MsgDeposit{Owner: signer.String(), Amount: coin, MinShares: one},
		&types.MsgRedeem{Owner: signer.String(), Shares: one, MinAmount: one},
		&types.MsgRedeemInKind{Owner: signer.String(), Shares: one},
		&types.MsgCancelRequest{Owner: signer.String()},
		&types.MsgClaim{Signer: signer.String()},
		&types.MsgSetLine{Manager: signer.String(), Ceiling: one},
		&types.MsgDraw{Borrower: signer.String(), Amount: one},
		&types.MsgRepay{Payer: signer.String(), Amount: one},
		&types.MsgWriteOff{Signer: signer.String()},
		&types.MsgFundReserve{Sponsor: signer.String(), Amount: one},
		&types.MsgCloseDeposits{Manager: signer.String()},
		&types.MsgCreateIssuer{Owner: signer.String(), Ceiling: one},
		&types.MsgSetMinter{Owner: signer.String(), Ceiling: one},
		&types.MsgMint{Minter: signer.String(), Amount: one},
		&types.MsgBurn{Minter: signer.String(), Amount: one},
		&types.MsgUpdateParams{Authority: signer.String()},
	} {
		signers, _, err := cfg.Codec.GetMsgV1Signers(msg)
		require.NoError(t, err)
		require.Equal(t, [][]byte{signer}, signers)
		_, err = cfg.Amino.MarshalJSON(msg)
		require.NoError(t, err)
	}

	// The manager and the counterparty both sign a trade.
	other := sdk.AccAddress(append(make([]byte, 19), 1))
	signers, _, err := cfg.Codec.GetMsgV1Signers(&types.MsgTrade{Manager: signer.String(), Counterparty: other.String(), Pay: coin, Receive: coin})
	require.NoError(t, err)
	require.Equal(t, [][]byte{signer, other}, signers)

	raw := vaults.AppModuleBasic{}.DefaultGenesis(cfg.Codec)
	require.NoError(t, vaults.AppModuleBasic{}.ValidateGenesis(cfg.Codec, cfg.TxConfig, raw))
}
