package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/perpetuals/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the Msg service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

var _ types.MsgServer = msgServer{}

// run keeps the writes of do only when it succeeds.
func run[R any](c context.Context, do func(ctx sdk.Context) (*R, error)) (*R, error) {
	var res *R
	err := atomic(sdk.UnwrapSDKContext(c), func(ctx sdk.Context) (err error) {
		res, err = do(ctx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// once is run for a request with an operation ID. A retry of the same request
// gets the first response and does nothing.
func once[R any, P interface {
	*R
	pledgeway.Marshaler
	Unmarshal([]byte) error
}](k *Keeper, c context.Context, signer, id string, msg pledgeway.Marshaler, do func(ctx sdk.Context, res P) error) (*R, error) {
	return run(c, func(ctx sdk.Context) (*R, error) {
		res := new(R)
		return res, k.Operations.Once(ctx, signer, id, msg, P(res), func() error { return do(ctx, res) })
	})
}

func (s msgServer) CreateMarket(c context.Context, msg *types.MsgCreateMarket) (*types.MsgCreateMarketResponse, error) {
	return run(c, func(ctx sdk.Context) (*types.MsgCreateMarketResponse, error) { return s.k.createMarket(ctx, msg) })
}

func (s msgServer) ActivateMarket(c context.Context, msg *types.MsgActivateMarket) (*types.MsgActivateMarketResponse, error) {
	return run(c, func(ctx sdk.Context) (*types.MsgActivateMarketResponse, error) {
		return &types.MsgActivateMarketResponse{}, s.k.activateMarket(ctx, msg)
	})
}

func (s msgServer) ProposeConfig(c context.Context, msg *types.MsgProposeConfig) (*types.MsgProposeConfigResponse, error) {
	return run(c, func(ctx sdk.Context) (*types.MsgProposeConfigResponse, error) {
		next, err := s.k.proposeConfig(ctx, msg)
		return &types.MsgProposeConfigResponse{Version: next.Config.Version, Commitment: next.Commitment}, err
	})
}

func (s msgServer) ApproveConfig(c context.Context, msg *types.MsgApproveConfig) (*types.MsgApproveConfigResponse, error) {
	return run(c, func(ctx sdk.Context) (*types.MsgApproveConfigResponse, error) {
		return &types.MsgApproveConfigResponse{}, s.k.approveConfig(ctx, msg)
	})
}

func (s msgServer) CancelConfig(c context.Context, msg *types.MsgCancelConfig) (*types.MsgCancelConfigResponse, error) {
	return run(c, func(ctx sdk.Context) (*types.MsgCancelConfigResponse, error) {
		return &types.MsgCancelConfigResponse{}, s.k.cancelConfig(ctx, msg)
	})
}

func (s msgServer) FundInsurance(c context.Context, msg *types.MsgFundInsurance) (*types.MsgFundInsuranceResponse, error) {
	return once(s.k, c, msg.Payer, msg.OperationId, msg, func(ctx sdk.Context, res *types.MsgFundInsuranceResponse) (err error) {
		res.Insurance, err = s.k.fundInsurance(ctx, msg)
		return err
	})
}

func (s msgServer) WithdrawInsurance(c context.Context, msg *types.MsgWithdrawInsurance) (*types.MsgWithdrawInsuranceResponse, error) {
	return once(s.k, c, msg.Owner, msg.OperationId, msg, func(ctx sdk.Context, res *types.MsgWithdrawInsuranceResponse) (err error) {
		res.Amount, err = s.k.withdrawInsurance(ctx, msg)
		return err
	})
}

func (s msgServer) Deposit(c context.Context, msg *types.MsgDeposit) (*types.MsgDepositResponse, error) {
	return once(s.k, c, msg.Payer, msg.OperationId, msg, func(ctx sdk.Context, res *types.MsgDepositResponse) (err error) {
		res.Margin, err = s.k.deposit(ctx, msg)
		return err
	})
}

func (s msgServer) Withdraw(c context.Context, msg *types.MsgWithdraw) (*types.MsgWithdrawResponse, error) {
	return once(s.k, c, msg.Trader, msg.OperationId, msg, func(ctx sdk.Context, res *types.MsgWithdrawResponse) error {
		done, err := s.k.withdraw(ctx, msg)
		if err == nil {
			*res = *done
		}
		return err
	})
}

func (s msgServer) SettleFills(c context.Context, msg *types.MsgSettleFills) (*types.MsgSettleFillsResponse, error) {
	return run(c, func(ctx sdk.Context) (*types.MsgSettleFillsResponse, error) { return s.k.settleFills(ctx, msg) })
}

func (s msgServer) CancelOrder(c context.Context, msg *types.MsgCancelOrder) (*types.MsgCancelOrderResponse, error) {
	return run(c, func(ctx sdk.Context) (*types.MsgCancelOrderResponse, error) { return s.k.cancelOrder(ctx, msg) })
}

func (s msgServer) Liquidate(c context.Context, msg *types.MsgLiquidate) (*types.MsgLiquidateResponse, error) {
	return once(s.k, c, msg.Liquidator, msg.OperationId, msg, func(ctx sdk.Context, res *types.MsgLiquidateResponse) (err error) {
		res.Liquidation, err = s.k.liquidate(ctx, msg)
		return err
	})
}

func (s msgServer) SettleLoss(c context.Context, msg *types.MsgSettleLoss) (*types.MsgSettleLossResponse, error) {
	return run(c, func(ctx sdk.Context) (*types.MsgSettleLossResponse, error) {
		amount, err := s.k.settleLoss(ctx, msg)
		return &types.MsgSettleLossResponse{Amount: amount}, err
	})
}

func (s msgServer) AccrueFunding(c context.Context, msg *types.MsgAccrueFunding) (*types.MsgAccrueFundingResponse, error) {
	return run(c, func(ctx sdk.Context) (*types.MsgAccrueFundingResponse, error) {
		m, err := s.k.load(ctx, msg.Market)
		return &types.MsgAccrueFundingResponse{Epoch: m.Epoch, FundingIndex: m.FundingIndex}, err
	})
}

func (s msgServer) EndMarket(c context.Context, msg *types.MsgEndMarket) (*types.MsgEndMarketResponse, error) {
	return run(c, func(ctx sdk.Context) (*types.MsgEndMarketResponse, error) {
		return &types.MsgEndMarketResponse{}, s.k.endMarket(ctx, msg)
	})
}

func (s msgServer) SetFinalPrice(c context.Context, msg *types.MsgSetFinalPrice) (*types.MsgSetFinalPriceResponse, error) {
	return run(c, func(ctx sdk.Context) (*types.MsgSetFinalPriceResponse, error) {
		return &types.MsgSetFinalPriceResponse{}, s.k.setFinalPrice(ctx, msg)
	})
}

func (s msgServer) UpdateParams(c context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	if msg.Authority != s.k.authority {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s can change the parameters", s.k.authority)
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	return run(c, func(ctx sdk.Context) (*types.MsgUpdateParamsResponse, error) {
		return &types.MsgUpdateParamsResponse{}, s.k.Params.Set(ctx, msg.Params)
	})
}
