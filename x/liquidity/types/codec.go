package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgCreateMandate{}, "liquidity/MsgCreateMandate", nil)
	c.RegisterConcrete(&MsgScheduleConfig{}, "liquidity/MsgScheduleConfig", nil)
	c.RegisterConcrete(&MsgCancelConfig{}, "liquidity/MsgCancelConfig", nil)
	c.RegisterConcrete(&MsgProposePlan{}, "liquidity/MsgProposePlan", nil)
	c.RegisterConcrete(&MsgApprovePlan{}, "liquidity/MsgApprovePlan", nil)
	c.RegisterConcrete(&MsgCancelPlan{}, "liquidity/MsgCancelPlan", nil)
	c.RegisterConcrete(&MsgSetStopped{}, "liquidity/MsgSetStopped", nil)
	c.RegisterConcrete(&MsgTick{}, "liquidity/MsgTick", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "liquidity/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgCreateMandate{}, &MsgScheduleConfig{}, &MsgCancelConfig{}, &MsgProposePlan{},
		&MsgApprovePlan{}, &MsgCancelPlan{}, &MsgSetStopped{}, &MsgTick{},
		&MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
