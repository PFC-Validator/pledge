package keeper

import (
	"context"
	"math"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/policy/types"
)

type msgServer struct{ k *Keeper }

// NewMsgServerImpl returns the transaction service.
func NewMsgServerImpl(k *Keeper) types.MsgServer { return msgServer{k: k} }

var _ types.MsgServer = msgServer{}

func (s msgServer) CreateNamespace(goCtx context.Context, msg *types.MsgCreateNamespace) (*types.MsgCreateNamespaceResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if _, err := pledgeway.Address("owner", msg.Owner); err != nil {
		return nil, err
	}
	if err := pledgeway.ValidateID(msg.Name, types.MaxIDLength); err != nil {
		return nil, err
	}
	if taken, err := s.k.Namespaces.Has(ctx, msg.Name); err != nil {
		return nil, err
	} else if taken {
		return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "namespace %s", msg.Name)
	}
	if err := s.k.Namespaces.Set(ctx, msg.Name, types.Namespace{Name: msg.Name, Owner: msg.Owner, CreatedHeight: ctx.BlockHeight()}); err != nil {
		return nil, err
	}
	emitChanged(ctx, "namespace_created", msg.Name, 0, msg.Owner, "")
	return &types.MsgCreateNamespaceResponse{}, nil
}

func (s msgServer) TransferNamespace(goCtx context.Context, msg *types.MsgTransferNamespace) (*types.MsgTransferNamespaceResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	n, err := s.k.ownedNamespace(ctx, msg.Name, msg.Owner)
	if err != nil {
		return nil, err
	}
	if _, err := pledgeway.Address("new_owner", msg.NewOwner); err != nil {
		return nil, err
	}
	n.Owner = msg.NewOwner
	if err := s.k.Namespaces.Set(ctx, n.Name, n); err != nil {
		return nil, err
	}
	emitChanged(ctx, "namespace_transferred", n.Name, 0, msg.Owner, "", sdk.NewAttribute("new_owner", msg.NewOwner))
	return &types.MsgTransferNamespaceResponse{}, nil
}

func (s msgServer) SetRules(goCtx context.Context, msg *types.MsgSetRules) (*types.MsgSetRulesResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	params, err := s.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	next := msg.Rules.WithDefaults()
	if err := next.Validate(params); err != nil {
		return nil, err
	}
	exists, err := s.k.RulesVersions.Has(ctx, next.Scope)
	if err != nil {
		return nil, err
	}
	var version uint64
	if exists {
		old, err := s.k.rules(ctx, next.Scope)
		if err != nil {
			return nil, err
		}
		version, err = s.k.tightenRules(ctx, msg.Signer, old, next)
		if err != nil {
			return nil, err
		}
	} else if version, err = s.k.createRules(ctx, msg.Signer, next); err != nil {
		return nil, err
	}
	return &types.MsgSetRulesResponse{Version: version}, nil
}

func (s msgServer) Pause(goCtx context.Context, msg *types.MsgPause) (*types.MsgPauseResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	rules, params, err := s.k.guarded(ctx, msg.Scope, msg.Signer)
	if err != nil {
		return nil, err
	}
	if len(rules.Recovery) == 0 {
		return nil, errorsmod.Wrapf(pledgeway.ErrState, "%s has no recovery members, so nobody could lift a pause", msg.Scope)
	}
	if err := types.ValidatePausable(msg.Action); err != nil {
		return nil, err
	}
	if err := params.CheckReason(msg.Reason); err != nil {
		return nil, err
	}
	key := collections.Join(msg.Scope, msg.Action)
	old, paused, err := find(ctx, s.k.Pauses, key)
	if err != nil {
		return nil, err
	}
	if paused {
		if err := checkReplace(rules, msg.Signer, old.PausedBy); err != nil {
			return nil, err
		}
	}
	// The limit never stands in the way of pausing everything.
	if !paused && msg.Action != types.EveryAction {
		pauses, err := s.k.pauses(ctx, msg.Scope)
		if err != nil {
			return nil, err
		}
		if err := params.CheckList("pauses", len(pauses)+1); err != nil {
			return nil, err
		}
	}
	// Pausing again moves the height, which can keep a relaxation requested
	// earlier from lifting it.
	pause := types.Pause{Scope: msg.Scope, Action: msg.Action, PausedBy: msg.Signer, Height: ctx.BlockHeight(), Reason: msg.Reason}
	if err := s.k.Pauses.Set(ctx, key, pause); err != nil {
		return nil, err
	}
	ctx.EventManager().EmitEvent(newEvent(eventActionPaused, msg.Scope,
		sdk.NewAttribute("action", msg.Action),
		sdk.NewAttribute("rules_version", strconv.FormatUint(rules.Version, 10)),
		sdk.NewAttribute("effective_height", strconv.FormatInt(ctx.BlockHeight(), 10)),
		sdk.NewAttribute("initiator", msg.Signer),
		sdk.NewAttribute("reason", msg.Reason),
	))
	return &types.MsgPauseResponse{}, nil
}

