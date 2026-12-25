package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgSetScorecard{}, "scoring/MsgSetScorecard", nil)
	c.RegisterConcrete(&MsgRemoveScorecard{}, "scoring/MsgRemoveScorecard", nil)
	c.RegisterConcrete(&MsgSetWeights{}, "scoring/MsgSetWeights", nil)
	c.RegisterConcrete(&MsgRate{}, "scoring/MsgRate", nil)
	c.RegisterConcrete(&MsgSetPools{}, "scoring/MsgSetPools", nil)
	c.RegisterConcrete(&MsgSetAllianceGauge{}, "scoring/MsgSetAllianceGauge", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "scoring/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgSetScorecard{}, &MsgRemoveScorecard{}, &MsgSetWeights{}, &MsgRate{},
		&MsgSetPools{}, &MsgSetAllianceGauge{}, &MsgUpdateParams{})
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
