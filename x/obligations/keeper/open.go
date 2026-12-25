package keeper

import (
	"bytes"
	"errors"
	"slices"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	"github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// open proposes a claim. The ID stands in for an operation ID: the same
// signer sending the same terms again gets the same answer.
func (k *Keeper) open(ctx sdk.Context, msg *types.MsgOpenObligation) ([]byte, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := pledgeway.Address("signer", msg.Signer); err != nil {
		return nil, err
	}
	namespace, _, err := pledgeway.ParseRef(msg.Id, params.MaxIdLength)
	if err != nil {
		return nil, err
	}
	terms := msg.Terms.Normalize()
	if err := terms.Validate(msg.Id); err != nil {
		return nil, err
	}
	commitment, err := terms.Commitment(ctx.ChainID(), msg.Id)
	if err != nil {
		return nil, err
	}
	old, err := k.Obligations.Get(ctx, keyOf(msg.Id))
	if err == nil {
		if old.OpenedBy != msg.Signer || !bytes.Equal(old.Commitment, commitment) {
			return nil, errorsmod.Wrapf(pledgeway.ErrConflict, "obligation %s", msg.Id)
		}
		return commitment, nil
	} else if !errors.Is(err, collections.ErrNotFound) {
		return nil, err
	}

	if msg.Signer != terms.Supplier && msg.Signer != terms.Funder && msg.Signer != terms.Servicer {
		return nil, errorsmod.Wrap(pledgeway.ErrUnauthorized, "only the supplier, funder or servicer can open an obligation")
	}
	if err := terms.ValidateNew(params); err != nil {
		return nil, err
	}
	if _, err := k.policy.NamespaceOwner(ctx, namespace); err != nil {
		return nil, err
	}
	needed := []string{types.SchemaClearedReceipt}
	if !terms.SameUnit {
		needed = append(needed, types.SchemaConversion)
	}
	if err := k.checkIssuer(ctx, terms.BuyerIssuer, types.SchemaBuyerApproval); err != nil {
		return nil, err
	}
	if err := k.checkIssuer(ctx, terms.ServicerIssuer, needed...); err != nil {
		return nil, err
	}
	// A blocked account could never be paid, so the claim could never close.
	if err := k.checkRecipient(terms.Supplier); err != nil {
		return nil, err
	}
	for _, t := range terms.Waterfall {
		if err := k.checkBeneficiary(t.Recipient); err != nil {
			return nil, err
		}
	}

	zero := sdkmath.ZeroInt()
	o := types.Obligation{
		Id: msg.Id, OpenedBy: msg.Signer, Terms: terms, Commitment: commitment, State: types.ObligationState_OBLIGATION_STATE_PROPOSED,
		Cleared: zero, Collected: zero, Remitted: zero, Adjusted: zero, NextEntry: 1, OpenedHeight: ctx.BlockHeight(),
	}
	if err := k.Terms.Set(ctx, o.Id, terms); err != nil {
		return nil, err
	}
	if _, err := k.post(ctx, &o, types.JournalEntry{Kind: types.EntryKind_ENTRY_KIND_OPENED, Party: msg.Signer}); err != nil {
		return nil, err
	}
	emit(ctx, types.EventOpened, o.Id, "")
	return commitment, k.save(ctx, o)
}

func (k *Keeper) checkIssuer(ctx sdk.Context, id string, schemas ...string) error {
	issuer, err := k.attestation.GetIssuer(ctx, id)
	if err != nil {
		return err
	}
	for _, s := range schemas {
		if !slices.Contains(issuer.Schemas, s) {
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "issuer %s cannot attest %s", id, s)
		}
	}
	return nil
}

func (k *Keeper) checkRecipient(address string) error {
	a, err := pledgeway.Address("recipient", address)
	if err != nil {
		return err
	}
	if k.bank.BlockedAddr(a) {
		return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "%s cannot receive funds", address)
	}
	return nil
}

// checkBeneficiary checks who a transfer pays. The community pool's account is
// closed to every other payment, but pay credits the pool.
func (k *Keeper) checkBeneficiary(address string) error {
	if address == types.CommunityPoolAddress().String() {
		return nil
	}
	return k.checkRecipient(address)
}

// evidence returns an attestation that may be relied on now, made by issuer
// for the obligation's namespace under schema. Everything else is
// pledgeway.ErrEvidence.
func (k *Keeper) evidence(ctx sdk.Context, id, issuer, schema string) (attestation.Attestation, error) {
	if !attestation.IsAttestationID(id) {
		return attestation.Attestation{}, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%.80q is not an attestation ID", id)
	}
	a, v, err := k.attestation.Verify(ctx, id)
	if err != nil {
		return a, err
	}
	s := a.Statement
	switch {
	case !v.Valid:
		return a, errorsmod.Wrapf(pledgeway.ErrEvidence, "attestation %s: %s", id, v.Reason)
	case a.Id != id || s.Issuer != issuer || s.Audience != pledgeway.Namespace(issuer):
		return a, errorsmod.Wrapf(pledgeway.ErrEvidence, "attestation %s is not from %s", id, issuer)
	case s.Schema != schema:
		return a, errorsmod.Wrapf(pledgeway.ErrEvidence, "attestation %s is %s and not %s", id, s.Schema, schema)
	}
	return a, nil
}

