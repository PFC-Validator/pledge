package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgCreateQueue{}, "liquidationqueue/MsgCreateQueue", nil)
	c.RegisterConcrete(&MsgPlaceBid{}, "liquidationqueue/MsgPlaceBid", nil)
	c.RegisterConcrete(&MsgActivateBid{}, "liquidationqueue/MsgActivateBid", nil)
	c.RegisterConcrete(&MsgRetractBid{}, "liquidationqueue/MsgRetractBid", nil)
	c.RegisterConcrete(&MsgRepriceBid{}, "liquidationqueue/MsgRepriceBid", nil)
	c.RegisterConcrete(&MsgClaimCollateral{}, "liquidationqueue/MsgClaimCollateral", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "liquidationqueue/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgCreateQueue{},
		&MsgPlaceBid{},
		&MsgActivateBid{},
		&MsgRetractBid{},
		&MsgRepriceBid{},
		&MsgClaimCollateral{},
		&MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
