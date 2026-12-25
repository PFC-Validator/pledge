package keeper

import (
	"errors"
	"slices"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/collateral/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

// Reserve sets available funds aside for one beneficiary and purpose. The
// same request again changes nothing.
func (k *Keeper) Reserve(ctx sdk.Context, msg *types.MsgReserve) error {
	if _, err := pledgeway.Address("signer", msg.Signer); err != nil {
		return err
	}
	vault, err := k.GetVault(ctx, msg.Vault)
	if err != nil {
		return err
	}
	r := types.Reservation{
		Id: msg.Id, Vault: vault.Id, Denom: msg.Amount.Denom, Amount: msg.Amount.Amount, Beneficiary: msg.Beneficiary,
		Purpose: msg.Purpose, Handler: msg.Handler, Expires: msg.Expires, AllowPartial: msg.AllowPartial,
	}
	if err := k.validate(ctx, vault, r); err != nil {
		return err
	}
	if exists, err := k.sameReservation(ctx, r); exists || err != nil {
		return err
	}
	if err := k.authorizeReserve(ctx, vault, msg.Signer, r); err != nil {
		return err
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		if err := k.requireAvailable(ctx, vault, msg.Amount); err != nil {
			return err
		}
		if _, err := k.adjust(ctx, vault.Id, r.Denom, sdkmath.ZeroInt(), r.Amount); err != nil {
			return err
		}
		return k.open(ctx, r)
	})
}

// authorizeReserve asks x/policy whether a reservation may be made. Any hold
// or denial refuses it, with two exceptions:
//
//   - The vault's owner needs no grant.
//   - The beneficiary may still be cooling down. Reserving only prepares a
//     payment, so an instruction can be backed and queued during the cooldown.
//     x/policy judges the payment again when it is made and holds it then.
//
// No budget is charged, because nothing leaves the vault.
func (k *Keeper) authorizeReserve(ctx sdk.Context, vault types.Vault, signer string, r types.Reservation) error {
	decision, err := k.policy.Evaluate(ctx, policytypes.Action{
		Scope: vault.Id, Action: expected.ActionReserve, Principal: signer, Signer: signer,
		Denom: r.Denom, Amount: r.Amount, Recipient: r.Beneficiary,
		Operation: expected.ActionReserve + "/" + r.Id,
	})
	if err != nil {
		return err
	}
	stands := func(reason string) bool {
		return reason != policytypes.ReasonBeneficiaryCooldown &&
			(reason != policytypes.ReasonMissingGrant || signer != vault.Owner)
	}
	if len(decision.Reasons) == 0 || slices.ContainsFunc(decision.Reasons, stands) {
		if err := decision.Err(); err != nil {
			return err
		}
	}
	return requireGrant(vault, signer, decision)
}

// validate checks a new reservation's terms and that its handler is enabled.
func (k *Keeper) validate(ctx sdk.Context, vault types.Vault, r types.Reservation) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if err := r.Validate(params, vault); err != nil {
		return err
	}
	if _, ok := k.guards[r.Handler]; !ok {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "handler %s is not enabled", r.Handler)
	}
	return nil
}

// sameReservation reports whether the ID already stands for the same terms,
// and fails when it stands for others.
func (k *Keeper) sameReservation(ctx sdk.Context, r types.Reservation) (bool, error) {
	old, err := k.GetReservation(ctx, r.Id)
	switch {
	case errors.Is(err, pledgeway.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	case !old.SameTerms(r):
		return false, errorsmod.Wrapf(pledgeway.ErrConflict, "reservation %s", r.Id)
	}
	return true, nil
}

// open stores a new reservation whose funds are already set aside.
func (k *Keeper) open(ctx sdk.Context, r types.Reservation) error {
	if r.Expires.Reached(ctx) {
		return errorsmod.Wrapf(pledgeway.ErrExpired, "reservation %s", r.Id)
	}
	r.State, r.Remaining, r.CreatedHeight = types.ReservationState_RESERVATION_STATE_ACTIVE, r.Amount, ctx.BlockHeight()
	if err := k.Reservations.Set(ctx, r.Id, r); err != nil {
		return err
	}
	if err := k.VaultReservations.Set(ctx, collections.Join(r.Vault, r.Id)); err != nil {
		return err
	}
	emit(ctx, types.EventFundsReserved, r.Id,
		sdk.NewAttribute(types.AttributeVault, r.Vault),
		sdk.NewAttribute(types.AttributeBeneficiary, r.Beneficiary),
		sdk.NewAttribute(types.AttributeHandler, r.Handler),
		sdk.NewAttribute(types.AttributePurpose, r.Purpose),
		sdk.NewAttribute(types.AttributeDenom, r.Denom),
		sdk.NewAttribute(types.AttributeAmount, r.Amount.String()))
	return nil
}

// Release returns the remainder of a reservation to its vault for the owner.
func (k *Keeper) Release(ctx sdk.Context, msg *types.MsgRelease) (sdkmath.Int, error) {
	r, _, err := k.ownedReservation(ctx, msg.Owner, msg.Reservation)
	if err != nil {
		return sdkmath.Int{}, err
	}
	return k.close(ctx, r, types.ReservationState_RESERVATION_STATE_RELEASED)
}

// Expire does the same for anyone once the deadline has come.
func (k *Keeper) Expire(ctx sdk.Context, msg *types.MsgExpire) (sdkmath.Int, error) {
	r, err := k.GetReservation(ctx, msg.Reservation)
	if err != nil {
		return sdkmath.Int{}, err
	}
	if !r.Expires.Reached(ctx) {
		return sdkmath.Int{}, errorsmod.Wrapf(pledgeway.ErrState, "reservation %s has not expired", r.Id)
	}
	return k.close(ctx, r, types.ReservationState_RESERVATION_STATE_EXPIRED)
}

// ownedReservation returns a reservation and its vault when owner owns both.
func (k *Keeper) ownedReservation(ctx sdk.Context, owner, id string) (types.Reservation, types.Vault, error) {
	r, err := k.GetReservation(ctx, id)
	if err != nil {
		return r, types.Vault{}, err
	}
	vault, err := k.GetVault(ctx, r.Vault)
	if err != nil {
		return r, vault, err
	}
	if vault.Owner != owner {
		return r, vault, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own vault %s", owner, vault.Id)
	}
	return r, vault, nil
}

func requireActive(r types.Reservation) error {
	if !r.IsActive() {
		return errorsmod.Wrapf(pledgeway.ErrState, "reservation %s is in state %s", r.Id, r.State)
	}
	return nil
}

// consent asks the handler's guard whether a reservation may be given up.
func (k *Keeper) consent(ctx sdk.Context, r types.Reservation) error {
	guard, ok := k.guards[r.Handler]
	if !ok {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "handler %s is not enabled", r.Handler)
	}
	return guard.CanRelease(ctx, r)
}

