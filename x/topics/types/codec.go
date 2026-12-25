package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgCreateTopic{}, "topics/MsgCreateTopic", nil)
	c.RegisterConcrete(&MsgUpdateTopic{}, "topics/MsgUpdateTopic", nil)
	c.RegisterConcrete(&MsgPublishEvent{}, "topics/MsgPublishEvent", nil)
	c.RegisterConcrete(&MsgEnqueue{}, "topics/MsgEnqueue", nil)
	c.RegisterConcrete(&MsgExecute{}, "topics/MsgExecute", nil)
	c.RegisterConcrete(&MsgCancelCommand{}, "topics/MsgCancelCommand", nil)
	c.RegisterConcrete(&MsgExpireCommand{}, "topics/MsgExpireCommand", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "topics/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgCreateTopic{}, &MsgUpdateTopic{}, &MsgPublishEvent{}, &MsgEnqueue{}, &MsgExecute{},
		&MsgCancelCommand{}, &MsgExpireCommand{}, &MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
