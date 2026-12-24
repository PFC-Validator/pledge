package keeper

import (
	"bytes"
	"encoding/hex"
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/gogoproto/proto"

	obligationstypes "github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/randomness/beacon"
	"github.com/terra-money/core/v2/x/randomness/types"
)

// existing returns the draw when exactly this message made it. A draw ID
// stands for one decision, so another message for it can never succeed.
func (k *Keeper) existing(ctx sdk.Context, id string, msg pledgeway.Marshaler) (d types.Draw, digest []byte, found bool, err error) {
	b, err := pledgeway.SigningBytes(proto.MessageName(msg), msg)
	if err != nil {
		return d, nil, false, err
	}
	digest = pledgeway.Hash(b)
	d, err = k.Draws.Get(ctx, id)
	switch {
	case errors.Is(err, collections.ErrNotFound):
		return d, digest, false, nil
	case err != nil:
		return d, nil, false, err
	case !bytes.Equal(d.Digest, digest):
		return d, nil, false, errorsmod.Wrapf(pledgeway.ErrConflict, "draw %s", id)
	}
	return d, digest, true, nil
}

func (k *Keeper) checkOwner(ctx sdk.Context, namespace, requester string) error {
	signer, err := pledgeway.Address("requester", requester)
	if err != nil {
		return err
	}
	owner, err := k.policy.NamespaceOwner(ctx, namespace)
	if err != nil {
		return err
	}
	if !owner.Equals(signer) {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only the owner of namespace %s can ask for its draws", namespace)
	}
	return nil
}

// commit stores a draw and assigns the first round whose cutoff is still
// ahead. That is what binds the draw before any share exists.
func (k *Keeper) commit(ctx sdk.Context, d types.Draw) (types.DrawRequest, error) {
	height := ctx.BlockHeight()
	epoch, found, err := k.lastEpoch(ctx, func(e types.Epoch) bool { return e.ActivationHeight <= height })
	if err != nil {
		return d.Request, err
	}
	if !found {
		return d.Request, errorsmod.Wrap(pledgeway.ErrState, "no randomness epoch is active")
	}
	round := epoch.NextRound(height)
	cutoff, ok := epoch.Cutoff(round)
	if !ok {
		return d.Request, errorsmod.Wrapf(pledgeway.ErrState, "epoch %d has no more rounds", epoch.Number)
	}
	id := collections.Join(epoch.Number, round)
	switch has, err := k.Rounds.Has(ctx, id); {
	case err != nil:
		return d.Request, err
	case !has:
		if err := k.checkBacklog(ctx); err != nil {
			return d.Request, err
		}
		r := types.Round{Epoch: epoch.Number, Number: round, KeyId: epoch.KeyId, CutoffHeight: cutoff, Status: types.RoundStatus_ROUND_STATUS_PENDING}
		if err := k.Rounds.Set(ctx, id, r); err != nil {
			return d.Request, err
		}
		if err := k.Pending.Set(ctx, id); err != nil {
			return d.Request, err
		}
	}
	d.Height = height
	d.Request.ChainId, d.Request.Epoch, d.Request.KeyId = ctx.ChainID(), epoch.Number, epoch.KeyId
	d.Request.Round, d.Request.CutoffHeight = round, cutoff
	if err := k.Draws.Set(ctx, d.Request.Draw, d); err != nil {
		return d.Request, err
	}
	ctx.EventManager().EmitEvent(newEvent("DrawRequested", d.Request.Draw,
		sdk.NewAttribute("operation_id", d.Request.Draw),
		sdk.NewAttribute("requester", d.Requester),
		sdk.NewAttribute("input_commitment", hex.EncodeToString(d.Request.InputCommitment)),
		sdk.NewAttribute("round", roundName(epoch.Number, round)),
		sdk.NewAttribute("key_id", hex.EncodeToString(epoch.KeyId)),
		number("cutoff_height", cutoff)))
	return d.Request, nil
}

func (k *Keeper) checkBacklog(ctx sdk.Context) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	pending := uint32(0)
	err = k.Pending.Walk(ctx, nil, func(roundID) (bool, error) {
		pending++
		return pending >= params.MaxPendingRounds, nil
	})
	if err == nil && pending >= params.MaxPendingRounds {
		err = errorsmod.Wrapf(pledgeway.ErrLimit, "%d rounds are waiting for shares already", pending)
	}
	return err
}

