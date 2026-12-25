package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgRegisterTarget{}, "ticker/MsgRegisterTarget", nil)
	c.RegisterConcrete(&MsgUpdateTarget{}, "ticker/MsgUpdateTarget", nil)
	c.RegisterConcrete(&MsgRemoveTarget{}, "ticker/MsgRemoveTarget", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "ticker/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgRegisterTarget{}, &MsgUpdateTarget{}, &MsgRemoveTarget{}, &MsgUpdateParams{})
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
