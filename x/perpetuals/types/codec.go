package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgCreateMarket{}, "perpetuals/MsgCreateMarket", nil)
	c.RegisterConcrete(&MsgActivateMarket{}, "perpetuals/MsgActivateMarket", nil)
	c.RegisterConcrete(&MsgProposeConfig{}, "perpetuals/MsgProposeConfig", nil)
	c.RegisterConcrete(&MsgApproveConfig{}, "perpetuals/MsgApproveConfig", nil)
	c.RegisterConcrete(&MsgCancelConfig{}, "perpetuals/MsgCancelConfig", nil)
	c.RegisterConcrete(&MsgFundInsurance{}, "perpetuals/MsgFundInsurance", nil)
	c.RegisterConcrete(&MsgWithdrawInsurance{}, "perpetuals/MsgWithdrawInsurance", nil)
	c.RegisterConcrete(&MsgDeposit{}, "perpetuals/MsgDeposit", nil)
	c.RegisterConcrete(&MsgWithdraw{}, "perpetuals/MsgWithdraw", nil)
	c.RegisterConcrete(&MsgSettleFills{}, "perpetuals/MsgSettleFills", nil)
	c.RegisterConcrete(&MsgCancelOrder{}, "perpetuals/MsgCancelOrder", nil)
	c.RegisterConcrete(&MsgLiquidate{}, "perpetuals/MsgLiquidate", nil)
	c.RegisterConcrete(&MsgSettleLoss{}, "perpetuals/MsgSettleLoss", nil)
	c.RegisterConcrete(&MsgAccrueFunding{}, "perpetuals/MsgAccrueFunding", nil)
	c.RegisterConcrete(&MsgEndMarket{}, "perpetuals/MsgEndMarket", nil)
	c.RegisterConcrete(&MsgSetFinalPrice{}, "perpetuals/MsgSetFinalPrice", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "perpetuals/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgCreateMarket{},
		&MsgActivateMarket{},
		&MsgProposeConfig{},
		&MsgApproveConfig{},
		&MsgCancelConfig{},
		&MsgFundInsurance{},
		&MsgWithdrawInsurance{},
		&MsgDeposit{},
		&MsgWithdraw{},
		&MsgSettleFills{},
		&MsgCancelOrder{},
		&MsgLiquidate{},
		&MsgSettleLoss{},
		&MsgAccrueFunding{},
		&MsgEndMarket{},
		&MsgSetFinalPrice{},
		&MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
