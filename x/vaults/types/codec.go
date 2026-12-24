package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgCreatePool{}, "vaults/MsgCreatePool", nil)
	c.RegisterConcrete(&MsgDeposit{}, "vaults/MsgDeposit", nil)
	c.RegisterConcrete(&MsgRedeem{}, "vaults/MsgRedeem", nil)
	c.RegisterConcrete(&MsgRedeemInKind{}, "vaults/MsgRedeemInKind", nil)
	c.RegisterConcrete(&MsgCancelRequest{}, "vaults/MsgCancelRequest", nil)
	c.RegisterConcrete(&MsgClaim{}, "vaults/MsgClaim", nil)
	c.RegisterConcrete(&MsgSetLine{}, "vaults/MsgSetLine", nil)
	c.RegisterConcrete(&MsgDraw{}, "vaults/MsgDraw", nil)
	c.RegisterConcrete(&MsgRepay{}, "vaults/MsgRepay", nil)
	c.RegisterConcrete(&MsgWriteOff{}, "vaults/MsgWriteOff", nil)
	c.RegisterConcrete(&MsgFundReserve{}, "vaults/MsgFundReserve", nil)
	c.RegisterConcrete(&MsgTrade{}, "vaults/MsgTrade", nil)
	c.RegisterConcrete(&MsgCloseDeposits{}, "vaults/MsgCloseDeposits", nil)
	c.RegisterConcrete(&MsgCreateIssuer{}, "vaults/MsgCreateIssuer", nil)
	c.RegisterConcrete(&MsgSetMinter{}, "vaults/MsgSetMinter", nil)
	c.RegisterConcrete(&MsgMint{}, "vaults/MsgMint", nil)
	c.RegisterConcrete(&MsgBurn{}, "vaults/MsgBurn", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "vaults/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgCreatePool{}, &MsgDeposit{}, &MsgRedeem{}, &MsgRedeemInKind{}, &MsgCancelRequest{}, &MsgClaim{},
		&MsgSetLine{}, &MsgDraw{}, &MsgRepay{}, &MsgWriteOff{}, &MsgFundReserve{}, &MsgTrade{}, &MsgCloseDeposits{},
		&MsgCreateIssuer{}, &MsgSetMinter{}, &MsgMint{}, &MsgBurn{}, &MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
