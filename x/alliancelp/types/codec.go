package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgRegisterVenue{}, "alliancelp/MsgRegisterVenue", nil)
	c.RegisterConcrete(&MsgRetireVenue{}, "alliancelp/MsgRetireVenue", nil)
	c.RegisterConcrete(&MsgFund{}, "alliancelp/MsgFund", nil)
	c.RegisterConcrete(&MsgUnwind{}, "alliancelp/MsgUnwind", nil)
	c.RegisterConcrete(&MsgReturn{}, "alliancelp/MsgReturn", nil)
	c.RegisterConcrete(&MsgWindDown{}, "alliancelp/MsgWindDown", nil)
	c.RegisterConcrete(&MsgSettleHarvest{}, "alliancelp/MsgSettleHarvest", nil)
	c.RegisterConcrete(&MsgSweepUnrecognized{}, "alliancelp/MsgSweepUnrecognized", nil)
	c.RegisterConcrete(&MsgCreateSimulatedPool{}, "alliancelp/MsgCreateSimulatedPool", nil)
	c.RegisterConcrete(&MsgSetSimulatedPoolState{}, "alliancelp/MsgSetSimulatedPoolState", nil)
	c.RegisterConcrete(&MsgSimulatedProvide{}, "alliancelp/MsgSimulatedProvide", nil)
	c.RegisterConcrete(&MsgSimulatedWithdraw{}, "alliancelp/MsgSimulatedWithdraw", nil)
	c.RegisterConcrete(&MsgSimulatedSwap{}, "alliancelp/MsgSimulatedSwap", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "alliancelp/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgRegisterVenue{}, &MsgRetireVenue{}, &MsgFund{}, &MsgUnwind{},
		&MsgReturn{}, &MsgWindDown{}, &MsgSettleHarvest{}, &MsgSweepUnrecognized{},
		&MsgCreateSimulatedPool{}, &MsgSetSimulatedPoolState{}, &MsgSimulatedProvide{}, &MsgSimulatedWithdraw{},
		&MsgSimulatedSwap{}, &MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
