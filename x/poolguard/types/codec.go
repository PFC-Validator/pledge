package types

import (
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/msgservice"
)

// RegisterLegacyAminoCodec registers the amino names used for JSON signing.
func RegisterLegacyAminoCodec(c *codec.LegacyAmino) {
	c.RegisterConcrete(&MsgCreatePool{}, "poolguard/MsgCreatePool", nil)
	c.RegisterConcrete(&MsgProposeGuard{}, "poolguard/MsgProposeGuard", nil)
	c.RegisterConcrete(&MsgApproveGuard{}, "poolguard/MsgApproveGuard", nil)
	c.RegisterConcrete(&MsgCancelGuard{}, "poolguard/MsgCancelGuard", nil)
	c.RegisterConcrete(&MsgSwap{}, "poolguard/MsgSwap", nil)
	c.RegisterConcrete(&MsgAddLiquidity{}, "poolguard/MsgAddLiquidity", nil)
	c.RegisterConcrete(&MsgAddOneSided{}, "poolguard/MsgAddOneSided", nil)
	c.RegisterConcrete(&MsgExit{}, "poolguard/MsgExit", nil)
	c.RegisterConcrete(&MsgExitOneSided{}, "poolguard/MsgExitOneSided", nil)
	c.RegisterConcrete(&MsgClaimFees{}, "poolguard/MsgClaimFees", nil)
	c.RegisterConcrete(&MsgObserve{}, "poolguard/MsgObserve", nil)
	c.RegisterConcrete(&MsgReconcile{}, "poolguard/MsgReconcile", nil)
	c.RegisterConcrete(&MsgUpdateParams{}, "poolguard/MsgUpdateParams", nil)
}

// RegisterInterfaces registers the messages and the Msg service.
func RegisterInterfaces(r codectypes.InterfaceRegistry) {
	r.RegisterImplementations((*sdk.Msg)(nil),
		&MsgCreatePool{},
		&MsgProposeGuard{},
		&MsgApproveGuard{},
		&MsgCancelGuard{},
		&MsgSwap{},
		&MsgAddLiquidity{},
		&MsgAddOneSided{},
		&MsgExit{},
		&MsgExitOneSided{},
		&MsgClaimFees{},
		&MsgObserve{},
		&MsgReconcile{},
		&MsgUpdateParams{},
	)
	msgservice.RegisterMsgServiceDesc(r, &_Msg_serviceDesc)
}
