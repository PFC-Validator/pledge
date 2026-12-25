package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgRegisterType{}, "intents/MsgRegisterType", nil)
	c.RegisterConcrete(&MsgDeprecateType{}, "intents/MsgDeprecateType", nil)
	c.RegisterConcrete(&MsgSubmitIntent{}, "intents/MsgSubmitIntent", nil)
	c.RegisterConcrete(&MsgFill{}, "intents/MsgFill", nil)
	c.RegisterConcrete(&MsgCancelIntent{}, "intents/MsgCancelIntent", nil)
	c.RegisterConcrete(&MsgExpireIntent{}, "intents/MsgExpireIntent", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "intents/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgRegisterType{}, &MsgDeprecateType{}, &MsgSubmitIntent{}, &MsgFill{},
		&MsgCancelIntent{}, &MsgExpireIntent{}, &MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
