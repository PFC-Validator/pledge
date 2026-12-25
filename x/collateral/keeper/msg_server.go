package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"

	"github.com/terra-money/core/v2/x/collateral/types"
)

type msgServer struct{ k *Keeper }

var _ types.MsgServer = msgServer{}

// NewMsgServerImpl returns the module's message service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

func (s msgServer) CreateVault(ctx context.Context, msg *types.MsgCreateVault) (*types.MsgCreateVaultResponse, error) {
	if err := s.k.CreateVault(sdk.UnwrapSDKContext(ctx), msg); err != nil {
		return nil, err
	}
	return &types.MsgCreateVaultResponse{}, nil
}

func (s msgServer) Deposit(ctx context.Context, msg *types.MsgDeposit) (*types.MsgDepositResponse, error) {
	return s.k.Deposit(sdk.UnwrapSDKContext(ctx), msg)
}

func (s msgServer) Withdraw(ctx context.Context, msg *types.MsgWithdraw) (*types.MsgWithdrawResponse, error) {
	return s.k.Withdraw(sdk.UnwrapSDKContext(ctx), msg)
}

func (s msgServer) Reserve(ctx context.Context, msg *types.MsgReserve) (*types.MsgReserveResponse, error) {
	if err := s.k.Reserve(sdk.UnwrapSDKContext(ctx), msg); err != nil {
		return nil, err
	}
	return &types.MsgReserveResponse{}, nil
}

func (s msgServer) Release(ctx context.Context, msg *types.MsgRelease) (*types.MsgReleaseResponse, error) {
	released, err := s.k.Release(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgReleaseResponse{Released: released}, nil
}

func (s msgServer) Expire(ctx context.Context, msg *types.MsgExpire) (*types.MsgExpireResponse, error) {
	released, err := s.k.Expire(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgExpireResponse{Released: released}, nil
}

func (s msgServer) ReplaceReservation(ctx context.Context, msg *types.MsgReplaceReservation) (*types.MsgReplaceReservationResponse, error) {
	if err := s.k.ReplaceReservation(sdk.UnwrapSDKContext(ctx), msg); err != nil {
		return nil, err
	}
	return &types.MsgReplaceReservationResponse{}, nil
}

func (s msgServer) OpenClaim(ctx context.Context, msg *types.MsgOpenClaim) (*types.MsgOpenClaimResponse, error) {
	if err := s.k.OpenClaim(sdk.UnwrapSDKContext(ctx), msg); err != nil {
		return nil, err
	}
	return &types.MsgOpenClaimResponse{}, nil
}

func (s msgServer) CloseClaim(ctx context.Context, msg *types.MsgCloseClaim) (*types.MsgCloseClaimResponse, error) {
	if err := s.k.CloseClaim(sdk.UnwrapSDKContext(ctx), msg); err != nil {
		return nil, err
	}
	return &types.MsgCloseClaimResponse{}, nil
}

func (s msgServer) UpdateParams(ctx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	if msg.Authority != s.k.authority {
		return nil, errorsmod.Wrapf(govtypes.ErrInvalidSigner, "expected %s, got %.80q", s.k.authority, msg.Authority)
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	if err := s.k.Params.Set(ctx, msg.Params); err != nil {
		return nil, err
	}
	return &types.MsgUpdateParamsResponse{}, nil
}
