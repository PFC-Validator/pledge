package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgCreateVault{}, "collateral/MsgCreateVault", nil)
	c.RegisterConcrete(&MsgDeposit{}, "collateral/MsgDeposit", nil)
	c.RegisterConcrete(&MsgWithdraw{}, "collateral/MsgWithdraw", nil)
	c.RegisterConcrete(&MsgReserve{}, "collateral/MsgReserve", nil)
	c.RegisterConcrete(&MsgRelease{}, "collateral/MsgRelease", nil)
	c.RegisterConcrete(&MsgExpire{}, "collateral/MsgExpire", nil)
	c.RegisterConcrete(&MsgReplaceReservation{}, "collateral/MsgReplaceReservation", nil)
	c.RegisterConcrete(&MsgOpenClaim{}, "collateral/MsgOpenClaim", nil)
	c.RegisterConcrete(&MsgCloseClaim{}, "collateral/MsgCloseClaim", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "collateral/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgCreateVault{}, &MsgDeposit{}, &MsgWithdraw{}, &MsgReserve{}, &MsgRelease{},
		&MsgExpire{}, &MsgReplaceReservation{}, &MsgOpenClaim{}, &MsgCloseClaim{}, &MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
