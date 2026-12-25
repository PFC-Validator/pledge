package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgSetAsset{}, "marketdata/MsgSetAsset", nil)
	c.RegisterConcrete(&MsgSetSource{}, "marketdata/MsgSetSource", nil)
	c.RegisterConcrete(&MsgRetireSource{}, "marketdata/MsgRetireSource", nil)
	c.RegisterConcrete(&MsgSetCalendar{}, "marketdata/MsgSetCalendar", nil)
	c.RegisterConcrete(&MsgSetHalt{}, "marketdata/MsgSetHalt", nil)
	c.RegisterConcrete(&MsgSetPin{}, "marketdata/MsgSetPin", nil)
	c.RegisterConcrete(&MsgSetSimulatedPool{}, "marketdata/MsgSetSimulatedPool", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "marketdata/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgSetAsset{}, &MsgSetSource{}, &MsgRetireSource{}, &MsgSetCalendar{},
		&MsgSetHalt{}, &MsgSetPin{}, &MsgSetSimulatedPool{}, &MsgUpdateParams{})
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