// close ends an active reservation and frees what remains of it.
func (k *Keeper) close(ctx sdk.Context, r types.Reservation, state types.ReservationState) (sdkmath.Int, error) {
	freed := r.Remaining
	err := atomic(ctx, func(ctx sdk.Context) error {
		if err := requireActive(r); err != nil {
			return err
		}
		if err := k.consent(ctx, r); err != nil {
			return err
		}
		if _, err := k.adjust(ctx, r.Vault, r.Denom, sdkmath.ZeroInt(), freed.Neg()); err != nil {
			return err
		}
		r.State, r.Remaining, r.ClosedHeight = state, sdkmath.ZeroInt(), ctx.BlockHeight()
		if err := k.Reservations.Set(ctx, r.Id, r); err != nil {
			return err
		}
		emit(ctx, types.EventReservationReleased, r.Id,
			sdk.NewAttribute(types.AttributeVault, r.Vault),
			sdk.NewAttribute(types.AttributeState, state.String()),
			sdk.NewAttribute(types.AttributeDenom, r.Denom),
			sdk.NewAttribute(types.AttributeAmount, freed.String()))
		return nil
	})
	if err != nil {
		return sdkmath.Int{}, err
	}
	return freed, nil
}

// ReplaceReservation closes one reservation and opens another over the same
// funds in one step. Open claims move to the new one, which must cover them.
// The same request again changes nothing.
func (k *Keeper) ReplaceReservation(ctx sdk.Context, msg *types.MsgReplaceReservation) error {
	old, vault, err := k.ownedReservation(ctx, msg.Owner, msg.Reservation)
	if err != nil {
		return err
	}
	next := types.Reservation{
		Id: msg.NewId, Vault: old.Vault, Denom: old.Denom, Amount: msg.Amount, Beneficiary: msg.Beneficiary,
		Purpose: msg.Purpose, Handler: old.Handler, Expires: msg.Expires, AllowPartial: old.AllowPartial,
	}
	if err := k.validate(ctx, vault, next); err != nil {
		return err
	}
	exists, err := k.sameReservation(ctx, next)
	if err != nil || exists && old.ReplacedBy == next.Id {
		return err
	}
	if exists {
		return errorsmod.Wrapf(pledgeway.ErrConflict, "reservation %s", next.Id)
	}
	if err := k.authorizeReserve(ctx, vault, msg.Owner, next); err != nil {
		return err
	}
	return atomic(ctx, func(ctx sdk.Context) error {
		if err := requireActive(old); err != nil {
			return err
		}
		// Guarantees are guarded by the claims, which stay covered here.
		if old.Handler != expected.HandlerGuarantee {
			if err := k.consent(ctx, old); err != nil {
				return err
			}
		}
		if err := k.moveClaims(ctx, old, next); err != nil {
			return err
		}
		change := next.Amount.Sub(old.Remaining)
		if change.IsPositive() {
			if err := k.requireAvailable(ctx, vault, sdk.NewCoin(old.Denom, change)); err != nil {
				return err
			}
		}
		if _, err := k.adjust(ctx, vault.Id, old.Denom, sdkmath.ZeroInt(), change); err != nil {
			return err
		}
		old.State, old.Remaining = types.ReservationState_RESERVATION_STATE_REPLACED, sdkmath.ZeroInt()
		old.ClosedHeight, old.ReplacedBy = ctx.BlockHeight(), next.Id
		if err := k.Reservations.Set(ctx, old.Id, old); err != nil {
			return err
		}
		emit(ctx, types.EventReservationReplaced, old.Id, sdk.NewAttribute(types.AttributeReplacedBy, next.Id))
		return k.open(ctx, next)
	})
}
