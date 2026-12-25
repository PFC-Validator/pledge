package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgRegisterScope{}, "operationalrisk/MsgRegisterScope", nil)
	c.RegisterConcrete(&MsgUpdateScopeVersion{}, "operationalrisk/MsgUpdateScopeVersion", nil)
	c.RegisterConcrete(&MsgApproveScopeVersion{}, "operationalrisk/MsgApproveScopeVersion", nil)
	c.RegisterConcrete(&MsgCancelScopeVersion{}, "operationalrisk/MsgCancelScopeVersion", nil)
	c.RegisterConcrete(&MsgSubmitSignal{}, "operationalrisk/MsgSubmitSignal", nil)
	c.RegisterConcrete(&MsgTrip{}, "operationalrisk/MsgTrip", nil)
	c.RegisterConcrete(&MsgAuthorizeAndConsume{}, "operationalrisk/MsgAuthorizeAndConsume", nil)
	c.RegisterConcrete(&MsgReserveRisk{}, "operationalrisk/MsgReserveRisk", nil)
	c.RegisterConcrete(&MsgCommitRisk{}, "operationalrisk/MsgCommitRisk", nil)
	c.RegisterConcrete(&MsgReleaseRisk{}, "operationalrisk/MsgReleaseRisk", nil)
	c.RegisterConcrete(&MsgReconcile{}, "operationalrisk/MsgReconcile", nil)
	c.RegisterConcrete(&MsgRequestRecovery{}, "operationalrisk/MsgRequestRecovery", nil)
	c.RegisterConcrete(&MsgApproveRecovery{}, "operationalrisk/MsgApproveRecovery", nil)
	c.RegisterConcrete(&MsgFinalizeRecovery{}, "operationalrisk/MsgFinalizeRecovery", nil)
	c.RegisterConcrete(&MsgCancelRecovery{}, "operationalrisk/MsgCancelRecovery", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "operationalrisk/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgRegisterScope{}, &MsgUpdateScopeVersion{}, &MsgApproveScopeVersion{}, &MsgCancelScopeVersion{},
		&MsgSubmitSignal{}, &MsgTrip{}, &MsgAuthorizeAndConsume{}, &MsgReserveRisk{}, &MsgCommitRisk{}, &MsgReleaseRisk{},
		&MsgReconcile{}, &MsgRequestRecovery{}, &MsgApproveRecovery{}, &MsgFinalizeRecovery{}, &MsgCancelRecovery{},
		&MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
