package keeper

import (
	"strings"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/agents/types"
	intentstypes "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// Submit opens an intent of the principal on the delegate's authority and
// sets its quantity aside from the mandate. Terms that were accepted under
// this mandate before return existing and use nothing more.
func (k *Keeper) Submit(ctx sdk.Context, msg *types.MsgSubmitDelegated) (id string, existing bool, err error) {
	if _, err := pledgeway.Address("submitter", msg.Submitter); err != nil {
		return "", false, err
	}
	m, err := k.GetMandate(ctx, msg.MandateId)
	if err != nil {
		return "", false, err
	}
	err = atomically(ctx, func(ctx sdk.Context) error {
		id, existing, err = k.intents.SubmitAuthorized(ctx, msg.Doc, func(ctx sdk.Context, id string) error {
			return k.accept(ctx, m, msg, id)
		})
		if err != nil {
			return err
		}
		d, found, err := k.delegation(ctx, id)
		switch {
		case err != nil:
			return err
		case !found || d.MandateId != m.Id:
			return errorsmod.Wrapf(pledgeway.ErrConflict, "intent %s was not accepted under this mandate", id)
		case d.Handler == "":
			// Its fills would go unchecked.
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the handler of %s does not check mandates", msg.Doc.Type)
		}
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return id, existing, nil
}

// accept stands in for the check of the principal's signature.
func (k *Keeper) accept(ctx sdk.Context, m types.Mandate, msg *types.MsgSubmitDelegated, id string) error {
	if err := authenticate(m, msg); err != nil {
		return err
	}
	if err := m.Standing(ctx); err != nil {
		return err
	}
	doc := msg.Doc
	if doc.Principal != m.Terms.Principal {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "mandate %s lends the authority of %s", m.Id, m.Terms.Principal)
	}
	if prefix := types.NoncePrefix(m.Id); !strings.HasPrefix(doc.Nonce, prefix) {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "a nonce under this mandate starts with %s", prefix)
	}
	if err := m.CheckAmount(doc.Denom, doc.Quantity); err != nil {
		return err
	}
	limit, err := m.Scope.Limit(doc.Denom)
	if err != nil {
		return err
	}
	u, err := k.usage(ctx, m.Id, doc.Denom)
	if err != nil {
		return err
	}
	if u.Spent.Add(u.Reserved).Add(doc.Quantity).GT(limit.MaxTotal) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "mandate %s has spent %s and reserved %s of %s%s", m.Id, u.Spent, u.Reserved, limit.MaxTotal, doc.Denom)
	}
	u, err = k.change(ctx, types.Delegation{
		IntentId: id, MandateId: m.Id, Denom: doc.Denom,
		Spent: sdkmath.ZeroInt(), Reserved: sdkmath.ZeroInt(), OpenedHeight: ctx.BlockHeight(),
	}, sdkmath.ZeroInt(), doc.Quantity)
	if err != nil {
		return err
	}
	emitUsage(ctx, types.EventMandateReserved, id, doc.Quantity, u)
	return nil
}

// authenticate checks that the delegate agreed to the terms: by its
// signature, or by sending the transaction itself.
func authenticate(m types.Mandate, msg *types.MsgSubmitDelegated) error {
	if len(msg.PublicKey) == 0 && len(msg.Signature) == 0 {
		if msg.Submitter != m.Terms.Delegate {
			return errorsmod.Wrap(pledgeway.ErrUnauthorized, "the delegate's signature is required")
		}
		return nil
	}
	if len(msg.PublicKey) != secp256k1.PubKeySize {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "the public key must have %d bytes", secp256k1.PubKeySize)
	}
	if owner := sdk.AccAddress((&secp256k1.PubKey{Key: msg.PublicKey}).Address()); owner.String() != m.Terms.Delegate {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s is not the delegate of mandate %s", owner, m.Id)
	}
	signingBytes, err := types.DelegatedIntent{MandateId: m.Id, Doc: msg.Doc}.SigningBytes()
	if err != nil {
		return err
	}
	if !pledgeway.VerifySecp256k1(msg.PublicKey, signingBytes, msg.Signature) {
		return errorsmod.Wrap(pledgeway.ErrUnauthorized, "the signature does not match the mandate and the intent")
	}
	return nil
}

// Cancel lets the delegate withdraw an intent it opened, while its mandate
// stands. The handler's Closed gives the allowance back.
func (k *Keeper) Cancel(ctx sdk.Context, delegate, intent string) (sdkmath.Int, error) {
	if err := intentstypes.ValidateIntentID(intent); err != nil {
		return sdkmath.Int{}, err
	}
	d, found, err := k.delegation(ctx, intent)
	if err != nil {
		return sdkmath.Int{}, err
	}
	if !found {
		return sdkmath.Int{}, errorsmod.Wrapf(pledgeway.ErrNotFound, "delegated intent %s", intent)
	}
	m, err := k.GetMandate(ctx, d.MandateId)
	if err != nil {
		return sdkmath.Int{}, err
	}
	if delegate != m.Terms.Delegate {
		return sdkmath.Int{}, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only the delegate of mandate %s may cancel here", m.Id)
	}
	if err := m.Standing(ctx); err != nil {
		return sdkmath.Int{}, err
	}
	return k.intents.Cancel(ctx, m.Terms.Principal, intent)
}
