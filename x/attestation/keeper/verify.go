package keeper

import (
	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/attestation/types"
)

// Verify reads the record and whether it may be relied on now.
func (k *Keeper) Verify(ctx sdk.Context, id string) (types.Attestation, types.Verification, error) {
	return k.VerifyAt(ctx, id, ctx.BlockHeight())
}

// VerifyAt answers for the current height or a past one. A key report counts
// for every height, those before the report included, because the signature
// was not the issuer's when the record was accepted either. Everything else
// counts from the height at which it happened.
func (k *Keeper) VerifyAt(ctx sdk.Context, id string, height int64) (types.Attestation, types.Verification, error) {
	if height < 1 || height > ctx.BlockHeight() {
		return types.Attestation{}, types.Verification{}, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "height must be between 1 and the current height %d", ctx.BlockHeight())
	}
	a, err := k.GetAttestation(ctx, id)
	if err != nil {
		return types.Attestation{}, types.Verification{}, err
	}
	reason, err := k.invalidReason(ctx, a, height)
	if err != nil {
		return types.Attestation{}, types.Verification{}, err
	}
	return a, types.Verification{Valid: reason == "", Reason: reason}, nil
}

func (k *Keeper) invalidReason(ctx sdk.Context, a types.Attestation, height int64) (string, error) {
	if height < a.AcceptedHeight {
		return types.ReasonNotYetAccepted, nil
	}
	if a.RevokedHeight != 0 && height >= a.RevokedHeight {
		return types.ReasonRevoked, nil
	}
	if a.CorrectedBy != "" {
		next, err := k.GetAttestation(ctx, a.CorrectedBy)
		if err != nil {
			return "", err
		}
		if height >= next.AcceptedHeight {
			return types.ReasonCorrected, nil
		}
	}
	key, err := k.GetKey(ctx, a.Statement.Issuer, a.Statement.KeyId)
	if err != nil {
		return "", err
	}
	if key.Compromised(a.AcceptedHeight) {
		return types.ReasonKeyCompromised, nil
	}
	expired, err := k.expired(ctx, a, height)
	if err != nil || !expired {
		return "", err
	}
	return types.ReasonExpired, nil
}

func (k *Keeper) expired(ctx sdk.Context, a types.Attestation, height int64) (bool, error) {
	deadline := a.Statement.Expires
	if height == ctx.BlockHeight() && deadline.Reached(ctx) || deadline.Height > 0 && height >= deadline.Height {
		return true, nil
	}
	if deadline.UnixTime == 0 {
		return false, nil
	}
	// The first mark at or after the time is the first block that reached it.
	reached := false
	err := k.ExpiryMarks.Walk(ctx, new(collections.Range[int64]).StartInclusive(deadline.UnixTime), func(_, marked int64) (bool, error) {
		reached = marked <= height
		return true, nil
	})
	return reached, err
}

// markExpiries records this block when a statement's expiry time passed since
// the last mark. One mark serves every statement that expired in between.
func (k *Keeper) markExpiries(ctx sdk.Context) error {
	last, err := firstTime(ctx, k.ExpiryMarks, new(collections.Range[int64]).Descending())
	if err != nil {
		return err
	}
	now := ctx.BlockTime().Unix()
	if now <= last {
		return nil
	}
	due, err := firstTime(ctx, collections.Map[int64, collections.NoValue](k.Expiries),
		new(collections.Range[int64]).StartExclusive(last).EndInclusive(now))
	if err != nil || due == 0 {
		return err
	}
	return k.ExpiryMarks.Set(ctx, now, ctx.BlockHeight())
}

// firstTime returns the first key in the range, or zero.
func firstTime[V any](ctx sdk.Context, m collections.Map[int64, V], r *collections.Range[int64]) (first int64, err error) {
	err = m.Walk(ctx, r, func(unixTime int64, _ V) (bool, error) {
		first = unixTime
		return true, nil
	})
	return first, err
}
