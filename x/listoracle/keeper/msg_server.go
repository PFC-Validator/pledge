package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/gogoproto/proto"

	"github.com/terra-money/core/v2/x/listoracle/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the message service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

func (s msgServer) authorize(signer string) error {
	if signer != s.k.authority {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s can configure the wallet list oracle", s.k.authority)
	}
	return nil
}

// SetSource uses the source's version as its operation ID.
func (s msgServer) SetSource(goCtx context.Context, msg *types.MsgSetSource) (*types.MsgSetSourceResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if err := s.authorize(msg.Authority); err != nil {
		return nil, err
	}
	next := msg.Source
	if err := next.Validate(); err != nil {
		return nil, err
	}
	old, err := s.k.Sources.Get(ctx, next.Id)
	switch {
	case errors.Is(err, collections.ErrNotFound):
		sources, err := s.k.sources(ctx)
		if err != nil {
			return nil, err
		}
		if len(sources) >= types.MaxSources {
			return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "there are already %d sources", types.MaxSources)
		}
	case err != nil:
		return nil, err
	case proto.Equal(&old, &next):
		return &types.MsgSetSourceResponse{}, nil
	}
	if next.Version != old.Version+1 {
		return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "the next version of source %s is %d", next.Id, old.Version+1)
	}
	if err := s.k.Sources.Set(ctx, next.Id, next); err != nil {
		return nil, err
	}
	// Validators agreed on the batch under the old version.
	if err := s.k.Loads.Remove(ctx, next.Id); err != nil {
		return nil, err
	}
	ctx.EventManager().EmitEvent(newEvent("WalletSourceChanged", next.Id,
		number("source_version", next.Version), number("activation_height", next.ActivationHeight)))
	return &types.MsgSetSourceResponse{}, nil
}

func (s msgServer) UpdateParams(goCtx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	if err := s.authorize(msg.Authority); err != nil {
		return nil, err
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	return &types.MsgUpdateParamsResponse{}, s.k.Params.Set(sdk.UnwrapSDKContext(goCtx), msg.Params)
}
