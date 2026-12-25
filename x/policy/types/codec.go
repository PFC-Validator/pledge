package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgCreateNamespace{}, "policy/MsgCreateNamespace", nil)
	c.RegisterConcrete(&MsgTransferNamespace{}, "policy/MsgTransferNamespace", nil)
	c.RegisterConcrete(&MsgSetRules{}, "policy/MsgSetRules", nil)
	c.RegisterConcrete(&MsgPause{}, "policy/MsgPause", nil)
	c.RegisterConcrete(&MsgBlockWallet{}, "policy/MsgBlockWallet", nil)
	c.RegisterConcrete(&MsgAddBeneficiary{}, "policy/MsgAddBeneficiary", nil)
	c.RegisterConcrete(&MsgRemoveBeneficiary{}, "policy/MsgRemoveBeneficiary", nil)
	c.RegisterConcrete(&MsgRequestRelaxation{}, "policy/MsgRequestRelaxation", nil)
	c.RegisterConcrete(&MsgApproveRelaxation{}, "policy/MsgApproveRelaxation", nil)
	c.RegisterConcrete(&MsgCancelPendingChange{}, "policy/MsgCancelPendingChange", nil)
	c.RegisterConcrete(&MsgCreateFeed{}, "policy/MsgCreateFeed", nil)
	c.RegisterConcrete(&MsgPublishFeed{}, "policy/MsgPublishFeed", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "policy/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgCreateNamespace{}, &MsgTransferNamespace{}, &MsgSetRules{}, &MsgPause{}, &MsgBlockWallet{},
		&MsgAddBeneficiary{}, &MsgRemoveBeneficiary{}, &MsgRequestRelaxation{}, &MsgApproveRelaxation{},
		&MsgCancelPendingChange{}, &MsgCreateFeed{}, &MsgPublishFeed{}, &MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
