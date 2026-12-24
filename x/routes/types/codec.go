package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgCreateAccount{}, "routes/MsgCreateAccount", nil)
	c.RegisterConcrete(&MsgSetRoute{}, "routes/MsgSetRoute", nil)
	c.RegisterConcrete(&MsgActivateRoute{}, "routes/MsgActivateRoute", nil)
	c.RegisterConcrete(&MsgOpenRequest{}, "routes/MsgOpenRequest", nil)
	c.RegisterConcrete(&MsgReportBurn{}, "routes/MsgReportBurn", nil)
	c.RegisterConcrete(&MsgConfirmAttestation{}, "routes/MsgConfirmAttestation", nil)
	c.RegisterConcrete(&MsgConfirmMint{}, "routes/MsgConfirmMint", nil)
	c.RegisterConcrete(&MsgSimulateMint{}, "routes/MsgSimulateMint", nil)
	c.RegisterConcrete(&MsgDispatch{}, "routes/MsgDispatch", nil)
	c.RegisterConcrete(&MsgRecover{}, "routes/MsgRecover", nil)
	c.RegisterConcrete(&MsgObserveBalance{}, "routes/MsgObserveBalance", nil)
	c.RegisterConcrete(&MsgCorrect{}, "routes/MsgCorrect", nil)
	c.RegisterConcrete(&MsgBookMint{}, "routes/MsgBookMint", nil)
	c.RegisterConcrete(&MsgResume{}, "routes/MsgResume", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "routes/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgCreateAccount{}, &MsgSetRoute{}, &MsgActivateRoute{}, &MsgOpenRequest{},
		&MsgReportBurn{}, &MsgConfirmAttestation{}, &MsgConfirmMint{}, &MsgSimulateMint{},
		&MsgDispatch{}, &MsgRecover{}, &MsgObserveBalance{}, &MsgCorrect{},
		&MsgBookMint{}, &MsgResume{}, &MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
