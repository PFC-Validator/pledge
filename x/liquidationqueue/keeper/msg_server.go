package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/liquidationqueue/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the Msg service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

var _ types.MsgServer = msgServer{}

// run keeps the writes of do only when it succeeds.
func run[R any](c context.Context, res *R, do func(ctx sdk.Context) error) (*R, error) {
	if err := market.Atomic(sdk.UnwrapSDKContext(c), do); err != nil {
		return nil, err
	}
	return res, nil
}

func (s msgServer) CreateQueue(c context.Context, msg *types.MsgCreateQueue) (*types.MsgCreateQueueResponse, error) {
	res := &types.MsgCreateQueueResponse{}
	return run(c, res, func(ctx sdk.Context) (err error) {
		res.Custody, err = s.k.CreateQueue(ctx, msg)
		return err
	})
}

func (s msgServer) PlaceBid(c context.Context, msg *types.MsgPlaceBid) (*types.MsgPlaceBidResponse, error) {
	res := &types.MsgPlaceBidResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Bidder, msg.OperationId, msg, res, func() error {
			b, err := s.k.placeBid(ctx, msg)
			res.Bid, res.ActiveUnixTime = b.Id, b.ActiveUnixTime
			return err
		})
	})
}

func (s msgServer) ActivateBid(c context.Context, msg *types.MsgActivateBid) (*types.MsgActivateBidResponse, error) {
	return run(c, &types.MsgActivateBidResponse{}, func(ctx sdk.Context) error { return s.k.activate(ctx, msg.Queue, msg.Bid) })
}

func (s msgServer) RetractBid(c context.Context, msg *types.MsgRetractBid) (*types.MsgRetractBidResponse, error) {
	res := &types.MsgRetractBidResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Bidder, msg.OperationId, msg, res, func() (err error) {
			res.Returned, err = s.k.retractBid(ctx, msg)
			return err
		})
	})
}

func (s msgServer) RepriceBid(c context.Context, msg *types.MsgRepriceBid) (*types.MsgRepriceBidResponse, error) {
	res := &types.MsgRepriceBidResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Bidder, msg.OperationId, msg, res, func() error {
			b, err := s.k.repriceBid(ctx, msg)
			res.ActiveUnixTime = b.ActiveUnixTime
			return err
		})
	})
}

func (s msgServer) ClaimCollateral(c context.Context, msg *types.MsgClaimCollateral) (*types.MsgClaimCollateralResponse, error) {
	res := &types.MsgClaimCollateralResponse{}
	return run(c, res, func(ctx sdk.Context) (err error) {
		res.Collateral, res.Returned, err = s.k.ClaimCollateral(ctx, msg)
		return err
	})
}

func (s msgServer) UpdateParams(c context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	if msg.Authority != s.k.authority {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s can change the parameters", s.k.authority)
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	return run(c, &types.MsgUpdateParamsResponse{}, func(ctx sdk.Context) error { return s.k.Params.Set(ctx, msg.Params) })
}
