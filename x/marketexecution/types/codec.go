package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgCreateMarket{}, "marketexecution/MsgCreateMarket", nil)
	c.RegisterConcrete(&MsgPauseMarket{}, "marketexecution/MsgPauseMarket", nil)
	c.RegisterConcrete(&MsgSetMinLots{}, "marketexecution/MsgSetMinLots", nil)
	c.RegisterConcrete(&MsgSettleBatch{}, "marketexecution/MsgSettleBatch", nil)
	c.RegisterConcrete(&MsgSettleQuote{}, "marketexecution/MsgSettleQuote", nil)
	c.RegisterConcrete(&MsgCancelOrder{}, "marketexecution/MsgCancelOrder", nil)
	c.RegisterConcrete(&MsgResumeOrder{}, "marketexecution/MsgResumeOrder", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "marketexecution/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgCreateMarket{}, &MsgPauseMarket{}, &MsgSetMinLots{}, &MsgSettleBatch{}, &MsgSettleQuote{}, &MsgCancelOrder{}, &MsgResumeOrder{}, &MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
