package keeper

import (
	"encoding/hex"
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/payments/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

// Settle pays the charge an intent authorizes, in one step. When the charge
// was paid before by the same payer, it returns that receipt, whichever
// authorization it is asked with now and whether or not that has expired.
func (k *Keeper) Settle(ctx sdk.Context, msg *types.MsgSettlePayment) (payment types.Payment, existing bool, err error) {
	if _, err := pledgeway.Address("submitter", msg.Submitter); err != nil {
		return payment, false, err
	}
	s, err := types.Terms(msg.Doc, types.Ceilings())
	if err != nil {
		return payment, false, err
	}
	payment, err = k.GetPayment(ctx, s.Charge.Payee, s.Charge.Id)
	if err == nil {
		if payment.Payer != msg.Doc.Principal || !payment.Charge.SameTerms(s.Charge) {
			return types.Payment{}, false, errorsmod.Wrapf(pledgeway.ErrConflict, "charge %s was paid on other terms", s.Charge.Ref())
		}
		return payment, true, nil
	}
	if !errors.Is(err, pledgeway.ErrNotFound) {
		return payment, false, err
	}
	err = atomically(ctx, func(ctx sdk.Context) error {
		id, _, err := k.intents.Submit(ctx, &intents.MsgSubmitIntent{
			Submitter: msg.Submitter, Doc: msg.Doc, PublicKey: msg.PublicKey, Signature: msg.Signature,
		})
		if err != nil {
			return err
		}
		if _, _, err := k.intents.Fill(ctx, msg.Submitter, intents.FillCommand{IntentId: id, FillId: types.FillID, Quantity: s.Charge.Amount}); err != nil {
			return err
		}
		payment, err = k.GetPayment(ctx, s.Charge.Payee, s.Charge.Id)
		if err != nil && !errors.Is(err, pledgeway.ErrNotFound) {
			return err
		}
		// The type an intent names decides its handler, which may be another.
		if err != nil || payment.Authorization != id {
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "intent type %s does not settle charges", msg.Doc.Type)
		}
		return nil
	})
	if err != nil {
		return types.Payment{}, false, err
	}
	return payment, false, nil
}

// settleHandler pays the payee of the charge an intent authorizes.
type settleHandler struct{ k *Keeper }

var _ expected.IntentHandler = settleHandler{}

// SettleHandler returns the handler of intents that pay a charge.
func (k *Keeper) SettleHandler() expected.IntentHandler { return settleHandler{k} }

// check reads everything a settlement rests on as it is now, except what
// x/policy and x/collateral check when they pay. A refusal that no later
// change can lift is Terminal.
func (h settleHandler) check(ctx sdk.Context, doc intents.IntentDoc) (types.SettlePayload, error) {
	s, err := types.Terms(doc, types.Ceilings())
	if err != nil {
		return s, pledgeway.Terminal(err)
	}
	c := s.Charge
	if has, err := h.k.Payments.Has(ctx, collections.Join(c.Payee, c.Id)); err != nil {
		return s, err
	} else if has {
		return s, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrConflict, "charge %s is paid", c.Ref()))
	}
	if c.Expires.Reached(ctx) {
		return s, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrExpired, "charge %s", c.Ref()))
	}
	if c.RefundOf != "" {
		if _, err := h.k.checkRefund(ctx, doc.Principal, c); err != nil {
			return s, err
		}
	}
	if err := h.k.checkOffer(ctx, s); err != nil {
		return s, err
	}
	r, err := h.k.collateral.GetReservation(ctx, s.Reservation)
	if err != nil {
		return s, err
	}
	if r.Handler != expected.HandlerSettle || r.Vault != s.Vault || r.Denom != c.Denom || r.Beneficiary != c.Payee {
		return s, pledgeway.Terminal(errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "reservation %s does not pay %s in %s", r.Id, c.Payee, c.Denom))
	}
	if r.State != collateral.ReservationState_RESERVATION_STATE_ACTIVE || r.Remaining.LT(c.Amount) || !r.AllowPartial && !r.Remaining.Equal(c.Amount) {
		return s, pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrInsufficient, "reservation %s cannot pay %s%s", r.Id, c.Amount, c.Denom))
	}
	return s, nil
}

