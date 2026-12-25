package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/marketrisk/types"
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

func (s msgServer) CreateMarket(c context.Context, msg *types.MsgCreateMarket) (*types.MsgCreateMarketResponse, error) {
	res := &types.MsgCreateMarketResponse{}
	return run(c, res, func(ctx sdk.Context) (err error) {
		res.Custody, err = s.k.createMarket(ctx, msg)
		return err
	})
}

func (s msgServer) ProposeConfig(c context.Context, msg *types.MsgProposeConfig) (*types.MsgProposeConfigResponse, error) {
	res := &types.MsgProposeConfigResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		p, err := s.k.proposeConfig(ctx, msg)
		res.Version, res.Commitment = p.Config.Version, p.Commitment
		return err
	})
}

func (s msgServer) ApproveConfig(c context.Context, msg *types.MsgApproveConfig) (*types.MsgApproveConfigResponse, error) {
	return run(c, &types.MsgApproveConfigResponse{}, func(ctx sdk.Context) error { return s.k.approveConfig(ctx, msg) })
}

func (s msgServer) CancelConfig(c context.Context, msg *types.MsgCancelConfig) (*types.MsgCancelConfigResponse, error) {
	return run(c, &types.MsgCancelConfigResponse{}, func(ctx sdk.Context) error { return s.k.cancelConfig(ctx, msg) })
}

func (s msgServer) Redeem(c context.Context, msg *types.MsgRedeem) (*types.MsgRedeemResponse, error) {
	res := &types.MsgRedeemResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Lender, msg.OperationId, msg, res, func() (err error) {
			*res, err = s.k.redeem(ctx, msg)
			return err
		})
	})
}

func (s msgServer) Liquidate(c context.Context, msg *types.MsgLiquidate) (*types.MsgLiquidateResponse, error) {
	res := &types.MsgLiquidateResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Liquidator, msg.OperationId, msg, res, func() error {
			l, err := s.k.liquidate(ctx, msg)
			res.Liquidation, res.Seized, res.Repaid, res.Fee, res.Deficit = l.Id, l.Seized, l.Repaid, l.LiquidatorFee, l.Deficit
			return err
		})
	})
}

func (s msgServer) WithdrawCredit(c context.Context, msg *types.MsgWithdrawCredit) (*types.MsgWithdrawCreditResponse, error) {
	res := &types.MsgWithdrawCreditResponse{}
	return run(c, res, func(ctx sdk.Context) (err error) {
		res.Amount, err = s.k.withdrawCredit(ctx, msg)
		return err
	})
}

func (s msgServer) MarkPosition(c context.Context, msg *types.MsgMarkPosition) (*types.MsgMarkPositionResponse, error) {
	res := &types.MsgMarkPositionResponse{}
	return run(c, res, func(ctx sdk.Context) (err error) {
		res.Impaired, err = s.k.markPosition(ctx, msg)
		return err
	})
}

func (s msgServer) ProposeEvent(c context.Context, msg *types.MsgProposeEvent) (*types.MsgProposeEventResponse, error) {
	res := &types.MsgProposeEventResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		e, err := s.k.proposeEvent(ctx, msg)
		res.Event, res.Commitment = e.Id, e.Commitment
		return err
	})
}

func (s msgServer) ApproveEvent(c context.Context, msg *types.MsgApproveEvent) (*types.MsgApproveEventResponse, error) {
	return run(c, &types.MsgApproveEventResponse{}, func(ctx sdk.Context) error { return s.k.approveEvent(ctx, msg) })
}

func (s msgServer) CancelEvent(c context.Context, msg *types.MsgCancelEvent) (*types.MsgCancelEventResponse, error) {
	return run(c, &types.MsgCancelEventResponse{}, func(ctx sdk.Context) error { return s.k.cancelEvent(ctx, msg) })
}

func (s msgServer) SetFinalPrice(c context.Context, msg *types.MsgSetFinalPrice) (*types.MsgSetFinalPriceResponse, error) {
	return run(c, &types.MsgSetFinalPriceResponse{}, func(ctx sdk.Context) error { return s.k.setFinalPrice(ctx, msg) })
}

