package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgCreateProgram{}, "incentives/MsgCreateProgram", nil)
	c.RegisterConcrete(&MsgAddGauge{}, "incentives/MsgAddGauge", nil)
	c.RegisterConcrete(&MsgSchedulePlan{}, "incentives/MsgSchedulePlan", nil)
	c.RegisterConcrete(&MsgFund{}, "incentives/MsgFund", nil)
	c.RegisterConcrete(&MsgWithdraw{}, "incentives/MsgWithdraw", nil)
	c.RegisterConcrete(&MsgSetPaused{}, "incentives/MsgSetPaused", nil)
	c.RegisterConcrete(&MsgRetireGauge{}, "incentives/MsgRetireGauge", nil)
	c.RegisterConcrete(&MsgRetireProgram{}, "incentives/MsgRetireProgram", nil)
	c.RegisterConcrete(&MsgStake{}, "incentives/MsgStake", nil)
	c.RegisterConcrete(&MsgUnstake{}, "incentives/MsgUnstake", nil)
	c.RegisterConcrete(&MsgClaim{}, "incentives/MsgClaim", nil)
	c.RegisterConcrete(&MsgAdvance{}, "incentives/MsgAdvance", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "incentives/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgCreateProgram{}, &MsgAddGauge{}, &MsgSchedulePlan{}, &MsgFund{},
		&MsgWithdraw{}, &MsgSetPaused{}, &MsgRetireGauge{}, &MsgRetireProgram{},
		&MsgStake{}, &MsgUnstake{}, &MsgClaim{}, &MsgAdvance{},
		&MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
