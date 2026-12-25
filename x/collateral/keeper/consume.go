package keeper

import (
	"errors"
	"slices"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

// Consume pays a reservation's beneficiary. Guarantees are paid only through
// GuaranteeHandler, which needs an open claim.
func (k *Keeper) Consume(ctx sdk.Context, req expected.ConsumeRequest) (types.ConsumeReceipt, error) {
	if req.Handler == expected.HandlerGuarantee {
		return types.ConsumeReceipt{}, pledgeway.Terminal(errorsmod.Wrap(pledgeway.ErrNotAllowed, "a guarantee is paid only against a claim"))
	}
	var receipt types.ConsumeReceipt
	err := atomic(ctx, func(ctx sdk.Context) (err error) {
		receipt, err = k.consume(ctx, req)
		return err
	})
	if err != nil {
		return types.ConsumeReceipt{}, err
	}
	return receipt, nil
}

// consume does the work of Consume. The caller discards its writes when it
// fails.
func (k *Keeper) consume(ctx sdk.Context, req expected.ConsumeRequest) (types.ConsumeReceipt, error) {
	fail := func(err error) (types.ConsumeReceipt, error) { return types.ConsumeReceipt{}, err }
	if err := pledgeway.ValidateID(req.Operation, types.MaxOperationLength); err != nil {
		return fail(pledgeway.Terminal(err))
	}
	r, err := k.GetReservation(ctx, req.Reservation)
	if err != nil {
		return fail(err)
	}
	mismatch := matchTerms(r, req)
	key := collections.Join(req.Reservation, req.Operation)
	old, err := k.Receipts.Get(ctx, key)
	if err == nil {
		// The signer may differ: another executor can retry a command.
		if mismatch != nil || req.Amount.IsNil() || !old.Amount.Equal(req.Amount) || old.Principal != req.Principal {
			return fail(pledgeway.Terminal(errorsmod.Wrapf(pledgeway.ErrConflict, "operation %s of reservation %s", req.Operation, r.Id)))
		}
		return old, nil
	}
	if !errors.Is(err, collections.ErrNotFound) {
		return fail(err)
	}

	// Neither a vault's nor a reservation's terms ever change, and what
	// remains only falls. None of these refusals can heal.
	vault, err := k.GetVault(ctx, r.Vault)
	if err != nil {
		return fail(err)
	}
	recipient, err := k.checkConsume(ctx, vault, r, req, mismatch)
	if err != nil {
		return fail(pledgeway.Terminal(err))
	}

	decision, err := k.policy.Authorize(ctx, policytypes.Action{
		Scope: vault.Id, Action: expected.ActionConsume, Principal: req.Principal, Signer: req.Signer,
		Denom: req.Denom, Amount: req.Amount, Recipient: req.Beneficiary,
		Operation: types.ModuleName + "/" + types.PaymentID(r.Id, req.Operation),
	})
	if err != nil {
		return fail(err)
	}
	if err := requireGrant(vault, req.Principal, decision); err != nil {
		return fail(err)
	}
	if err := k.chargeRisk(ctx, vault.Id, expected.ActionConsume, types.ModuleName+"/"+types.PaymentID(r.Id, req.Operation), sdk.NewCoin(r.Denom, req.Amount), req.Beneficiary); err != nil {
		return fail(err)
	}

	// Everything is written before the send, because a denom's send hook can
	// call back into this module.
	if _, err := k.adjust(ctx, vault.Id, r.Denom, req.Amount.Neg(), req.Amount.Neg()); err != nil {
		return fail(err)
	}
	r.Remaining = r.Remaining.Sub(req.Amount)
	if r.Remaining.IsZero() {
		r.State, r.ClosedHeight = types.ReservationState_RESERVATION_STATE_CONSUMED, ctx.BlockHeight()
	}
	if err := k.Reservations.Set(ctx, r.Id, r); err != nil {
		return fail(err)
	}
	receipt := types.ConsumeReceipt{
		Reservation: r.Id, Operation: req.Operation, Recipient: r.Beneficiary, Amount: req.Amount, Denom: r.Denom,
		Effect:    pledgeway.NewEffect(ctx, types.ModuleName, types.EffectPayment, types.PaymentID(r.Id, req.Operation)),
		Principal: req.Principal,
	}
	if err := k.Receipts.Set(ctx, key, receipt); err != nil {
		return fail(err)
	}
	if err := k.custody.pay(ctx, vault, recipient, sdk.NewCoin(r.Denom, req.Amount)); err != nil {
		return fail(err)
	}
	emit(ctx, types.EventReservationConsumed, r.Id,
		sdk.NewAttribute(types.AttributeOperationID, req.Operation),
		sdk.NewAttribute(types.AttributeVault, vault.Id),
		sdk.NewAttribute(types.AttributePrincipal, req.Principal),
		sdk.NewAttribute(types.AttributeRecipient, r.Beneficiary),
		sdk.NewAttribute(types.AttributeDenom, r.Denom),
		sdk.NewAttribute(types.AttributeAmount, req.Amount.String()),
		sdk.NewAttribute(types.AttributeRemaining, r.Remaining.String()))
	return receipt, nil
}

// matchTerms compares a request with the terms of its reservation.
func matchTerms(r types.Reservation, req expected.ConsumeRequest) error {
	switch {
	case req.Handler != r.Handler:
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "reservation %s is for handler %s, not %.80q", r.Id, r.Handler, req.Handler)
	case req.Vault != r.Vault:
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "reservation %s is on vault %s", r.Id, r.Vault)
	case req.Denom != r.Denom:
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "reservation %s is in %s", r.Id, r.Denom)
	case req.Beneficiary != r.Beneficiary:
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "reservation %s is for beneficiary %s", r.Id, r.Beneficiary)
	}
	return nil
}

// checkConsume makes the checks that come before policy.
func (k *Keeper) checkConsume(ctx sdk.Context, vault types.Vault, r types.Reservation, req expected.ConsumeRequest, mismatch error) (sdk.AccAddress, error) {
	if mismatch != nil {
		return nil, mismatch
	}
	if !slices.Contains(vault.Handlers, r.Handler) {
		return nil, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "vault %s does not permit handler %s", vault.Id, r.Handler)
	}
	recipient, err := pledgeway.Address("beneficiary", req.Beneficiary)
	if err != nil {
		return nil, err
	}
	if _, err := pledgeway.Address("principal", req.Principal); err != nil {
		return nil, err
	}
	if _, err := pledgeway.Address("signer", req.Signer); err != nil {
		return nil, err
	}
	if err := types.ValidateAmount(req.Amount); err != nil {
		return nil, err
	}
	if r.IsActive() && !r.AllowPartial && !req.Amount.Equal(r.Remaining) {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "reservation %s must be paid in full: %s, not %s", r.Id, r.Remaining, req.Amount)
	}
	// A claim opened in time keeps a guarantee payable after its deadline.
	if r.Handler != expected.HandlerGuarantee && r.Expires.Reached(ctx) {
		return nil, errorsmod.Wrapf(pledgeway.ErrExpired, "reservation %s", r.Id)
	}
	if err := requireActive(r); err != nil {
		return nil, err
	}
	if req.Amount.GT(r.Remaining) {
		return nil, errorsmod.Wrapf(pledgeway.ErrInsufficient, "reservation %s has %s left, not %s", r.Id, r.Remaining, req.Amount)
	}
	return recipient, nil
}
