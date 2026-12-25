package keeper

import (
	"bytes"
	"errors"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/attestation/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// RegisterIssuer adds an issuer and its first key to the signer's namespace.
// The same registration again changes nothing.
func (k *Keeper) RegisterIssuer(ctx sdk.Context, signer sdk.AccAddress, issuer types.Issuer, key types.IssuerKey) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if err := issuer.Validate(params); err != nil {
		return err
	}
	if err := key.Validate(params); err != nil {
		return err
	}
	owner, err := k.policy.NamespaceOwner(ctx, pledgeway.Namespace(issuer.Id))
	if err != nil {
		return err
	}
	if !owner.Equals(signer) {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only the namespace owner can register %s", issuer.Id)
	}
	issuer.RegisteredHeight = ctx.BlockHeight()
	old, err := k.Issuers.Get(ctx, issuer.Id)
	if err == nil {
		return k.sameRegistration(ctx, old, issuer, key)
	}
	if !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if err := k.Issuers.Set(ctx, issuer.Id, issuer); err != nil {
		return err
	}
	if err := k.addKey(ctx, issuer.Id, key); err != nil {
		return err
	}
	ctx.EventManager().EmitEvent(event(types.EventIssuerChanged, issuer.Id,
		sdk.NewAttribute(types.AttributeChange, types.ChangeRegistered),
		sdk.NewAttribute(types.AttributeKeyID, key.KeyId)))
	return nil
}

func (k *Keeper) sameRegistration(ctx sdk.Context, old, issuer types.Issuer, key types.IssuerKey) error {
	issuer.RegisteredHeight = old.RegisteredHeight
	a, err := old.Marshal()
	if err != nil {
		return err
	}
	b, err := issuer.Marshal()
	if err != nil {
		return err
	}
	first, err := k.Keys.Get(ctx, collections.Join(issuer.Id, key.KeyId))
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if !bytes.Equal(a, b) || !sameKey(first, key) || first.ValidFromHeight != old.RegisteredHeight {
		return errorsmod.Wrapf(pledgeway.ErrConflict, "issuer %s", issuer.Id)
	}
	return nil
}

func sameKey(a, b types.IssuerKey) bool {
	return a.KeyId == b.KeyId && a.Type == b.Type && bytes.Equal(a.PublicKey, b.PublicKey)
}

// addKey stores a key that signs from this height on. An ID and a public key
// are each used once per issuer, for ever, so that an old signature has one
// meaning and a retired or reported key cannot return under a new name.
func (k *Keeper) addKey(ctx sdk.Context, issuer string, key types.IssuerKey) error {
	ref := collections.Join(issuer, key.KeyId)
	if used, err := k.Keys.Has(ctx, ref); err != nil {
		return err
	} else if used {
		return errorsmod.Wrapf(pledgeway.ErrConflict, "key ID %s of %s", key.KeyId, issuer)
	}
	material := collections.Join(issuer, key.PublicKey)
	if id, err := k.PublicKeys.Get(ctx, material); err == nil {
		return errorsmod.Wrapf(pledgeway.ErrConflict, "the public key is already key %s of %s", id, issuer)
	} else if !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if err := k.PublicKeys.Set(ctx, material, key.KeyId); err != nil {
		return err
	}
	return k.Keys.Set(ctx, ref, types.IssuerKey{
		Issuer: issuer, KeyId: key.KeyId, Type: key.Type, PublicKey: key.PublicKey, ValidFromHeight: ctx.BlockHeight(),
	})
}

// governed returns the issuer when the signer may rotate its keys and revoke.
func (k *Keeper) governed(ctx sdk.Context, signer sdk.AccAddress, id string) (types.Issuer, error) {
	issuer, err := k.GetIssuer(ctx, id)
	if err != nil {
		return issuer, err
	}
	if !issuer.Governs(signer.String()) {
		return issuer, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only the admin or recovery account of %s can do this", id)
	}
	return issuer, nil
}

// RotateKey adds a key that signs from this height on and, when retire names
// one, stops another. The same rotation again changes nothing.
func (k *Keeper) RotateKey(ctx sdk.Context, signer sdk.AccAddress, issuer string, key types.IssuerKey, retire string) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if _, err := k.governed(ctx, signer, issuer); err != nil {
		return err
	}
	if err := key.Validate(params); err != nil {
		return err
	}
	if retire == key.KeyId {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a rotation cannot retire the key it adds")
	}
	var retired types.IssuerKey
	if retire != "" {
		if retired, err = k.GetKey(ctx, issuer, retire); err != nil {
			return err
		}
	}
	added, err := k.Keys.Get(ctx, collections.Join(issuer, key.KeyId))
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if err == nil && sameKey(added, key) && added.CanSign(ctx.BlockHeight()) &&
		(retire == "" || retired.RetiredHeight == added.ValidFromHeight) {
		return nil
	}
	if retired.RetiredHeight != 0 {
		return errorsmod.Wrapf(pledgeway.ErrState, "key %s of %s was retired at height %d", retire, issuer, retired.RetiredHeight)
	}
	if err := k.addKey(ctx, issuer, key); err != nil {
		return err
	}
	if retire != "" {
		retired.RetiredHeight = ctx.BlockHeight()
		if err := k.Keys.Set(ctx, collections.Join(issuer, retire), retired); err != nil {
			return err
		}
	}
	ctx.EventManager().EmitEvent(event(types.EventIssuerChanged, issuer,
		sdk.NewAttribute(types.AttributeChange, types.ChangeKeyRotated),
		sdk.NewAttribute(types.AttributeKeyID, key.KeyId),
		sdk.NewAttribute(types.AttributeRetiredKeyID, retire)))
	return nil
}

// ReportKey stops a key and invalidates what it signed from the given
// acceptance height on. The height can only move earlier: a later one would
// make records reliable again that consumers were told to distrust.
func (k *Keeper) ReportKey(ctx sdk.Context, signer sdk.AccAddress, issuer, keyID string, height int64) error {
	if _, err := k.governed(ctx, signer, issuer); err != nil {
		return err
	}
	key, err := k.GetKey(ctx, issuer, keyID)
	if err != nil {
		return err
	}
	if height < 1 || height > ctx.BlockHeight() {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "compromised_height must be between 1 and the current height %d", ctx.BlockHeight())
	}
	if key.CompromisedHeight == height {
		return nil
	}
	if key.CompromisedHeight != 0 && height > key.CompromisedHeight {
		return errorsmod.Wrapf(pledgeway.ErrState, "key %s of %s is compromised from height %d, which can only move earlier", keyID, issuer, key.CompromisedHeight)
	}
	told, err := k.toldFrom(ctx, key)
	if err != nil {
		return err
	}
	key.CompromisedHeight = height
	if err := k.Keys.Set(ctx, collections.Join(issuer, keyID), key); err != nil {
		return err
	}
	ctx.EventManager().EmitEvent(event(types.EventIssuerChanged, issuer,
		sdk.NewAttribute(types.AttributeChange, types.ChangeKeyReported),
		sdk.NewAttribute(types.AttributeKeyID, keyID),
		sdk.NewAttribute(types.AttributeCompromisedHeight, strconv.FormatInt(height, 10))))
	_, err = k.sweep(ctx, key, told, types.SweepTxRecords, types.SweepTxGas)
	return err
}
