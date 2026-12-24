package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgRegisterVenue{}, "marketprivacy/MsgRegisterVenue", nil)
	c.RegisterConcrete(&MsgSetVenueActive{}, "marketprivacy/MsgSetVenueActive", nil)
	c.RegisterConcrete(&MsgCommit{}, "marketprivacy/MsgCommit", nil)
	c.RegisterConcrete(&MsgReveal{}, "marketprivacy/MsgReveal", nil)
	c.RegisterConcrete(&MsgAdvance{}, "marketprivacy/MsgAdvance", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "marketprivacy/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgRegisterVenue{}, &MsgSetVenueActive{}, &MsgCommit{}, &MsgReveal{}, &MsgAdvance{}, &MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