// checkOffer requires the payee's signature once it registered a key. It keeps
// anyone from paying a made-up charge under an ID the service has given out,
// which would leave the real one unpayable. Keys can change, so the refusal is
// not Terminal.
func (k *Keeper) checkOffer(ctx sdk.Context, s types.SettlePayload) error {
	key, err := k.OfferKeys.Get(ctx, s.Charge.Payee)
	if errors.Is(err, collections.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	signingBytes, err := s.Charge.SigningBytes()
	if err != nil {
		return err
	}
	if !pledgeway.VerifySecp256k1(key.PublicKey, signingBytes, s.OfferSignature) {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s did not sign charge %s", s.Charge.Payee, s.Charge.Id)
	}
	return nil
}

// checkRefund returns the refunded amount of the original charge after c.
func (k *Keeper) checkRefund(ctx sdk.Context, payer string, c types.Charge) (sdkmath.Int, error) {
	original, err := k.GetPayment(ctx, payer, c.RefundOf)
	if err != nil {
		return sdkmath.Int{}, err
	}
	refunded, err := k.refunded(ctx, payer, c.RefundOf)
	if err != nil {
		return sdkmath.Int{}, err
	}
	if err := original.CheckRefund(payer, c, refunded); err != nil {
		return sdkmath.Int{}, pledgeway.Terminal(err)
	}
	return refunded.Add(c.Amount), nil
}

// Open accepts an intent only when it could settle now, and keeps its
// reservation from being released.
func (h settleHandler) Open(ctx sdk.Context, intent intents.Intent) error {
	s, err := h.check(ctx, intent.Doc)
	if err != nil {
		return err
	}
	params, err := h.k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if err := s.Charge.Validate(params); err != nil {
		return err
	}
	if err := h.k.requirePayer(ctx, intent.Doc.Principal, s); err != nil {
		return err
	}
	o := types.OpenAuthorization{Authorization: intent.Id, Payee: s.Charge.Payee, ChargeId: s.Charge.Id, Reservation: s.Reservation}
	if err := h.k.setOpen(ctx, o); err != nil {
		return err
	}
	emit(ctx, types.EventAuthorized, s.Charge.Ref(),
		attribute(types.AttributeOperationID, intent.Id), attribute(types.AttributePayer, intent.Doc.Principal))
	return nil
}

// requirePayer refuses someone who could never pay from the vault, because an
// open intent holds up the release of the vault's reservation.
func (k *Keeper) requirePayer(ctx sdk.Context, payer string, s types.SettlePayload) error {
	vault, err := k.collateral.GetVault(ctx, s.Vault)
	if err != nil || vault.Owner == payer {
		return err
	}
	decision, err := k.policy.Evaluate(ctx, policytypes.Action{
		Scope: vault.Id, Action: expected.ActionConsume, Principal: payer, Signer: payer,
		Denom: s.Charge.Denom, Amount: s.Charge.Amount, Recipient: s.Charge.Payee,
	})
	if err != nil {
		return err
	}
	if !decision.Granted {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s may not pay from vault %s", payer, vault.Id)
	}
	return nil
}

func (k *Keeper) setOpen(ctx sdk.Context, o types.OpenAuthorization) error {
	if err := k.Open.Set(ctx, o.Authorization, o); err != nil {
		return err
	}
	if err := k.OpenByCharge.Set(ctx, collections.Join3(o.Payee, o.ChargeId, o.Authorization)); err != nil {
		return err
	}
	return k.OpenByReservation.Set(ctx, collections.Join(o.Reservation, o.Authorization))
}

// Fill pays the charge. Any number of intents can name it: only the first
// finds it unpaid.
func (h settleHandler) Fill(ctx sdk.Context, intent intents.Intent, req expected.FillRequest) (effects []pledgeway.EffectRef, err error) {
	err = atomically(ctx, func(ctx sdk.Context) error {
		effects, err = h.fill(ctx, intent, req)
		return err
	})
	if err != nil {
		return nil, err
	}
	return effects, nil
}

func (h settleHandler) fill(ctx sdk.Context, intent intents.Intent, req expected.FillRequest) ([]pledgeway.EffectRef, error) {
	s, err := h.check(ctx, intent.Doc)
	if err != nil {
		return nil, err
	}
	c, payer := s.Charge, intent.Doc.Principal
	if req.Quantity.IsNil() || !req.Quantity.Equal(c.Amount) {
		return nil, pledgeway.Terminal(errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "charge %s is paid with exactly %s", c.Id, c.Amount))
	}
	// The charge is marked as paid before the funds move, because a denom's
	// send hook can call back and must not find it unpaid.
	key := collections.Join(c.Payee, c.Id)
	payment := types.Payment{Charge: c, Payer: payer, Authorization: intent.Id, SettledBy: req.Executor, SettledUnixTime: ctx.BlockTime().Unix()}
	if err := h.k.Payments.Set(ctx, key, payment); err != nil {
		return nil, err
	}
	if err := h.k.Authorizations.Set(ctx, intent.Id, key); err != nil {
		return nil, err
	}
	if c.RefundOf != "" {
		refunded, err := h.k.checkRefund(ctx, payer, c)
		if err != nil {
			return nil, err
		}
		if err := h.k.Refunded.Set(ctx, collections.Join(payer, c.RefundOf), refunded); err != nil {
			return nil, err
		}
	}
	receipt, err := h.k.collateral.Consume(ctx, expected.ConsumeRequest{
		Handler: expected.HandlerSettle, Reservation: s.Reservation, Operation: intent.Id, Vault: s.Vault,
		Beneficiary: c.Payee, Denom: c.Denom, Amount: c.Amount, Principal: payer, Signer: req.Executor,
	})
	if err != nil {
		return nil, err
	}
	if receipt.Recipient != c.Payee || receipt.Denom != c.Denom || !receipt.Amount.Equal(c.Amount) {
		return nil, errorsmod.Wrapf(sdkerrors.ErrLogic, "reservation %s paid something other than the charge", s.Reservation)
	}
	payment.Effect = receipt.Effect
	if err := h.k.Payments.Set(ctx, key, payment); err != nil {
		return nil, err
	}
	emit(ctx, types.EventSettled, c.Ref(),
		attribute(types.AttributeOperationID, intent.Id),
		attribute(types.AttributePayer, payer),
		attribute(types.AttributePayee, c.Payee),
		attribute(types.AttributeCharge, c.Id),
		attribute(types.AttributeDenom, c.Denom),
		attribute(types.AttributeAmount, c.Amount.String()),
		attribute(types.AttributeResource, hexString(c.ResourceHash)),
		attribute(types.AttributeRefundOf, c.RefundOf),
		attribute(types.AttributeEffect, receipt.Effect.Id))
	return []pledgeway.EffectRef{receipt.Effect, pledgeway.NewEffect(ctx, types.ModuleName, "payment", c.Ref())}, nil
}

