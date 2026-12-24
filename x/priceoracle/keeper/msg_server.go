package keeper

import (
	"bytes"
	"context"
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/priceoracle/types"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the message service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

func (s msgServer) authorize(signer string) error {
	if signer != s.k.authority {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s can configure the price oracle", s.k.authority)
	}
	return nil
}

// SetFeed uses the feed's version as its operation ID.
func (s msgServer) SetFeed(goCtx context.Context, msg *types.MsgSetFeed) (*types.MsgSetFeedResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if err := s.authorize(msg.Authority); err != nil {
		return nil, err
	}
	next := msg.Feed
	if err := next.Validate(); err != nil {
		return nil, err
	}
	old, err := s.k.Feeds.Get(ctx, next.Id)
	switch {
	case errors.Is(err, collections.ErrNotFound):
		feeds, err := s.k.feeds(ctx)
		if err != nil {
			return nil, err
		}
		if len(feeds) >= types.MaxFeeds {
			return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "there are already %d feeds", types.MaxFeeds)
		}
	case err != nil:
		return nil, err
	case bytes.Equal(s.k.cdc.MustMarshal(&old), s.k.cdc.MustMarshal(&next)):
		return &types.MsgSetFeedResponse{}, nil
	}
	if next.Version != old.Version+1 {
		return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "the next version of feed %s is %d", next.Id, old.Version+1)
	}
	if err := s.k.Feeds.Set(ctx, next.Id, next); err != nil {
		return nil, err
	}
	ctx.EventManager().EmitEvent(newEvent("PriceFeedChanged", next.Id,
		number("feed_version", int64(next.Version)), number("activation_height", next.ActivationHeight)))
	return &types.MsgSetFeedResponse{}, nil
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
