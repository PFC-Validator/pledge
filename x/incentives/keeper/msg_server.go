package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"

	"github.com/terra-money/core/v2/x/incentives/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type msgServer struct{ k *Keeper }

var _ types.MsgServer = msgServer{}

// NewMsgServerImpl returns the module's message service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

// answer drops the response of a call that failed.
func answer[T any](res *T, err error) (*T, error) {
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s msgServer) Fund(ctx context.Context, msg *types.MsgFund) (*types.MsgFundResponse, error) {
	return answer(s.k.Fund(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) Withdraw(ctx context.Context, msg *types.MsgWithdraw) (*types.MsgWithdrawResponse, error) {
	return answer(s.k.Withdraw(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) Stake(ctx context.Context, msg *types.MsgStake) (*types.MsgStakeResponse, error) {
	return answer(s.k.Stake(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) Unstake(ctx context.Context, msg *types.MsgUnstake) (*types.MsgUnstakeResponse, error) {
	return answer(s.k.Unstake(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) Claim(ctx context.Context, msg *types.MsgClaim) (*types.MsgClaimResponse, error) {
	return answer(s.k.Claim(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) SetPaused(ctx context.Context, msg *types.MsgSetPaused) (*types.MsgSetPausedResponse, error) {
	return answer(&types.MsgSetPausedResponse{}, s.k.SetPaused(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) RetireGauge(ctx context.Context, msg *types.MsgRetireGauge) (*types.MsgRetireGaugeResponse, error) {
	return answer(&types.MsgRetireGaugeResponse{}, s.k.RetireGauge(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) RetireProgram(ctx context.Context, msg *types.MsgRetireProgram) (*types.MsgRetireProgramResponse, error) {
	return answer(&types.MsgRetireProgramResponse{}, s.k.RetireProgram(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) CreateProgram(ctx context.Context, msg *types.MsgCreateProgram) (*types.MsgCreateProgramResponse, error) {
	return answer(&types.MsgCreateProgramResponse{}, s.k.CreateProgram(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) AddGauge(ctx context.Context, msg *types.MsgAddGauge) (*types.MsgAddGaugeResponse, error) {
	id, err := s.k.AddGauge(sdk.UnwrapSDKContext(ctx), msg)
	return answer(&types.MsgAddGaugeResponse{Gauge: id}, err)
}

func (s msgServer) SchedulePlan(ctx context.Context, msg *types.MsgSchedulePlan) (*types.MsgSchedulePlanResponse, error) {
	cutoff, err := s.k.SchedulePlan(sdk.UnwrapSDKContext(ctx), msg)
	return answer(&types.MsgSchedulePlanResponse{Cutoff: cutoff}, err)
}

func (s msgServer) Advance(goCtx context.Context, msg *types.MsgAdvance) (*types.MsgAdvanceResponse, error) {
	if _, err := pledgeway.Address("signer", msg.Signer); err != nil {
		return nil, err
	}
	res := new(types.MsgAdvanceResponse)
	return answer(res, atomic(sdk.UnwrapSDKContext(goCtx), func(ctx sdk.Context) error {
		p, err := s.k.advance(ctx, msg.Program)
		res.Epoch, res.Backlog = p.Epoch, p.Backlog(ctx.BlockHeight())
		return err
	}))
}

func (s msgServer) UpdateParams(ctx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	if msg.Authority != s.k.authority {
		return nil, errorsmod.Wrapf(govtypes.ErrInvalidSigner, "expected %s, got %.80q", s.k.authority, msg.Authority)
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	return answer(&types.MsgUpdateParamsResponse{}, s.k.Params.Set(ctx, msg.Params))
}