func (s msgServer) SettlePosition(c context.Context, msg *types.MsgSettlePosition) (*types.MsgSettlePositionResponse, error) {
	res := &types.MsgSettlePositionResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		l, err := s.k.settlePosition(ctx, msg)
		res.Liquidation, res.Seized, res.Deficit = l.Id, l.Seized, l.Deficit
		return err
	})
}

func (s msgServer) Observe(c context.Context, msg *types.MsgObserve) (*types.MsgObserveResponse, error) {
	res := &types.MsgObserveResponse{}
	return run(c, res, func(ctx sdk.Context) (err error) {
		res.Signals, err = s.k.observe(ctx, msg.Market)
		return err
	})
}

func (s msgServer) Reconcile(c context.Context, msg *types.MsgReconcile) (*types.MsgReconcileResponse, error) {
	res := &types.MsgReconcileResponse{}
	return run(c, res, func(ctx sdk.Context) (err error) {
		res.Commitment, err = s.k.reconcile(ctx, msg.Market)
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

func (s msgServer) Supply(c context.Context, msg *types.MsgSupply) (*types.MsgSupplyResponse, error) {
	res := &types.MsgSupplyResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Lender, msg.OperationId, msg, res, func() (err error) {
			res.Supplied, err = s.k.supply(ctx, msg)
			return err
		})
	})
}

func (s msgServer) FundReserve(c context.Context, msg *types.MsgFundReserve) (*types.MsgFundReserveResponse, error) {
	res := &types.MsgFundReserveResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Payer, msg.OperationId, msg, res, func() (err error) {
			res.Reserve, err = s.k.fundReserve(ctx, msg)
			return err
		})
	})
}

func (s msgServer) CoverDeficit(c context.Context, msg *types.MsgCoverDeficit) (*types.MsgCoverDeficitResponse, error) {
	res := &types.MsgCoverDeficitResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Payer, msg.OperationId, msg, res, func() (err error) {
			res.Deficit, err = s.k.coverDeficit(ctx, msg)
			return err
		})
	})
}

func (s msgServer) WithdrawReserve(c context.Context, msg *types.MsgWithdrawReserve) (*types.MsgWithdrawReserveResponse, error) {
	res := &types.MsgWithdrawReserveResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Owner, msg.OperationId, msg, res, func() (err error) {
			res.Amount, err = s.k.withdrawReserve(ctx, msg)
			return err
		})
	})
}

func (s msgServer) DepositCollateral(c context.Context, msg *types.MsgDepositCollateral) (*types.MsgDepositCollateralResponse, error) {
	res := &types.MsgDepositCollateralResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Payer, msg.OperationId, msg, res, func() (err error) {
			res.Collateral, err = s.k.depositCollateral(ctx, msg)
			return err
		})
	})
}

func (s msgServer) WithdrawCollateral(c context.Context, msg *types.MsgWithdrawCollateral) (*types.MsgWithdrawCollateralResponse, error) {
	res := &types.MsgWithdrawCollateralResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Borrower, msg.OperationId, msg, res, func() (err error) {
			res.Collateral, err = s.k.withdrawCollateral(ctx, msg)
			return err
		})
	})
}

func (s msgServer) Borrow(c context.Context, msg *types.MsgBorrow) (*types.MsgBorrowResponse, error) {
	res := &types.MsgBorrowResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Borrower, msg.OperationId, msg, res, func() (err error) {
			res.Debt, err = s.k.borrow(ctx, msg)
			return err
		})
	})
}

func (s msgServer) Repay(c context.Context, msg *types.MsgRepay) (*types.MsgRepayResponse, error) {
	res := &types.MsgRepayResponse{}
	return run(c, res, func(ctx sdk.Context) error {
		return s.k.Operations.Once(ctx, msg.Payer, msg.OperationId, msg, res, func() (err error) {
			res.Debt, err = s.k.repay(ctx, msg)
			return err
		})
	})
}
