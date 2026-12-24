package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgSetAdministrator{}, "agents/MsgSetAdministrator", nil)
	c.RegisterConcrete(&MsgGrantMandate{}, "agents/MsgGrantMandate", nil)
	c.RegisterConcrete(&MsgReduceMandate{}, "agents/MsgReduceMandate", nil)
	c.RegisterConcrete(&MsgRevokeMandate{}, "agents/MsgRevokeMandate", nil)
	c.RegisterConcrete(&MsgSubmitDelegated{}, "agents/MsgSubmitDelegated", nil)
	c.RegisterConcrete(&MsgCancelDelegated{}, "agents/MsgCancelDelegated", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "agents/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgSetAdministrator{}, &MsgGrantMandate{}, &MsgReduceMandate{}, &MsgRevokeMandate{},
		&MsgSubmitDelegated{}, &MsgCancelDelegated{}, &MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