func (s msgServer) BlockWallet(goCtx context.Context, msg *types.MsgBlockWallet) (*types.MsgBlockWalletResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	rules, params, err := s.k.guarded(ctx, msg.Scope, msg.Signer)
	if err != nil {
		return nil, err
	}
	w := types.BlockedWallet{
		Scope: msg.Scope, Address: msg.Address, Direction: msg.Direction, BlockedBy: msg.Signer,
		Height: ctx.BlockHeight(), Reason: msg.Reason, ReviewUnixTime: msg.ReviewUnixTime,
	}
	if err := w.ValidateTarget(); err != nil {
		return nil, err
	}
	if err := params.CheckReason(w.Reason); err != nil {
		return nil, err
	}
	if w.ReviewUnixTime < 0 {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "review_unix_time cannot be negative")
	}
	if old, found, err := find(ctx, s.k.BlockedWallets, blockedKey(w)); err != nil {
		return nil, err
	} else if found {
		if err := checkReplace(rules, msg.Signer, old.BlockedBy); err != nil {
			return nil, err
		}
	}
	if err := s.k.BlockedWallets.Set(ctx, blockedKey(w), w); err != nil {
		return nil, err
	}
	emitChanged(ctx, "wallet_blocked", w.Scope, rules.Version, msg.Signer, w.Reason,
		sdk.NewAttribute("address", w.Address), sdk.NewAttribute("direction", w.Direction.String()))
	return &types.MsgBlockWalletResponse{}, nil
}

func (s msgServer) AddBeneficiary(goCtx context.Context, msg *types.MsgAddBeneficiary) (*types.MsgAddBeneficiaryResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	rules, err := s.k.rules(ctx, msg.Scope)
	if err != nil {
		return nil, err
	}
	// A new payee redirects funds, which a guardian never may.
	if msg.Signer != rules.Admin || msg.Signer == rules.Guardian {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only an admin of %s who is not its guardian can add a beneficiary", msg.Scope)
	}
	if _, err := pledgeway.Address("beneficiary", msg.Address); err != nil {
		return nil, err
	}
	key := collections.Join(msg.Scope, msg.Address)
	b, found, err := find(ctx, s.k.Beneficiaries, key)
	if err != nil {
		return nil, err
	}
	if found && !b.Removed {
		return nil, errorsmod.Wrapf(pledgeway.ErrState, "%s is already a beneficiary of %s", msg.Address, msg.Scope)
	}
	b = types.Beneficiary{
		Scope: msg.Scope, Address: msg.Address, AddedHeight: ctx.BlockHeight(),
		EligibleHeight: ctx.BlockHeight() + int64(rules.BeneficiaryCooldownBlocks), Generation: b.Generation + 1,
	}
	if err := s.k.Beneficiaries.Set(ctx, key, b); err != nil {
		return nil, err
	}
	emitChanged(ctx, "beneficiary_added", msg.Scope, rules.Version, msg.Signer, "",
		sdk.NewAttribute("address", b.Address), sdk.NewAttribute("eligible_height", strconv.FormatInt(b.EligibleHeight, 10)))
	return &types.MsgAddBeneficiaryResponse{EligibleHeight: b.EligibleHeight}, nil
}