// Closed lets go of the reservation.
func (h settleHandler) Closed(ctx sdk.Context, intent intents.Intent) error {
	o, err := h.k.Open.Get(ctx, intent.Id)
	if err != nil {
		return err
	}
	if err := h.k.Open.Remove(ctx, intent.Id); err != nil {
		return err
	}
	if err := h.k.OpenByCharge.Remove(ctx, collections.Join3(o.Payee, o.ChargeId, intent.Id)); err != nil {
		return err
	}
	return h.k.OpenByReservation.Remove(ctx, collections.Join(o.Reservation, intent.Id))
}

// atomically keeps the writes and events of do only when it succeeds, so a
// caller that carries on after an error commits nothing of it.
func atomically(ctx sdk.Context, do func(sdk.Context) error) error {
	cached, write := ctx.CacheContext()
	if err := do(cached); err != nil {
		return err
	}
	write()
	return nil
}

func hexString(b []byte) string { return hex.EncodeToString(b) }

func attribute(key, value string) sdk.Attribute { return sdk.NewAttribute(key, value) }

func emit(ctx sdk.Context, event, object string, attributes ...sdk.Attribute) {
	ctx.EventManager().EmitEvent(sdk.NewEvent(event, append([]sdk.Attribute{
		attribute(types.AttributeModuleVersion, types.ModuleVersion),
		attribute(types.AttributeObjectID, object),
	}, attributes...)...))
}
