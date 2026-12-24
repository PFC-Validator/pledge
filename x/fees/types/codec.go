package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgSetSchedule{}, "fees/MsgSetSchedule", nil)
	c.RegisterConcrete(&MsgCancelSchedule{}, "fees/MsgCancelSchedule", nil)
	c.RegisterConcrete(&MsgSetPolicy{}, "fees/MsgSetPolicy", nil)
	c.RegisterConcrete(&MsgCancelPolicy{}, "fees/MsgCancelPolicy", nil)
	c.RegisterConcrete(&MsgClosePeriod{}, "fees/MsgClosePeriod", nil)
	c.RegisterConcrete(&MsgReleaseAward{}, "fees/MsgReleaseAward", nil)
	c.RegisterConcrete(&MsgSetPaused{}, "fees/MsgSetPaused", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "fees/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgSetSchedule{}, &MsgCancelSchedule{}, &MsgSetPolicy{}, &MsgCancelPolicy{},
		&MsgClosePeriod{}, &MsgReleaseAward{}, &MsgSetPaused{}, &MsgUpdateParams{})
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
