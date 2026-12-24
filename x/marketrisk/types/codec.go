package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgCreateMarket{}, "marketrisk/MsgCreateMarket", nil)
	c.RegisterConcrete(&MsgProposeConfig{}, "marketrisk/MsgProposeConfig", nil)
	c.RegisterConcrete(&MsgApproveConfig{}, "marketrisk/MsgApproveConfig", nil)
	c.RegisterConcrete(&MsgCancelConfig{}, "marketrisk/MsgCancelConfig", nil)
	c.RegisterConcrete(&MsgSupply{}, "marketrisk/MsgSupply", nil)
	c.RegisterConcrete(&MsgRedeem{}, "marketrisk/MsgRedeem", nil)
	c.RegisterConcrete(&MsgFundReserve{}, "marketrisk/MsgFundReserve", nil)
	c.RegisterConcrete(&MsgCoverDeficit{}, "marketrisk/MsgCoverDeficit", nil)
	c.RegisterConcrete(&MsgWithdrawReserve{}, "marketrisk/MsgWithdrawReserve", nil)
	c.RegisterConcrete(&MsgDepositCollateral{}, "marketrisk/MsgDepositCollateral", nil)
	c.RegisterConcrete(&MsgWithdrawCollateral{}, "marketrisk/MsgWithdrawCollateral", nil)
	c.RegisterConcrete(&MsgBorrow{}, "marketrisk/MsgBorrow", nil)
	c.RegisterConcrete(&MsgRepay{}, "marketrisk/MsgRepay", nil)
	c.RegisterConcrete(&MsgWithdrawCredit{}, "marketrisk/MsgWithdrawCredit", nil)
	c.RegisterConcrete(&MsgLiquidate{}, "marketrisk/MsgLiquidate", nil)
	c.RegisterConcrete(&MsgMarkPosition{}, "marketrisk/MsgMarkPosition", nil)
	c.RegisterConcrete(&MsgProposeEvent{}, "marketrisk/MsgProposeEvent", nil)
	c.RegisterConcrete(&MsgApproveEvent{}, "marketrisk/MsgApproveEvent", nil)
	c.RegisterConcrete(&MsgCancelEvent{}, "marketrisk/MsgCancelEvent", nil)
	c.RegisterConcrete(&MsgSetFinalPrice{}, "marketrisk/MsgSetFinalPrice", nil)
	c.RegisterConcrete(&MsgSettlePosition{}, "marketrisk/MsgSettlePosition", nil)
	c.RegisterConcrete(&MsgObserve{}, "marketrisk/MsgObserve", nil)
	c.RegisterConcrete(&MsgReconcile{}, "marketrisk/MsgReconcile", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "marketrisk/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgCreateMarket{},
		&MsgProposeConfig{},
		&MsgApproveConfig{},
		&MsgCancelConfig{},
		&MsgSupply{},
		&MsgRedeem{},
		&MsgFundReserve{},
		&MsgCoverDeficit{},
		&MsgWithdrawReserve{},
		&MsgDepositCollateral{},
		&MsgWithdrawCollateral{},
		&MsgBorrow{},
		&MsgRepay{},
		&MsgWithdrawCredit{},
		&MsgLiquidate{},
		&MsgMarkPosition{},
		&MsgProposeEvent{},
		&MsgApproveEvent{},
		&MsgCancelEvent{},
		&MsgSetFinalPrice{},
		&MsgSettlePosition{},
		&MsgObserve{},
		&MsgReconcile{},
		&MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