// Request commits an input that only the requester understands.
func (k *Keeper) Request(ctx sdk.Context, msg *types.MsgRequestRandomness) (types.DrawRequest, bool, error) {
	old, digest, found, err := k.existing(ctx, msg.Draw, msg)
	if err != nil || found {
		return old.Request, found, err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return types.DrawRequest{}, false, err
	}
	namespace, name, err := types.ValidateDraw(msg.Draw, params.MaxIdLength)
	if err != nil {
		return types.DrawRequest{}, false, err
	}
	if types.IsAudit(name) {
		return types.DrawRequest{}, false, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "only CommitAudit makes draws named %s*", types.AuditPrefix)
	}
	if err := types.ValidateInput(msg.InputCommitment, msg.SamplingRule); err != nil {
		return types.DrawRequest{}, false, err
	}
	if err := k.checkOwner(ctx, namespace, msg.Requester); err != nil {
		return types.DrawRequest{}, false, err
	}
	request, err := k.commit(ctx, types.Draw{
		Request:   types.DrawRequest{Draw: msg.Draw, InputCommitment: msg.InputCommitment, SamplingRule: msg.SamplingRule},
		Requester: msg.Requester, Digest: digest,
	})
	return request, false, err
}

// CommitAudit checks that every obligation was funded by the funder in the
// named month, stores the list and commits the draw over it. An obligation has
// one namespace, one funder and one month of funding, and they name the audit,
// so it can be in no other. Otherwise one list could be drawn under several
// names until a draw pleases.
func (k *Keeper) CommitAudit(ctx sdk.Context, msg *types.MsgCommitAudit) (types.DrawRequest, bool, error) {
	draw := msg.Namespace + "/" + types.AuditName(msg.Period, msg.Funder)
	old, digest, found, err := k.existing(ctx, draw, msg)
	if err != nil || found {
		return old.Request, found, err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return types.DrawRequest{}, false, err
	}
	if _, _, err := types.ValidateDraw(draw, params.MaxIdLength); err != nil {
		return types.DrawRequest{}, false, err
	}
	if _, err := pledgeway.Address("funder", msg.Funder); err != nil {
		return types.DrawRequest{}, false, err
	}
	if err := types.ValidatePeriod(msg.Period); err != nil {
		return types.DrawRequest{}, false, err
	}
	// There is one audit of a month, so what is funded after it would never be
	// in any.
	if msg.Period >= types.PeriodOf(ctx.BlockTime()) {
		return types.DrawRequest{}, false, errorsmod.Wrapf(pledgeway.ErrState, "period %s has not ended", msg.Period)
	}
	population := types.Population{
		Subject: msg.Funder, Period: msg.Period, EligibilityHeight: ctx.BlockHeight(),
		Count: uint32(len(msg.Obligations)), SampleSize: msg.SampleSize, Members: msg.Obligations,
	}
	if err := population.ValidateShape(params.MaxPopulation); err != nil {
		return types.DrawRequest{}, false, err
	}
	if err := k.checkOwner(ctx, msg.Namespace, msg.Requester); err != nil {
		return types.DrawRequest{}, false, err
	}
	month, err := k.span(ctx, msg.Period)
	if err != nil {
		return types.DrawRequest{}, false, err
	}
	for _, id := range msg.Obligations {
		if err := k.checkEligible(ctx, id, msg.Namespace, msg.Funder, month, params.MaxIdLength); err != nil {
			return types.DrawRequest{}, false, err
		}
	}
	request, err := k.commit(ctx, types.Draw{
		Request:   types.DrawRequest{Draw: draw, InputCommitment: population.Commitment(), SamplingRule: beacon.SamplingRule},
		Requester: msg.Requester, Digest: digest,
	})
	if err != nil {
		return types.DrawRequest{}, false, err
	}
	return request, false, k.Audits.Set(ctx, draw, population)
}

func (k *Keeper) checkEligible(ctx sdk.Context, id, namespace, funder string, month span, max uint32) error {
	in, _, err := pledgeway.ParseRef(id, max)
	if err != nil {
		return err
	}
	o, err := k.obligations.GetObligation(ctx, id)
	if err != nil {
		return err
	}
	if in != namespace || o.Terms.Funder != funder {
		return errorsmod.Wrapf(pledgeway.ErrState, "obligation %s is not in namespace %s with funder %s", id, namespace, funder)
	}
	funded := o.State == obligationstypes.ObligationState_OBLIGATION_STATE_FUNDED || o.State == obligationstypes.ObligationState_OBLIGATION_STATE_CLOSED
	if !funded || o.Funding == nil {
		return errorsmod.Wrapf(pledgeway.ErrState, "obligation %s is not funded", id)
	}
	if h := o.Funding.Height; h < month.first || h > month.last {
		return errorsmod.Wrapf(pledgeway.ErrState, "obligation %s was funded at height %d, and the month has heights %d to %d", id, h, month.first, month.last)
	}
	return nil
}
