package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgRequestRandomness{}, "randomness/MsgRequestRandomness", nil)
	c.RegisterConcrete(&MsgCommitAudit{}, "randomness/MsgCommitAudit", nil)
	c.RegisterConcrete(&MsgRegisterEpoch{}, "randomness/MsgRegisterEpoch", nil)
	c.RegisterConcrete(&MsgMarkUnavailable{}, "randomness/MsgMarkUnavailable", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "randomness/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil), &MsgRequestRandomness{}, &MsgCommitAudit{},
		&MsgRegisterEpoch{}, &MsgMarkUnavailable{}, &MsgUpdateParams{})
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
