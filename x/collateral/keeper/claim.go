package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/collateral/types"
	intentstypes "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// CanRelease makes the keeper the guard of its own guarantees. It refuses
// while a claim is open, whether or not the deadline has passed.
func (k *Keeper) CanRelease(ctx sdk.Context, r types.Reservation) error {
	open, err := k.openClaims(ctx, r.Id)
	if err != nil {
		return err
	}
	if len(open) > 0 {
		return errorsmod.Wrapf(pledgeway.ErrState, "reservation %s has %d open claims", r.Id, len(open))
	}
	return nil
}

// openClaim is an entry of OpenClaims.
type openClaim = collections.KeyValue[pairKey, sdkmath.Int]

// openClaims lists a reservation's open claims. OpenClaim bounds the list.
func (k *Keeper) openClaims(ctx sdk.Context, reservation string) ([]openClaim, error) {
	it, err := k.OpenClaims.Iterate(ctx, collections.NewPrefixedPairRange[string, string](reservation))
	if err != nil {
		return nil, err
	}
	return it.KeyValues()
}

func sum(claims []openClaim) sdkmath.Int {
	total := sdkmath.ZeroInt()
	for _, c := range claims {
		total = total.Add(c.Value)
	}
	return total
}

// moveClaims gives a reservation's open claims to its replacement.
func (k *Keeper) moveClaims(ctx sdk.Context, old, next types.Reservation) error {
	open, err := k.openClaims(ctx, old.Id)
	if err != nil || len(open) == 0 {
		return err
	}
	if next.Beneficiary != old.Beneficiary {
		return errorsmod.Wrapf(pledgeway.ErrState, "the beneficiary of reservation %s has open claims", old.Id)
	}
	// One claim takes all of a reservation without partial payments.
	next.Remaining = next.Amount
	if total := sum(open); !next.Payable(total, sdkmath.ZeroInt()) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "open claims of %s would not be payable from %s", total, next.Amount)
	}
	for _, o := range open {
		c, err := k.Claims.Get(ctx, o.Key)
		if err != nil {
			return err
		}
		if err := k.Claims.Remove(ctx, o.Key); err != nil {
			return err
		}
		if err := k.OpenClaims.Remove(ctx, o.Key); err != nil {
			return err
		}
		c.Reservation = next.Id
		if err := k.setClaim(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

// setClaim stores a claim and keeps OpenClaims in step.
func (k *Keeper) setClaim(ctx sdk.Context, c types.Claim) error {
	key := collections.Join(c.Reservation, c.ClaimId)
	if err := k.Claims.Set(ctx, key, c); err != nil {
		return err
	}
	if c.State == types.ClaimState_CLAIM_STATE_OPEN {
		return k.OpenClaims.Set(ctx, key, c.Amount)
	}
	return k.OpenClaims.Remove(ctx, key)
}

// getClaim returns a claim, or pledgeway.ErrNotFound.
func (k *Keeper) getClaim(ctx sdk.Context, reservation, id string) (types.Claim, error) {
	c, err := k.Claims.Get(ctx, collections.Join(reservation, id))
	return c, notFound(err, "claim", types.PaymentID(reservation, id))
}

// OpenClaim lets the beneficiary call on a guarantee before its deadline. The
// same request again changes nothing.
func (k *Keeper) OpenClaim(ctx sdk.Context, msg *types.MsgOpenClaim) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if err := pledgeway.ValidateID(msg.ClaimId, params.MaxIdLength); err != nil {
		return err
	}
	if err := types.ValidateAmount(msg.Amount); err != nil {
		return err
	}
	r, err := k.GetReservation(ctx, msg.Reservation)
	if err != nil {
		return err
	}
	if r.Handler != expected.HandlerGuarantee {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "reservation %s is not a guarantee", r.Id)
	}
	if r.Beneficiary != msg.Beneficiary {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q is not the beneficiary of %s", msg.Beneficiary, r.Id)
	}
	old, err := k.getClaim(ctx, r.Id, msg.ClaimId)
	if err == nil && !old.Amount.Equal(msg.Amount) {
		return errorsmod.Wrapf(pledgeway.ErrConflict, "claim %s", msg.ClaimId)
	}
	if err == nil || !errors.Is(err, pledgeway.ErrNotFound) {
		return err
	}
	if err := requireActive(r); err != nil {
		return err
	}
	if r.Expires.Reached(ctx) {
		return errorsmod.Wrapf(pledgeway.ErrExpired, "reservation %s", r.Id)
	}
	open, err := k.openClaims(ctx, r.Id)
	if err != nil {
		return err
	}
	if len(open) >= int(params.MaxListLength) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "reservation %s already has %d open claims", r.Id, len(open))
	}
	if total := sum(open); !r.Payable(msg.Amount, total) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "a claim of %s on %s, of which %s is claimed and partial payment is %t",
			msg.Amount, r.Remaining, total, r.AllowPartial)
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		emit(ctx, types.EventClaimOpened, r.Id,
			sdk.NewAttribute(types.AttributeClaimID, msg.ClaimId),
			sdk.NewAttribute(types.AttributeAmount, msg.Amount.String()))
		return k.setClaim(ctx, types.Claim{
			Reservation: r.Id, ClaimId: msg.ClaimId, Amount: msg.Amount,
			State: types.ClaimState_CLAIM_STATE_OPEN, OpenedHeight: ctx.BlockHeight(),
		})
	})
}

