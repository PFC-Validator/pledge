package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"

	"github.com/terra-money/core/v2/x/alliancelp/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type msgServer struct{ k *Keeper }

var _ types.MsgServer = msgServer{}

// NewMsgServerImpl returns the module's message service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

func (s msgServer) governance(authority string) error {
	if authority != s.k.authority {
		return errorsmod.Wrapf(govtypes.ErrInvalidSigner, "expected %s, got %.80q", s.k.authority, authority)
	}
	return nil
}

func (s msgServer) RegisterVenue(ctx context.Context, msg *types.MsgRegisterVenue) (*types.MsgRegisterVenueResponse, error) {
	if err := s.governance(msg.Authority); err != nil {
		return nil, err
	}
	v, err := s.k.RegisterVenue(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgRegisterVenueResponse{Venue: v}, nil
}

func (s msgServer) RetireVenue(ctx context.Context, msg *types.MsgRetireVenue) (*types.MsgRetireVenueResponse, error) {
	if err := s.governance(msg.Authority); err != nil {
		return nil, err
	}
	if err := s.k.RetireVenue(sdk.UnwrapSDKContext(ctx), msg.Id); err != nil {
		return nil, err
	}
	return &types.MsgRetireVenueResponse{}, nil
}

func (s msgServer) Fund(ctx context.Context, msg *types.MsgFund) (*types.MsgFundResponse, error) {
	return s.k.Fund(sdk.UnwrapSDKContext(ctx), msg)
}

func (s msgServer) Unwind(ctx context.Context, msg *types.MsgUnwind) (*types.MsgUnwindResponse, error) {
	res, err := s.k.Unwind(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s msgServer) Return(ctx context.Context, msg *types.MsgReturn) (*types.MsgReturnResponse, error) {
	amount, err := s.k.Return(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgReturnResponse{Amount: amount}, nil
}

func (s msgServer) WindDown(ctx context.Context, msg *types.MsgWindDown) (*types.MsgWindDownResponse, error) {
	if err := s.k.WindDown(sdk.UnwrapSDKContext(ctx), msg); err != nil {
		return nil, err
	}
	return &types.MsgWindDownResponse{}, nil
}

func (s msgServer) SettleHarvest(ctx context.Context, msg *types.MsgSettleHarvest) (*types.MsgSettleHarvestResponse, error) {
	h, err := s.k.SettleHarvest(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgSettleHarvestResponse{Harvest: h}, nil
}

func (s msgServer) SweepUnrecognized(ctx context.Context, msg *types.MsgSweepUnrecognized) (*types.MsgSweepUnrecognizedResponse, error) {
	amount, err := s.k.SweepUnrecognized(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgSweepUnrecognizedResponse{Amount: amount}, nil
}

func (s msgServer) CreateSimulatedPool(goCtx context.Context, msg *types.MsgCreateSimulatedPool) (*types.MsgCreateSimulatedPoolResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if err := s.governance(msg.Authority); err != nil {
		return nil, err
	}
	if _, err := s.k.simulatedPools(); err != nil {
		return nil, err
	}
	zero := sdkmath.ZeroInt()
	p := types.SimulatedPool{
		Id: msg.Id, DenomA: msg.DenomA, DenomB: msg.DenomB, FeeBps: msg.FeeBps, FeeMode: msg.FeeMode,
		ReserveA: zero, ReserveB: zero, Shares: zero, FeeIndex: zero, ClaimIndexA: zero, ClaimIndexB: zero, UnclaimedA: zero, UnclaimedB: zero,
		State: types.SimulatedPoolState_SIMULATED_POOL_STATE_ACTIVE,
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if taken, err := s.k.SimulatedPools.Has(ctx, p.Id); err != nil {
		return nil, err
	} else if taken {
		return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "simulated pool %s", p.Id)
	}
	if err := s.k.SimulatedPools.Set(ctx, p.Id, p); err != nil {
		return nil, err
	}
	emit(ctx, types.EventSimulatedChanged, p.Id, "state", p.State.String())
	return &types.MsgCreateSimulatedPoolResponse{}, nil
}

func (s msgServer) SetSimulatedPoolState(goCtx context.Context, msg *types.MsgSetSimulatedPoolState) (*types.MsgSetSimulatedPoolStateResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if err := s.governance(msg.Authority); err != nil {
		return nil, err
	}
	venue, err := s.k.simulatedPools()
	if err != nil {
		return nil, err
	}
	p, err := venue.get(ctx, msg.Id)
	if err != nil {
		return nil, err
	}
	p.State = msg.State
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if err := s.k.SimulatedPools.Set(ctx, p.Id, p); err != nil {
		return nil, err
	}
	emit(ctx, types.EventSimulatedChanged, p.Id, "state", p.State.String())
	return &types.MsgSetSimulatedPoolStateResponse{}, nil
}

// trade checks the signer of a call to a test pool and runs it, all or
// nothing.
func (s msgServer) trade(goCtx context.Context, signer string, do func(sdk.Context, *simulatedVenue, sdk.AccAddress) error) error {
	venue, err := s.k.simulatedPools()
	if err != nil {
		return err
	}
	address, err := pledgeway.Address("signer", signer)
	if err != nil {
		return err
	}
	return atomic(sdk.UnwrapSDKContext(goCtx), func(ctx sdk.Context) error { return do(ctx, venue, address) })
}

func (s msgServer) SimulatedProvide(ctx context.Context, msg *types.MsgSimulatedProvide) (*types.MsgSimulatedProvideResponse, error) {
	res := new(types.MsgSimulatedProvideResponse)
	if err := types.ValidateCoins(msg.Max); err != nil {
		return nil, err
	}
	err := s.trade(ctx, msg.Provider, func(ctx sdk.Context, venue *simulatedVenue, provider sdk.AccAddress) (err error) {
		if err := s.k.bank.IsSendEnabledCoins(ctx, msg.Max...); err != nil {
			return err
		}
		if res.Used, _, err = venue.Quote(ctx, msg.Pool, msg.Max); err != nil {
			return err
		}
		if res.Shares, err = venue.Provide(ctx, provider, msg.Pool, res.Used); err != nil {
			return err
		}
		if !msg.MinShares.IsNil() && res.Shares.LT(msg.MinShares) {
			return errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s shares, less than %s", res.Shares, msg.MinShares)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s msgServer) SimulatedWithdraw(ctx context.Context, msg *types.MsgSimulatedWithdraw) (*types.MsgSimulatedWithdrawResponse, error) {
	res := new(types.MsgSimulatedWithdrawResponse)
	err := s.trade(ctx, msg.Provider, func(ctx sdk.Context, venue *simulatedVenue, provider sdk.AccAddress) error {
		before, err := venue.Pool(ctx, msg.Pool)
		if err != nil {
			return err
		}
		if err := venue.Withdraw(ctx, provider, msg.Pool, msg.Shares); err != nil {
			return err
		}
		res.Received = before.Part(msg.Shares)
		return venue.Claim(ctx, provider, msg.Pool)
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s msgServer) SimulatedSwap(ctx context.Context, msg *types.MsgSimulatedSwap) (*types.MsgSimulatedSwapResponse, error) {
	res := new(types.MsgSimulatedSwapResponse)
	err := s.trade(ctx, msg.Trader, func(ctx sdk.Context, venue *simulatedVenue, trader sdk.AccAddress) (err error) {
		if err := s.k.bank.IsSendEnabledCoins(ctx, msg.Input); err != nil {
			return err
		}
		res.Output, err = venue.swap(ctx, trader, msg.Pool, msg.Input, msg.MinOutput)
		return err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s msgServer) UpdateParams(ctx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	if err := s.governance(msg.Authority); err != nil {
		return nil, err
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	if err := s.k.Params.Set(ctx, msg.Params); err != nil {
		return nil, err
	}
	return &types.MsgUpdateParamsResponse{}, nil
}
