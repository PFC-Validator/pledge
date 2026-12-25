package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgPublishVersion{}, "marketapps/MsgPublishVersion", nil)
	c.RegisterConcrete(&MsgRetireVersion{}, "marketapps/MsgRetireVersion", nil)
	c.RegisterConcrete(&MsgSetListing{}, "marketapps/MsgSetListing", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "marketapps/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil), &MsgPublishVersion{}, &MsgRetireVersion{}, &MsgSetListing{}, &MsgUpdateParams{})
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
