package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/marketprivacy/types"
	"github.com/terra-money/core/v2/x/pledgeway"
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

func (s msgServer) RegisterVenue(ctx context.Context, msg *types.MsgRegisterVenue) (*types.MsgRegisterVenueResponse, error) {
	return answer(&types.MsgRegisterVenueResponse{}, s.k.RegisterVenue(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) SetVenueActive(ctx context.Context, msg *types.MsgSetVenueActive) (*types.MsgSetVenueActiveResponse, error) {
	return answer(&types.MsgSetVenueActiveResponse{}, s.k.SetVenueActive(sdk.UnwrapSDKContext(ctx), msg))
}

func (s msgServer) Commit(ctx context.Context, msg *types.MsgCommit) (*types.MsgCommitResponse, error) {
	sequence, existing, err := s.k.Commit(sdk.UnwrapSDKContext(ctx), msg)
	return answer(&types.MsgCommitResponse{Sequence: sequence, Existing: existing}, err)
}

func (s msgServer) Reveal(ctx context.Context, msg *types.MsgReveal) (*types.MsgRevealResponse, error) {
	id, existing, err := s.k.Reveal(sdk.UnwrapSDKContext(ctx), msg)
	return answer(&types.MsgRevealResponse{IntentId: id, Existing: existing}, err)
}

func (s msgServer) Advance(ctx context.Context, msg *types.MsgAdvance) (*types.MsgAdvanceResponse, error) {
	round, handled, err := s.k.Advance(sdk.UnwrapSDKContext(ctx), msg)
	return answer(&types.MsgAdvanceResponse{Round: round, Handled: handled}, err)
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
