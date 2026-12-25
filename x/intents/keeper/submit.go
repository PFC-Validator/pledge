package keeper

import (
	"bytes"
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// Submit accepts a signed instruction and returns its ID. Terms that were
// already accepted return existing, whoever sends them and whatever became
// of the intent since.
func (k *Keeper) Submit(ctx sdk.Context, msg *types.MsgSubmitIntent) (id string, existing bool, err error) {
	if _, err := pledgeway.Address("submitter", msg.Submitter); err != nil {
		return "", false, err
	}
	signingBytes, _, err := msg.Doc.SigningBytes()
	if err != nil {
		return "", false, err
	}
	return k.SubmitAuthorized(ctx, msg.Doc, func(sdk.Context, string) error { return authenticate(msg, signingBytes) })
}

// SubmitAuthorized is Submit for a module that has another proof than the
// principal's signature, such as a mandate. authorize is called once the
// terms and the nonce are found valid, and not for terms that were already
// accepted. The caller discards its own writes when an error is returned.
func (k *Keeper) SubmitAuthorized(ctx sdk.Context, doc types.IntentDoc, authorize func(ctx sdk.Context, id string) error) (id string, existing bool, err error) {
	_, id, err = doc.SigningBytes()
	if err != nil {
		return "", false, err
	}
	if has, err := k.Intents.Has(ctx, id); err != nil || has {
		return id, has, err
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return "", false, err
	}
	if err := doc.Validate(params); err != nil {
		return "", false, err
	}
	nonce := collections.Join(doc.Principal, doc.Nonce)
	switch used, err := k.Nonces.Get(ctx, nonce); {
	case err == nil:
		return "", false, errorsmod.Wrapf(pledgeway.ErrConflict, "nonce %s belongs to intent %s", doc.Nonce, used)
	case !errors.Is(err, collections.ErrNotFound):
		return "", false, err
	}
	if doc.ChainId != ctx.ChainID() {
		return "", false, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the intent is for chain %.80q", doc.ChainId)
	}
	if err := authorize(ctx, id); err != nil {
		return "", false, err
	}
	if doc.Deadline.Reached(ctx) {
		return "", false, errorsmod.Wrap(pledgeway.ErrExpired, "the intent")
	}
	t, err := k.GetType(ctx, doc.Type, doc.TypeVersion)
	if err != nil {
		return "", false, err
	}
	if !bytes.Equal(doc.SchemaHash, t.SchemaHash) {
		return "", false, errorsmod.Wrapf(pledgeway.ErrConflict, "the schema hash is not that of %s version %d", t.Name, t.Version)
	}
	if t.Deprecated {
		return "", false, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "%s version %d is deprecated", t.Name, t.Version)
	}
	h, err := k.handler(t.Handler)
	if err != nil {
		return "", false, err
	}
	intent := types.Intent{
		Id: id, Doc: doc, Remaining: doc.Quantity, State: types.IntentState_INTENT_STATE_OPEN, OpenedHeight: ctx.BlockHeight(),
	}
	err = atomically(ctx, func(ctx sdk.Context) error {
		if err := k.Intents.Set(ctx, id, intent); err != nil {
			return err
		}
		if err := k.Nonces.Set(ctx, nonce, id); err != nil {
			return err
		}
		if err := h.Open(busy(ctx, id), intent); err != nil {
			return err
		}
		emit(ctx, types.EventOpened, id,
			sdk.NewAttribute(types.AttributeType, doc.Type),
			sdk.NewAttribute(types.AttributeTypeVersion, versionString(doc.TypeVersion)),
			sdk.NewAttribute(types.AttributePrincipal, doc.Principal),
			sdk.NewAttribute(types.AttributeDenom, doc.Denom),
			sdk.NewAttribute(types.AttributeRemaining, intent.Remaining.String()),
		)
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return id, false, nil
}

// authenticate checks that the principal agreed to the terms: by their
// signature, or by sending the transaction themselves.
func authenticate(msg *types.MsgSubmitIntent, signingBytes []byte) error {
	if len(msg.PublicKey) == 0 && len(msg.Signature) == 0 {
		if msg.Submitter != msg.Doc.Principal {
			return errorsmod.Wrap(pledgeway.ErrUnauthorized, "the principal's signature is required")
		}
		return nil
	}
	if len(msg.PublicKey) != secp256k1.PubKeySize {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "the public key must have %d bytes", secp256k1.PubKeySize)
	}
	if owner := sdk.AccAddress((&secp256k1.PubKey{Key: msg.PublicKey}).Address()); owner.String() != msg.Doc.Principal {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "the public key belongs to %s", owner)
	}
	if !pledgeway.VerifySecp256k1(msg.PublicKey, signingBytes, msg.Signature) {
		return errorsmod.Wrap(pledgeway.ErrUnauthorized, "the signature does not match the intent")
	}
	return nil
}
