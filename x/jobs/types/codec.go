package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgCreateClock{}, "jobs/MsgCreateClock", nil)
	c.RegisterConcrete(&MsgCreateLedger{}, "jobs/MsgCreateLedger", nil)
	c.RegisterConcrete(&MsgSetWeights{}, "jobs/MsgSetWeights", nil)
	c.RegisterConcrete(&MsgCreateJob{}, "jobs/MsgCreateJob", nil)
	c.RegisterConcrete(&MsgFundJob{}, "jobs/MsgFundJob", nil)
	c.RegisterConcrete(&MsgCancelJob{}, "jobs/MsgCancelJob", nil)
	c.RegisterConcrete(&MsgRunJob{}, "jobs/MsgRunJob", nil)
	c.RegisterConcrete(&MsgClaimShare{}, "jobs/MsgClaimShare", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "jobs/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgCreateClock{},
		&MsgCreateLedger{},
		&MsgSetWeights{},
		&MsgCreateJob{},
		&MsgFundJob{},
		&MsgCancelJob{},
		&MsgRunJob{},
		&MsgClaimShare{},
		&MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
