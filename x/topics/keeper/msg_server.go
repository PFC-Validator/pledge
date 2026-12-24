package keeper

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strconv"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/topics/types"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the transaction service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

var _ types.MsgServer = msgServer{}

func (s msgServer) CreateTopic(goCtx context.Context, msg *types.MsgCreateTopic) (*types.MsgCreateTopicResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	owner, err := pledgeway.Address("owner", msg.Owner)
	if err != nil {
		return nil, err
	}
	params, err := s.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	t := msg.Topic
	if err := t.ValidateSettings(params.MaxIdLength, params.MaxListLength); err != nil {
		return nil, err
	}
	switch current, err := s.k.policy.NamespaceOwner(ctx, pledgeway.Namespace(t.Id)); {
	case err != nil:
		return nil, err
	case !current.Equals(owner):
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own the namespace of %s", msg.Owner, t.Id)
	}
	if has, err := s.k.Topics.Has(ctx, t.Id); err != nil {
		return nil, err
	} else if has {
		return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "topic %s exists", t.Id)
	}
	t.Owner, t.NextSequence, t.FirstSequence, t.PolicyVersion = msg.Owner, 1, 1, 1
	if err := s.k.setTopic(ctx, t); err != nil {
		return nil, err
	}
	emitTopic(ctx, types.EventTopicCreated, t)
	return &types.MsgCreateTopicResponse{}, nil
}

func (s msgServer) UpdateTopic(goCtx context.Context, msg *types.MsgUpdateTopic) (*types.MsgUpdateTopicResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	old, err := s.k.topic(ctx, msg.Topic.Id)
	if err != nil {
		return nil, err
	}
	if old.Owner != msg.Owner {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own %s", msg.Owner, old.Id)
	}
	params, err := s.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	t := msg.Topic
	// The ID was accepted when the topic was created, perhaps under a higher
	// limit, so only its lists are held to the current one.
	if err := t.ValidateSettings(types.MaxIDLength, params.MaxListLength); err != nil {
		return nil, err
	}
	if t.Visibility != old.Visibility {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a topic's visibility cannot change")
	}
	t.Owner, t.NextSequence, t.FirstSequence, t.PolicyVersion = old.Owner, old.NextSequence, old.FirstSequence, old.PolicyVersion+1
	if err := s.k.setTopic(ctx, t); err != nil {
		return nil, err
	}
	emitTopic(ctx, types.EventTopicUpdated, t)
	return &types.MsgUpdateTopicResponse{PolicyVersion: t.PolicyVersion}, nil
}

func emitTopic(ctx sdk.Context, kind string, t types.Topic) {
	emit(ctx, kind, t.Id, "",
		sdk.NewAttribute("owner", t.Owner),
		sdk.NewAttribute("visibility", t.Visibility.String()),
		sdk.NewAttribute("policy_version", strconv.FormatUint(t.PolicyVersion, 10)))
}

func (k *Keeper) publishable(ctx sdk.Context, topic, publisher string) (types.Topic, types.Params, error) {
	t, err := k.topic(ctx, topic)
	if err != nil {
		return t, types.Params{}, err
	}
	if !t.CanPublish(publisher) {
		return t, types.Params{}, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s may not publish to %s", publisher, topic)
	}
	params, err := k.Params.Get(ctx)
	return t, params, err
}

// PublishEvent never puts the payload in an error: the topic may be
// restricted and the publisher may have sent clear text by mistake.
func (s msgServer) PublishEvent(goCtx context.Context, msg *types.MsgPublishEvent) (*types.MsgPublishEventResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if _, err := pledgeway.Address("publisher", msg.Publisher); err != nil {
		return nil, err
	}
	res := &types.MsgPublishEventResponse{}
	return res, s.k.Operations.Once(ctx, msg.Publisher, msg.OperationId, msg, res, func() error {
		t, params, err := s.k.publishable(ctx, msg.Topic, msg.Publisher)
		if err != nil {
			return err
		}
		switch {
		case t.Visibility == types.Visibility_VISIBILITY_RESTRICTED && len(msg.Payload) > 0:
			return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a restricted topic takes a commitment and no payload")
		case t.Visibility == types.Visibility_VISIBILITY_RESTRICTED && len(msg.Commitment) != types.CommitmentSize:
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "a restricted topic needs a commitment of %d bytes", types.CommitmentSize)
		case len(msg.Payload) > int(params.MaxPayloadBytes):
			return errorsmod.Wrapf(pledgeway.ErrLimit, "payload is longer than %d bytes", params.MaxPayloadBytes)
		case t.Visibility == types.Visibility_VISIBILITY_PUBLIC && len(msg.Commitment) > 0 && !bytes.Equal(msg.Commitment, pledgeway.Hash(msg.Payload)):
			return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "commitment is not the SHA-256 of the payload")
		case !slices.Contains(t.Schemas, msg.Schema):
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "topic %s does not list the schema", t.Id)
		}
		res.Sequence, err = s.k.append(ctx, t, types.Entry{
			Kind: types.EntryKind_ENTRY_KIND_EVENT, Publisher: msg.Publisher, Schema: msg.Schema, Payload: msg.Payload, Commitment: msg.Commitment,
		}, msg.OperationId)
		return err
	})
}

