package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/attestation/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// SubmitAttestation accepts a statement that anyone may relay. It returns the
// record's ID and whether the record was already there.
func (k *Keeper) SubmitAttestation(ctx sdk.Context, submitter sdk.AccAddress, s types.Statement, signature []byte) (string, bool, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return "", false, err
	}
	id, err := s.AttestationID()
	if err != nil {
		return "", false, err
	}
	// An exact retry succeeds after its key was retired or its time ran out:
	// it changes nothing. It still has to carry a real signature.
	if known, err := k.Attestations.Has(ctx, id); err != nil {
		return "", false, err
	} else if known {
		_, err := k.checkSignature(ctx, s, signature)
		return id, err == nil, err
	}
	if err := s.Validate(params); err != nil {
		return "", false, err
	}
	if err := k.checkIssuer(ctx, s, signature); err != nil {
		return "", false, err
	}
	old, err := k.corrected(ctx, s)
	if err != nil {
		return "", false, err
	}
	a := types.Attestation{
		Id: id, Statement: s, Signature: signature, Submitter: submitter.String(), AcceptedHeight: ctx.BlockHeight(),
	}
	if err := k.index(ctx, a); err != nil {
		return "", false, err
	}
	if err := k.Sources.Set(ctx, sourceKey(s), id); err != nil {
		return "", false, err
	}
	ctx.EventManager().EmitEvent(event(types.EventEvidenceAccepted, id,
		sdk.NewAttribute(types.AttributeIssuer, s.Issuer),
		sdk.NewAttribute(types.AttributeKeyID, s.KeyId),
		sdk.NewAttribute(types.AttributeAudience, s.Audience),
		sdk.NewAttribute(types.AttributeSchema, s.Schema),
		sdk.NewAttribute(types.AttributeSubject, s.Subject),
		sdk.NewAttribute(types.AttributeSourceRecordID, s.SourceRecordId),
		sdk.NewAttribute(types.AttributeCorrects, s.Corrects)))
	if old != nil {
		if err := k.invalidate(ctx, *old, types.ReasonCorrected, id, func(a *types.Attestation) { a.CorrectedBy = id }); err != nil {
			return "", false, err
		}
	}
	return id, false, nil
}

func sourceKey(s types.Statement) collections.Triple[string, string, string] {
	return collections.Join3(s.Issuer, types.Family(s.Schema), s.SourceRecordId)
}

// checkIssuer decides whether the issuer may make this statement now.
func (k *Keeper) checkIssuer(ctx sdk.Context, s types.Statement, signature []byte) error {
	if s.ChainId != ctx.ChainID() {
		return errorsmod.Wrapf(pledgeway.ErrEvidence, "the statement is for chain %s", s.ChainId)
	}
	if _, err := k.policy.NamespaceOwner(ctx, s.Audience); err != nil {
		return errorsmod.Wrap(err, "audience")
	}
	issuer, err := k.GetIssuer(ctx, s.Issuer)
	if err != nil {
		return err
	}
	if !issuer.Covers(s.Schema, s.Subject) {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "issuer %s may not attest %s about %s", s.Issuer, s.Schema, s.Subject)
	}
	if s.Expires.Reached(ctx) {
		return errorsmod.Wrap(pledgeway.ErrExpired, "statement")
	}
	if s.IssuedUnixTime > ctx.BlockTime().Unix()+types.MaxClockSkewSeconds {
		return errorsmod.Wrapf(pledgeway.ErrEvidence, "the statement is dated more than %d seconds ahead of the block", types.MaxClockSkewSeconds)
	}
	key, err := k.checkSignature(ctx, s, signature)
	if err != nil {
		return err
	}
	if !key.CanSign(ctx.BlockHeight()) {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "key %s of %s can no longer sign", s.KeyId, s.Issuer)
	}
	return nil
}

// checkSignature accepts any key the issuer ever had.
func (k *Keeper) checkSignature(ctx sdk.Context, s types.Statement, signature []byte) (types.IssuerKey, error) {
	key, err := k.GetKey(ctx, s.Issuer, s.KeyId)
	if err != nil {
		return key, err
	}
	ctx.GasMeter().ConsumeGas(types.SignatureGas, "attestation signature")
	return key, key.Verify(s, signature)
}

// corrected returns the record that the statement corrects, or nil when it is
// the first about its source record. A revoked, expired or compromised record
// can be corrected: that is how an issuer states the fact again.
func (k *Keeper) corrected(ctx sdk.Context, s types.Statement) (*types.Attestation, error) {
	current, err := k.Sources.Get(ctx, sourceKey(s))
	if errors.Is(err, collections.ErrNotFound) {
		current, err = "", nil
	}
	if err != nil {
		return nil, err
	}
	if s.Corrects == "" {
		if current != "" {
			return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "source record %s is attestation %s", s.SourceRecordId, current)
		}
		return nil, nil
	}
	old, err := k.GetAttestation(ctx, s.Corrects)
	if err != nil {
		return nil, err
	}
	if err := s.ValidateCorrection(old.Statement); err != nil {
		return nil, err
	}
	if s.Corrects != current {
		return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "attestation %s was already corrected by %s", s.Corrects, old.CorrectedBy)
	}
	return &old, nil
}

// index stores a record and the entries derived from it alone.
func (k *Keeper) index(ctx sdk.Context, a types.Attestation) error {
	s, at := a.Statement, collections.Join(a.AcceptedHeight, a.Id)
	if err := k.Attestations.Set(ctx, a.Id, a); err != nil {
		return err
	}
	if err := k.Subjects.Set(ctx, collections.Join(collections.Join(s.Audience, s.Subject), at)); err != nil {
		return err
	}
	if err := k.Signed.Set(ctx, collections.Join(collections.Join(s.Issuer, s.KeyId), at)); err != nil {
		return err
	}
	if s.Expires.UnixTime == 0 {
		return nil
	}
	return k.Expiries.Set(ctx, s.Expires.UnixTime)
}
