package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/vaults/types"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the transaction service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

var _ types.MsgServer = msgServer{}

// answer drops the response of a failed call.
func answer[T any](res *T, err error) (*T, error) {
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s msgServer) CreatePool(ctx context.Context, msg *types.MsgCreatePool) (*types.MsgCreatePoolResponse, error) {
	p, err := s.k.CreatePool(sdk.UnwrapSDKContext(ctx), msg)
	return answer(&types.MsgCreatePoolResponse{Custody: p.Custody}, err)
}

func (s msgServer) Deposit(ctx context.Context, msg *types.MsgDeposit) (*types.MsgDepositResponse, error) {
	return answer(s.k.Deposit(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) Redeem(ctx context.Context, msg *types.MsgRedeem) (*types.MsgRedeemResponse, error) {
	return answer(s.k.Redeem(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) RedeemInKind(ctx context.Context, msg *types.MsgRedeemInKind) (*types.MsgRedeemInKindResponse, error) {
	return answer(s.k.RedeemInKind(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) CancelRequest(ctx context.Context, msg *types.MsgCancelRequest) (*types.MsgCancelRequestResponse, error) {
	returned, err := s.k.CancelRequest(sdk.UnwrapSDKContext(ctx), msg)
	return answer(&types.MsgCancelRequestResponse{Returned: returned}, err)
}

func (s msgServer) Claim(ctx context.Context, msg *types.MsgClaim) (*types.MsgClaimResponse, error) {
	paid, err := s.k.Claim(sdk.UnwrapSDKContext(ctx), msg)
	return answer(&types.MsgClaimResponse{Paid: paid}, err)
}

func (s msgServer) SetLine(ctx context.Context, msg *types.MsgSetLine) (*types.MsgSetLineResponse, error) {
	return answer(&types.MsgSetLineResponse{}, s.k.SetLine(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) Draw(ctx context.Context, msg *types.MsgDraw) (*types.MsgDrawResponse, error) {
	return answer(s.k.Draw(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) Repay(ctx context.Context, msg *types.MsgRepay) (*types.MsgRepayResponse, error) {
	return answer(s.k.Repay(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) WriteOff(ctx context.Context, msg *types.MsgWriteOff) (*types.MsgWriteOffResponse, error) {
	loss, err := s.k.WriteOff(sdk.UnwrapSDKContext(ctx), msg)
	return answer(&types.MsgWriteOffResponse{Loss: loss}, err)
}

func (s msgServer) FundReserve(ctx context.Context, msg *types.MsgFundReserve) (*types.MsgFundReserveResponse, error) {
	return answer(s.k.FundReserve(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) Trade(ctx context.Context, msg *types.MsgTrade) (*types.MsgTradeResponse, error) {
	return answer(s.k.Trade(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) CloseDeposits(ctx context.Context, msg *types.MsgCloseDeposits) (*types.MsgCloseDepositsResponse, error) {
	return answer(&types.MsgCloseDepositsResponse{}, s.k.CloseDeposits(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) CreateIssuer(ctx context.Context, msg *types.MsgCreateIssuer) (*types.MsgCreateIssuerResponse, error) {
	i, err := s.k.CreateIssuer(sdk.UnwrapSDKContext(ctx), msg)
	return answer(&types.MsgCreateIssuerResponse{Denom: i.Denom}, err)
}

func (s msgServer) SetMinter(ctx context.Context, msg *types.MsgSetMinter) (*types.MsgSetMinterResponse, error) {
	return answer(&types.MsgSetMinterResponse{}, s.k.SetMinter(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) Mint(ctx context.Context, msg *types.MsgMint) (*types.MsgMintResponse, error) {
	return answer(s.k.Mint(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) Burn(ctx context.Context, msg *types.MsgBurn) (*types.MsgBurnResponse, error) {
	return answer(s.k.Burn(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) UpdateParams(ctx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	if msg.Authority != s.k.authority {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s may change the parameters", s.k.authority)
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	return answer(&types.MsgUpdateParamsResponse{}, s.k.Params.Set(ctx, msg.Params))
}
