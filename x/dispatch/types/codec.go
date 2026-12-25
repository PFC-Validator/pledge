package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgRegisterBinding{}, "dispatch/MsgRegisterBinding", nil)
	c.RegisterConcrete(&MsgAcceptBinding{}, "dispatch/MsgAcceptBinding", nil)
	c.RegisterConcrete(&MsgDisableBinding{}, "dispatch/MsgDisableBinding", nil)
	c.RegisterConcrete(&MsgSendCall{}, "dispatch/MsgSendCall", nil)
	c.RegisterConcrete(&MsgCancelCall{}, "dispatch/MsgCancelCall", nil)
	c.RegisterConcrete(&MsgRequeueCall{}, "dispatch/MsgRequeueCall", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "dispatch/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgRegisterBinding{}, &MsgAcceptBinding{}, &MsgDisableBinding{}, &MsgSendCall{},
		&MsgCancelCall{}, &MsgRequeueCall{}, &MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