// claims decodes what an attestation says.
func claims(a attestation.Attestation, into interface {
	pledgeway.Marshaler
	Unmarshal([]byte) error
}) error {
	if err := pledgeway.DecodeCanonical(a.Statement.Claims, into); err != nil {
		return errorsmod.Wrap(pledgeway.ErrEvidence, err.Error())
	}
	return nil
}

// checkApproval checks that an attestation is the buyer's approval of exactly
// this obligation, and holds now.
func (k *Keeper) checkApproval(ctx sdk.Context, o types.Obligation, id string) error {
	a, err := k.evidence(ctx, id, o.Terms.BuyerIssuer, types.SchemaBuyerApproval)
	if err != nil {
		return err
	}
	var c types.BuyerApproval
	if err := claims(a, &c); err != nil {
		return err
	}
	for _, f := range []struct {
		name string
		same bool
	}{
		{"subject", a.Statement.Subject == o.Id},
		{"obligation", c.Obligation == o.Id},
		{"commitment", bytes.Equal(c.Commitment, o.Commitment)},
		{"supplier", c.Supplier == o.Terms.Supplier},
		{"settlement_denom", c.SettlementDenom == o.Terms.SettlementDenom},
		{"face", c.Face.Equal(o.Terms.Face)},
		{"advance", c.Advance.Equal(o.Terms.Advance)},
	} {
		if !f.same {
			return errorsmod.Wrapf(pledgeway.ErrEvidence, "the approval's %s is not that of obligation %s", f.name, o.Id)
		}
	}
	return nil
}

// approve links the buyer's approval. An approval that no longer holds, for
// instance because it expired, can be replaced by a new one.
func (k *Keeper) approve(ctx sdk.Context, msg *types.MsgApprove) error {
	if _, err := pledgeway.Address("signer", msg.Signer); err != nil {
		return err
	}
	o, err := k.GetObligation(ctx, msg.Obligation)
	if err != nil {
		return err
	}
	switch o.State {
	case types.ObligationState_OBLIGATION_STATE_PROPOSED:
	case types.ObligationState_OBLIGATION_STATE_APPROVED:
		if o.Approval == msg.AttestationId {
			return nil
		}
		err := k.checkApproval(ctx, o, o.Approval)
		if err == nil {
			return errorsmod.Wrapf(pledgeway.ErrState, "obligation %s already has an approval that holds", o.Id)
		} else if !errors.Is(err, pledgeway.ErrEvidence) {
			return err
		}
	default:
		return errorsmod.Wrapf(pledgeway.ErrState, "obligation %s is %s", o.Id, stateName(o.State))
	}
	if err := k.checkApproval(ctx, o, msg.AttestationId); err != nil {
		return err
	}
	o.State, o.Approval, o.ApprovalEntry = types.ObligationState_OBLIGATION_STATE_APPROVED, msg.AttestationId, o.NextEntry
	if _, err := k.post(ctx, &o, types.JournalEntry{Kind: types.EntryKind_ENTRY_KIND_APPROVED, Reference: o.Approval}); err != nil {
		return err
	}
	emit(ctx, types.EventApproved, o.Id, "", attribute(types.AttributeSource, o.Approval))
	return k.save(ctx, o)
}

// cancel drops a claim that was never funded. An intent to fund it can then
// only fail, for good.
func (k *Keeper) cancel(ctx sdk.Context, msg *types.MsgCancelObligation) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	o, err := k.GetObligation(ctx, msg.Obligation)
	if err != nil {
		return err
	}
	if msg.Signer != o.OpenedBy && msg.Signer != o.Terms.Funder {
		return errorsmod.Wrap(pledgeway.ErrUnauthorized, "only the account that opened the obligation or its funder can cancel it")
	}
	if err := checkText("reason", msg.Reason, params.MaxNoteLength); err != nil {
		return err
	}
	if o.State != types.ObligationState_OBLIGATION_STATE_PROPOSED && o.State != types.ObligationState_OBLIGATION_STATE_APPROVED {
		return errorsmod.Wrapf(pledgeway.ErrState, "obligation %s is %s", o.Id, stateName(o.State))
	}
	o.State = types.ObligationState_OBLIGATION_STATE_CANCELLED
	if _, err := k.post(ctx, &o, types.JournalEntry{Kind: types.EntryKind_ENTRY_KIND_CANCELLED, Party: msg.Signer, Note: msg.Reason}); err != nil {
		return err
	}
	emit(ctx, types.EventCancelled, o.Id, "", attribute(types.AttributeReason, msg.Reason))
	return k.save(ctx, o)
}
