package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgRegisterIssuer{}, "attestation/MsgRegisterIssuer", nil)
	c.RegisterConcrete(&MsgRotateKey{}, "attestation/MsgRotateKey", nil)
	c.RegisterConcrete(&MsgReportKey{}, "attestation/MsgReportKey", nil)
	c.RegisterConcrete(&MsgSubmitAttestation{}, "attestation/MsgSubmitAttestation", nil)
	c.RegisterConcrete(&MsgRevoke{}, "attestation/MsgRevoke", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "attestation/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgRegisterIssuer{}, &MsgRotateKey{}, &MsgReportKey{},
		&MsgSubmitAttestation{}, &MsgRevoke{}, &MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
