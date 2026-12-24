package keeper

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/randomness/types"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the message service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

func (s msgServer) authorize(signer string) error {
	if signer != s.k.authority {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s can configure randomness", s.k.authority)
	}
	return nil
}

func (s msgServer) RequestRandomness(ctx context.Context, msg *types.MsgRequestRandomness) (*types.MsgRequestRandomnessResponse, error) {
	request, existing, err := s.k.Request(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgRequestRandomnessResponse{Request: request, Existing: existing}, nil
}

func (s msgServer) CommitAudit(ctx context.Context, msg *types.MsgCommitAudit) (*types.MsgCommitAuditResponse, error) {
	request, existing, err := s.k.CommitAudit(sdk.UnwrapSDKContext(ctx), msg)
	if err != nil {
		return nil, err
	}
	return &types.MsgCommitAuditResponse{Request: request, Existing: existing}, nil
}

// RegisterEpoch uses the epoch's number as its operation ID.
func (s msgServer) RegisterEpoch(goCtx context.Context, msg *types.MsgRegisterEpoch) (*types.MsgRegisterEpochResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if err := s.authorize(msg.Authority); err != nil {
		return nil, err
	}
	next, err := msg.Epoch.Assign(ctx.ChainID())
	if err != nil {
		return nil, err
	}
	old, err := s.k.Epochs.Get(ctx, next.Number)
	if err == nil {
		next.RegisteredHeight = old.RegisteredHeight
		if same, err := equal(&old, &next); err != nil || !same {
			return nil, errors.Join(errorsmod.Wrapf(pledgeway.ErrConflict, "epoch %d", next.Number), err)
		}
		return &types.MsgRegisterEpochResponse{KeyId: old.KeyId}, nil
	}
	if !errors.Is(err, collections.ErrNotFound) {
		return nil, err
	}
	last, _, err := s.k.lastEpoch(ctx, func(types.Epoch) bool { return true })
	if err != nil {
		return nil, err
	}
	if last.Number > 0 {
		if err := next.Follows(last); err != nil {
			return nil, err
		}
	} else if next.Number != 1 {
		return nil, errorsmod.Wrap(pledgeway.ErrState, "the first epoch is 1")
	}
	if next.ActivationHeight <= ctx.BlockHeight() {
		return nil, errorsmod.Wrapf(pledgeway.ErrState, "epoch %d must start above the current height", next.Number)
	}
	next.RegisteredHeight = ctx.BlockHeight()
	if err := s.k.Epochs.Set(ctx, next.Number, next); err != nil {
		return nil, err
	}
	ctx.EventManager().EmitEvent(newEvent("EpochRegistered", strconv.FormatUint(next.Number, 10),
		sdk.NewAttribute("key_id", hex.EncodeToString(next.KeyId)), number("activation_height", next.ActivationHeight)))
	return &types.MsgRegisterEpochResponse{KeyId: next.KeyId}, nil
}

func equal(a, b *types.Epoch) (bool, error) {
	x, err := a.Marshal()
	if err != nil {
		return false, err
	}
	y, err := b.Marshal()
	return bytes.Equal(x, y), err
}

// MarkUnavailable ends the round for ever. Its draws keep their IDs, so the
// failed procedure stays on record and cannot be drawn again.
func (s msgServer) MarkUnavailable(goCtx context.Context, msg *types.MsgMarkUnavailable) (*types.MsgMarkUnavailableResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if err := s.authorize(msg.Authority); err != nil {
		return nil, err
	}
	if msg.Reason == "" || len(msg.Reason) > types.MaxReasonLength {
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "a reason has from 1 to %d bytes", types.MaxReasonLength)
	}
	r, err := s.k.round(ctx, msg.Epoch, msg.Round)
	if err != nil {
		return nil, err
	}
	name := roundName(r.Epoch, r.Number)
	if r.Status == types.RoundStatus_ROUND_STATUS_UNAVAILABLE && r.Reason == msg.Reason {
		return &types.MsgMarkUnavailableResponse{}, nil
	}
	if r.Status != types.RoundStatus_ROUND_STATUS_PENDING {
		return nil, errorsmod.Wrapf(pledgeway.ErrState, "round %s has already ended", name)
	}
	params, err := s.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	if since := r.CutoffHeight + int64(params.MinStallBlocks); ctx.BlockHeight() < since {
		return nil, errorsmod.Wrapf(pledgeway.ErrState, "round %s can be given up from height %d", name, since)
	}
	r.Status, r.Reason = types.RoundStatus_ROUND_STATUS_UNAVAILABLE, msg.Reason
	if err := s.k.resolve(ctx, r); err != nil {
		return nil, err
	}
	ctx.EventManager().EmitEvent(newEvent("RoundUnavailable", name, sdk.NewAttribute("reason", r.Reason)))
	return &types.MsgMarkUnavailableResponse{}, nil
}

func (s msgServer) UpdateParams(ctx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	if err := s.authorize(msg.Authority); err != nil {
		return nil, err
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	return &types.MsgUpdateParamsResponse{}, s.k.Params.Set(ctx, msg.Params)
}
