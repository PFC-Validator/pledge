package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgOpenObligation{}, "obligations/MsgOpenObligation", nil)
	c.RegisterConcrete(&MsgApprove{}, "obligations/MsgApprove", nil)
	c.RegisterConcrete(&MsgCancelObligation{}, "obligations/MsgCancelObligation", nil)
	c.RegisterConcrete(&MsgRecordCollection{}, "obligations/MsgRecordCollection", nil)
	c.RegisterConcrete(&MsgTransfer{}, "obligations/MsgTransfer", nil)
	c.RegisterConcrete(&MsgRecordRemittance{}, "obligations/MsgRecordRemittance", nil)
	c.RegisterConcrete(&MsgDispute{}, "obligations/MsgDispute", nil)
	c.RegisterConcrete(&MsgResolve{}, "obligations/MsgResolve", nil)
	c.RegisterConcrete(&MsgAdjust{}, "obligations/MsgAdjust", nil)
	c.RegisterConcrete(&MsgClose{}, "obligations/MsgClose", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "obligations/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgOpenObligation{}, &MsgApprove{}, &MsgCancelObligation{}, &MsgRecordCollection{},
		&MsgTransfer{}, &MsgRecordRemittance{}, &MsgDispute{}, &MsgResolve{}, &MsgAdjust{},
		&MsgClose{}, &MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
