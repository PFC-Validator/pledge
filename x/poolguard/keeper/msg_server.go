package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	"github.com/terra-money/core/v2/x/poolguard/types"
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

func (s msgServer) CreatePool(c context.Context, msg *types.MsgCreatePool) (*types.MsgCreatePoolResponse, error) {
	res := &types.MsgCreatePoolResponse{}
	return run(c, res, func(ctx sdk.Context) (err error) {
		res.Custody, err = s.k.createPool(ctx, msg)
		return err
	})
}

func (s msgServer) ProposeGuard(c context.Context, msg *types.MsgProposeGuard) (*types.MsgProposeGuardResponse, error) {
	res := &types.MsgProposeGuardResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		g, err := s.k.proposeGuard(ctx, msg)
		res.Version, res.Commitment = g.Guard.Version, g.Commitment
		return err
	})
}

func (s msgServer) ApproveGuard(c context.Context, msg *types.MsgApproveGuard) (*types.MsgApproveGuardResponse, error) {
	return run(c, &types.MsgApproveGuardResponse{}, func(ctx sdk.Context) error { return s.k.approveGuard(ctx, msg) })
}

func (s msgServer) CancelGuard(c context.Context, msg *types.MsgCancelGuard) (*types.MsgCancelGuardResponse, error) {
	return run(c, &types.MsgCancelGuardResponse{}, func(ctx sdk.Context) error { return s.k.cancelGuard(ctx, msg) })
}

func (s msgServer) Observe(c context.Context, msg *types.MsgObserve) (*types.MsgObserveResponse, error) {
	res := &types.MsgObserveResponse{}
	return run(c, res, func(ctx sdk.Context) (err error) {
		res.Signals, err = s.k.observe(ctx, msg.Pool)
		return err
	})
}

func (s msgServer) Reconcile(c context.Context, msg *types.MsgReconcile) (*types.MsgReconcileResponse, error) {
	res := &types.MsgReconcileResponse{}
	return run(c, res, func(ctx sdk.Context) (err error) {
		res.Commitment, res.WrittenOff, err = s.k.reconcile(ctx, msg.Pool)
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

func (s msgServer) Swap(c context.Context, msg *types.MsgSwap) (*types.MsgSwapResponse, error) {
	res := &types.MsgSwapResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Trader, msg.OperationId, msg, res, func() error {
			r, err := s.k.swap(ctx, msg)
			if err == nil {
				res.Receipt, res.Received = r.Id, r.Received[0]
			}
			return err
		})
	})
}

func (s msgServer) AddLiquidity(c context.Context, msg *types.MsgAddLiquidity) (*types.MsgAddLiquidityResponse, error) {
	res := &types.MsgAddLiquidityResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Owner, msg.OperationId, msg, res, func() error {
			r, err := s.k.addLiquidity(ctx, msg)
			res.Receipt, res.Shares, res.Paid = r.Id, r.Minted, r.Paid
			return err
		})
	})
}

func (s msgServer) AddOneSided(c context.Context, msg *types.MsgAddOneSided) (*types.MsgAddOneSidedResponse, error) {
	res := &types.MsgAddOneSidedResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Owner, msg.OperationId, msg, res, func() error {
			r, err := s.k.addOneSided(ctx, msg)
			res.Receipt, res.Shares = r.Id, r.Minted
			return err
		})
	})
}

func (s msgServer) Exit(c context.Context, msg *types.MsgExit) (*types.MsgExitResponse, error) {
	res := &types.MsgExitResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Owner, msg.OperationId, msg, res, func() error {
			r, err := s.k.exit(ctx, msg)
			res.Receipt, res.Received = r.Id, r.Received
			return err
		})
	})
}

func (s msgServer) ExitOneSided(c context.Context, msg *types.MsgExitOneSided) (*types.MsgExitOneSidedResponse, error) {
	res := &types.MsgExitOneSidedResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Owner, msg.OperationId, msg, res, func() error {
			r, err := s.k.exitOneSided(ctx, msg)
			if err == nil {
				res.Receipt, res.Received = r.Id, r.Received[0]
			}
			return err
		})
	})
}

func (s msgServer) ClaimFees(c context.Context, msg *types.MsgClaimFees) (*types.MsgClaimFeesResponse, error) {
	res := &types.MsgClaimFeesResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Owner, msg.OperationId, msg, res, func() error {
			r, err := s.k.claimFees(ctx, msg)
			res.Receipt, res.Received = r.Id, r.Received
			return err
		})
	})
}