// CloseClaim lets the beneficiary withdraw a claim and the namespace owner
// reject it.
func (k *Keeper) CloseClaim(ctx sdk.Context, msg *types.MsgCloseClaim) error {
	if err := types.ValidateReason(msg.Reason); err != nil {
		return err
	}
	r, err := k.GetReservation(ctx, msg.Reservation)
	if err != nil {
		return err
	}
	state := types.ClaimState_CLAIM_STATE_WITHDRAWN
	if msg.Signer != r.Beneficiary {
		owner, err := k.policy.NamespaceOwner(ctx, pledgeway.Namespace(r.Id))
		if err != nil {
			return err
		}
		if owner.String() != msg.Signer {
			return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q may not close claims on %s", msg.Signer, r.Id)
		}
		state = types.ClaimState_CLAIM_STATE_REJECTED
	}
	c, err := k.getClaim(ctx, r.Id, msg.ClaimId)
	if err != nil {
		return err
	}
	return atomic(ctx, func(ctx sdk.Context) error { return k.closeClaim(ctx, c, state, msg.Reason) })
}

func (k *Keeper) closeClaim(ctx sdk.Context, c types.Claim, state types.ClaimState, reason string) error {
	if c.State != types.ClaimState_CLAIM_STATE_OPEN {
		return errorsmod.Wrapf(pledgeway.ErrState, "claim %s is in state %s", c.ClaimId, c.State)
	}
	c.State, c.Reason, c.ClosedHeight = state, reason, ctx.BlockHeight()
	emit(ctx, types.EventClaimClosed, c.Reservation,
		sdk.NewAttribute(types.AttributeClaimID, c.ClaimId),
		sdk.NewAttribute(types.AttributeState, state.String()),
		sdk.NewAttribute(types.AttributeAmount, c.Amount.String()))
	return k.setClaim(ctx, c)
}

// GuaranteeHandler returns the intent handler that pays guarantee claims.
func (k *Keeper) GuaranteeHandler() expected.IntentHandler { return guaranteeHandler{k} }

type guaranteeHandler struct{ k *Keeper }

// Open checks that the vault's owner orders the payment of an open claim.
func (h guaranteeHandler) Open(ctx sdk.Context, intent intentstypes.Intent) error {
	_, _, err := h.check(ctx, intent.Doc, intent.Doc.Quantity)
	return err
}

// Fill pays the claim. The claim's ID is the operation, so that a claim can
// have only one payment.
func (h guaranteeHandler) Fill(ctx sdk.Context, intent intentstypes.Intent, req expected.FillRequest) ([]pledgeway.EffectRef, error) {
	r, c, err := h.check(ctx, intent.Doc, req.Quantity)
	if err != nil {
		return nil, err
	}
	var receipt types.ConsumeReceipt
	err = atomic(ctx, func(ctx sdk.Context) (err error) {
		if err := h.k.closeClaim(ctx, c, types.ClaimState_CLAIM_STATE_PAID, ""); err != nil {
			return pledgeway.Terminal(err)
		}
		receipt, err = h.k.consume(ctx, expected.ConsumeRequest{
			Handler: expected.HandlerGuarantee, Reservation: r.Id, Operation: c.ClaimId, Vault: r.Vault,
			Beneficiary: r.Beneficiary, Denom: r.Denom, Amount: c.Amount,
			Principal: intent.Doc.Principal, Signer: req.Executor,
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	return []pledgeway.EffectRef{receipt.Effect}, nil
}

// Closed has nothing to undo: the claim stays open until someone closes it.
func (guaranteeHandler) Closed(sdk.Context, intentstypes.Intent) error { return nil }

// check returns the reservation and the open claim an intent pays. The terms
// of an intent, a reservation and a claim never change, so a mismatch is
// Terminal.
func (h guaranteeHandler) check(ctx sdk.Context, doc intentstypes.IntentDoc, quantity sdkmath.Int) (types.Reservation, types.Claim, error) {
	refuse := func(err error) (types.Reservation, types.Claim, error) {
		return types.Reservation{}, types.Claim{}, err
	}
	var p types.GuaranteePayload
	if err := pledgeway.DecodeCanonical(doc.Payload, &p); err != nil {
		return refuse(pledgeway.Terminal(err))
	}
	r, err := h.k.GetReservation(ctx, p.Reservation)
	if err != nil {
		return refuse(err)
	}
	vault, err := h.k.GetVault(ctx, r.Vault)
	if err != nil {
		return refuse(err)
	}
	switch {
	case r.Handler != expected.HandlerGuarantee:
		err = errorsmod.Wrapf(pledgeway.ErrNotAllowed, "reservation %s is not a guarantee", r.Id)
	case doc.Principal != vault.Owner:
		err = errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s does not own vault %s", doc.Principal, vault.Id)
	case p.Beneficiary != r.Beneficiary || doc.Denom != r.Denom:
		err = errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "the intent differs from the beneficiary or denom of reservation %s", r.Id)
	default:
		err = requireActive(r)
	}
	if err != nil {
		return refuse(pledgeway.Terminal(err))
	}
	c, err := h.k.getClaim(ctx, r.Id, p.ClaimId)
	switch {
	case err != nil:
		return refuse(err)
	case c.State != types.ClaimState_CLAIM_STATE_OPEN:
		err = errorsmod.Wrapf(pledgeway.ErrState, "claim %s is in state %s", c.ClaimId, c.State)
	case quantity.IsNil() || !quantity.Equal(c.Amount):
		err = errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "claim %s is for %s", c.ClaimId, c.Amount)
	}
	if err != nil {
		return refuse(pledgeway.Terminal(err))
	}
	return r, c, nil
}