func (s msgServer) Enqueue(goCtx context.Context, msg *types.MsgEnqueue) (*types.MsgEnqueueResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if _, err := pledgeway.Address("publisher", msg.Publisher); err != nil {
		return nil, err
	}
	digest, err := msg.Digest()
	if err != nil {
		return nil, err
	}
	// A retry is answered before anything that may have changed since: the
	// publisher's rights, the handler or the time.
	old, err := s.k.command(ctx, msg.Topic, msg.CommandId)
	switch {
	case err == nil && bytes.Equal(old.Digest, digest):
		return &types.MsgEnqueueResponse{Sequence: old.Sequence, Existing: true}, nil
	case err == nil:
		return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "command %s of %s", msg.CommandId, msg.Topic)
	case !errors.Is(err, pledgeway.ErrNotFound):
		return nil, err
	}

	t, params, err := s.k.publishable(ctx, msg.Topic, msg.Publisher)
	if err != nil {
		return nil, err
	}
	if err := pledgeway.ValidateID(msg.CommandId, params.MaxIdLength); err != nil {
		return nil, err
	}
	if len(msg.Body) > int(params.MaxPayloadBytes) {
		return nil, errorsmod.Wrapf(pledgeway.ErrLimit, "body is longer than %d bytes", params.MaxPayloadBytes)
	}
	if err := msg.Deadline.Validate(); err != nil {
		return nil, err
	}
	if msg.Deadline.Reached(ctx) {
		return nil, errorsmod.Wrapf(pledgeway.ErrExpired, "command %s", msg.CommandId)
	}
	h, err := s.k.handler(t, msg.Handler, msg.HandlerVersion)
	if err != nil {
		return nil, err
	}
	if err := h.Validate(ctx, msg.HandlerVersion, msg.Body); err != nil {
		return nil, err
	}

	c := types.Command{
		Topic: t.Id, CommandId: msg.CommandId, Publisher: msg.Publisher, Digest: digest,
		Handler: msg.Handler, HandlerVersion: msg.HandlerVersion, Body: msg.Body, Deadline: msg.Deadline,
		Sequence: t.NextSequence, State: types.CommandState_COMMAND_STATE_PENDING,
	}
	if err := s.k.setCommand(ctx, c, types.CommandState_COMMAND_STATE_UNSPECIFIED); err != nil {
		return nil, err
	}
	sequence, err := s.k.append(ctx, t, types.Entry{
		Kind: types.EntryKind_ENTRY_KIND_COMMAND, Publisher: c.Publisher, Schema: types.CommandSchema(c.Handler, c.HandlerVersion), Payload: c.Body, CommandId: c.CommandId,
	}, c.CommandId)
	return &types.MsgEnqueueResponse{Sequence: sequence}, err
}

func (s msgServer) Execute(goCtx context.Context, msg *types.MsgExecute) (*types.MsgExecuteResponse, error) {
	c, err := s.k.execute(sdk.UnwrapSDKContext(goCtx), msg.Executor, msg.Topic, msg.CommandId)
	if err != nil {
		return nil, err
	}
	return &types.MsgExecuteResponse{Command: c}, nil
}

// pendingCommand returns a command that can still be ended.
func (s msgServer) pendingCommand(ctx sdk.Context, topic, id string) (types.Topic, types.Command, error) {
	t, err := s.k.topic(ctx, topic)
	if err != nil {
		return t, types.Command{}, err
	}
	c, err := s.k.idleCommand(ctx, topic, id)
	if err == nil && c.State != types.CommandState_COMMAND_STATE_PENDING {
		err = errorsmod.Wrapf(pledgeway.ErrState, "command %s is %s", id, c.State)
	}
	return t, c, err
}

func (s msgServer) CancelCommand(goCtx context.Context, msg *types.MsgCancelCommand) (*types.MsgCancelCommandResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	t, c, err := s.pendingCommand(ctx, msg.Topic, msg.CommandId)
	if err != nil {
		return nil, err
	}
	if msg.Signer != c.Publisher && msg.Signer != t.Owner {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s neither published command %s nor owns %s", msg.Signer, c.CommandId, t.Id)
	}
	if _, err := s.k.resolve(ctx, msg.Signer, c, types.CommandState_COMMAND_STATE_CANCELLED, ""); err != nil {
		return nil, err
	}
	return &types.MsgCancelCommandResponse{}, nil
}

func (s msgServer) ExpireCommand(goCtx context.Context, msg *types.MsgExpireCommand) (*types.MsgExpireCommandResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if _, err := pledgeway.Address("signer", msg.Signer); err != nil {
		return nil, err
	}
	_, c, err := s.pendingCommand(ctx, msg.Topic, msg.CommandId)
	if err != nil {
		return nil, err
	}
	if !c.Deadline.Reached(ctx) {
		return nil, errorsmod.Wrapf(pledgeway.ErrState, "command %s has not reached a deadline", c.CommandId)
	}
	if _, err := s.k.expire(ctx, msg.Signer, c); err != nil {
		return nil, err
	}
	return &types.MsgExpireCommandResponse{}, nil
}

func (s msgServer) UpdateParams(goCtx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	if msg.Authority != s.k.authority {
		return nil, errorsmod.Wrapf(govtypes.ErrInvalidSigner, "expected %s, got %s", s.k.authority, msg.Authority)
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	return &types.MsgUpdateParamsResponse{}, s.k.Params.Set(goCtx, msg.Params)
}