func (s msgServer) RemoveBeneficiary(goCtx context.Context, msg *types.MsgRemoveBeneficiary) (*types.MsgRemoveBeneficiaryResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	rules, _, err := s.k.guarded(ctx, msg.Scope, msg.Signer)
	if err != nil {
		return nil, err
	}
	b, err := s.k.beneficiary(ctx, msg.Scope, msg.Address)
	if err != nil {
		return nil, err
	}
	b.Removed = true
	if err := s.k.Beneficiaries.Set(ctx, collections.Join(b.Scope, b.Address), b); err != nil {
		return nil, err
	}
	emitChanged(ctx, "beneficiary_removed", msg.Scope, rules.Version, msg.Signer, "", sdk.NewAttribute("address", b.Address))
	return &types.MsgRemoveBeneficiaryResponse{}, nil
}

func (s msgServer) RequestRelaxation(goCtx context.Context, msg *types.MsgRequestRelaxation) (*types.MsgRequestRelaxationResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	rules, err := s.k.rules(ctx, msg.Scope)
	if err != nil {
		return nil, err
	}
	params, err := s.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	relaxation := msg.Relaxation
	if relaxation.Rules != nil {
		next := relaxation.Rules.WithDefaults()
		relaxation.Rules = &next
	}
	if err := relaxation.Validate(msg.Scope, params); err != nil {
		return nil, err
	}
	change, err := s.k.requestRelaxation(ctx, msg.Signer, rules, relaxation)
	if err != nil {
		return nil, err
	}
	var reason string
	if relaxation.Rules != nil {
		reason = relaxation.Rules.Reason
	}
	emitChanged(ctx, "relaxation_requested", msg.Scope, rules.Version, msg.Signer, reason,
		changeID(change.Id), sdk.NewAttribute("eligible_height", strconv.FormatInt(change.EligibleHeight, 10)))
	return &types.MsgRequestRelaxationResponse{ChangeId: change.Id, EligibleHeight: change.EligibleHeight}, nil
}

func (s msgServer) ApproveRelaxation(goCtx context.Context, msg *types.MsgApproveRelaxation) (*types.MsgApproveRelaxationResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	change, rules, err := s.k.pendingChange(ctx, msg.ChangeId)
	if err != nil {
		return nil, err
	}
	applied, err := s.k.approve(ctx, msg.Signer, change, rules)
	if err != nil {
		return nil, err
	}
	kind := "relaxation_approved"
	if applied {
		kind = "relaxation_applied"
	}
	emitChanged(ctx, kind, change.Scope, rules.Version, msg.Signer, "", changeID(change.Id))
	return &types.MsgApproveRelaxationResponse{Applied: applied}, nil
}

func (s msgServer) CancelPendingChange(goCtx context.Context, msg *types.MsgCancelPendingChange) (*types.MsgCancelPendingChangeResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	change, rules, err := s.k.pendingChange(ctx, msg.ChangeId)
	if err != nil {
		return nil, err
	}
	if msg.Signer != rules.Guardian && !isRecovery(rules, msg.Signer) {
		base, err := s.k.Rules.Get(ctx, collections.Join(change.Scope, change.RulesVersion))
		if err != nil {
			return nil, err
		}
		if msg.Signer != rules.Admin || requestedByRecovery(base, change) {
			return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized,
				"only the guardian or a recovery member of %s can cancel change %d, or the admin when recovery did not request it", change.Scope, change.Id)
		}
	}
	change.State = types.ChangeState_CHANGE_STATE_CANCELLED
	if err := s.k.Changes.Set(ctx, change.Id, change); err != nil {
		return nil, err
	}
	emitChanged(ctx, "relaxation_cancelled", change.Scope, rules.Version, msg.Signer, "", changeID(change.Id))
	return &types.MsgCancelPendingChangeResponse{}, nil
}

func (s msgServer) CreateFeed(goCtx context.Context, msg *types.MsgCreateFeed) (*types.MsgCreateFeedResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	feed := types.Feed{Id: msg.Id, Publisher: msg.Publisher, StaleAfterBlocks: msg.StaleAfterBlocks}
	if err := feed.Validate(); err != nil {
		return nil, err
	}
	if _, err := s.k.ownedNamespace(ctx, pledgeway.Namespace(msg.Id), msg.Signer); err != nil {
		return nil, err
	}
	if exists, err := s.k.Feeds.Has(ctx, msg.Id); err != nil {
		return nil, err
	} else if exists {
		return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "feed %s", msg.Id)
	}
	if err := s.k.Feeds.Set(ctx, feed.Id, feed); err != nil {
		return nil, err
	}
	emitChanged(ctx, "feed_created", feed.Id, 0, msg.Signer, "")
	return &types.MsgCreateFeedResponse{}, nil
}

func (s msgServer) PublishFeed(goCtx context.Context, msg *types.MsgPublishFeed) (*types.MsgPublishFeedResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	params, err := s.k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	if err := params.CheckList("the feed update", len(msg.Upserts)+len(msg.Removals)); err != nil {
		return nil, err
	}
	feed, err := s.k.Feeds.Get(ctx, msg.Id)
	if err != nil {
		return nil, notFound(err, "feed %.80q", msg.Id)
	}
	if msg.Publisher != feed.Publisher {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only the publisher can update feed %s", feed.Id)
	}
	if feed.Sequence == math.MaxUint64 || msg.Sequence != feed.Sequence+1 {
		return nil, errorsmod.Wrapf(pledgeway.ErrState, "feed %s is at sequence %d", feed.Id, feed.Sequence)
	}
	named := make(map[string]bool, len(msg.Upserts)+len(msg.Removals))
	for _, e := range msg.Upserts {
		if e.Feed != "" && e.Feed != feed.Id || named[e.Address] {
			return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "entry %.80q is repeated or belongs to another feed", e.Address)
		}
		named[e.Address] = true
		if err := e.Validate(params); err != nil {
			return nil, err
		}
		e.Feed = feed.Id
		if err := s.k.FeedEntries.Set(ctx, collections.Join(feed.Id, e.Address), e); err != nil {
			return nil, err
		}
	}
	for _, address := range msg.Removals {
		if named[address] {
			return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "entry %.80q is repeated", address)
		}
		named[address] = true
		key := collections.Join(feed.Id, address)
		if _, err := s.k.FeedEntries.Get(ctx, key); err != nil {
			return nil, notFound(err, "entry %.80q of feed %s", address, feed.Id)
		}
		if err := s.k.FeedEntries.Remove(ctx, key); err != nil {
			return nil, err
		}
	}
	feed.Sequence, feed.UpdatedHeight = msg.Sequence, ctx.BlockHeight()
	if err := s.k.Feeds.Set(ctx, feed.Id, feed); err != nil {
		return nil, err
	}
	emitChanged(ctx, "feed_published", feed.Id, 0, msg.Publisher, "",
		sdk.NewAttribute("sequence", strconv.FormatUint(feed.Sequence, 10)),
		sdk.NewAttribute("upserts", strconv.Itoa(len(msg.Upserts))),
		sdk.NewAttribute("removals", strconv.Itoa(len(msg.Removals))))
	return &types.MsgPublishFeedResponse{}, nil
}

func (s msgServer) UpdateParams(goCtx context.Context, msg *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	ctx := sdk.UnwrapSDKContext(goCtx)
	if msg.Authority != s.k.authority {
		return nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s can change the parameters", s.k.authority)
	}
	if err := msg.Params.Validate(); err != nil {
		return nil, err
	}
	return &types.MsgUpdateParamsResponse{}, s.k.Params.Set(ctx, msg.Params)
}

func changeID(id uint64) sdk.Attribute {
	return sdk.NewAttribute("change_id", strconv.FormatUint(id, 10))
}
