package types

import (
	"crypto/sha256"
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/pledgeway"
)

// OrZero turns an amount that was left out into zero.
func OrZero(i sdkmath.Int) sdkmath.Int {
	if i.IsNil() {
		return sdkmath.ZeroInt()
	}
	return i
}

// ValidateAmount checks that an amount is present, positive and bounded.
func ValidateAmount(field string, i sdkmath.Int) error {
	if i.IsNil() || !i.IsPositive() || i.GT(MaxAmount) {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%s must be positive and at most 2^128", field)
	}
	return nil
}

// Normalize writes out the amounts a caller may leave out.
func (t Terms) Normalize() Terms {
	t.Face, t.Advance = OrZero(t.Face), OrZero(t.Advance)
	t.Waterfall = slices.Clone(t.Waterfall)
	for i := range t.Waterfall {
		t.Waterfall[i].Fixed = OrZero(t.Waterfall[i].Fixed)
	}
	return t
}

// Validate checks normalized terms on their own, for obligation id. The
// supplier cannot fund its own claim or decide what happens to it.
func (t Terms) Validate(id string) error {
	for _, a := range []struct{ field, address string }{
		{"supplier", t.Supplier}, {"funder", t.Funder}, {"servicer", t.Servicer}, {"resolver", t.Resolver},
	} {
		if _, err := pledgeway.Address(a.field, a.address); err != nil {
			return err
		}
	}
	if t.Supplier == t.Funder || t.Supplier == t.Resolver {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "the supplier cannot also be the funder or the resolver")
	}
	for _, issuer := range []string{t.BuyerIssuer, t.ServicerIssuer} {
		namespace, _, err := pledgeway.ParseRef(issuer, Ceilings().MaxIdLength)
		if err != nil {
			return err
		}
		if namespace != pledgeway.Namespace(id) {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "issuer %s is not in the obligation's namespace", issuer)
		}
	}
	if err := pledgeway.ValidateID(t.Currency, MaxCurrencyLength); err != nil {
		return errorsmod.Wrap(err, "currency")
	}
	if err := sdk.ValidateDenom(t.SettlementDenom); err != nil {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "settlement_denom: %v", err)
	}
	if err := ValidateAmount("face", t.Face); err != nil {
		return err
	}
	if err := ValidateAmount("advance", t.Advance); err != nil {
		return err
	}
	if t.SameUnit && t.Advance.GT(t.Face) {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "the advance cannot be more than the face")
	}
	if t.DueUnixTime <= 0 {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "due_unix_time is required")
	}
	if len(t.TermsHash) != sha256.Size {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "terms_hash must be a SHA-256")
	}
	if t.WaterfallVersion == 0 {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "waterfall_version is required")
	}
	return validateWaterfall(t.Waterfall)
}

func validateWaterfall(tiers []Tier) error {
	if len(tiers) == 0 || len(tiers) > int(Ceilings().MaxWaterfallTiers) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "a waterfall has 1 to %d tiers", Ceilings().MaxWaterfallTiers)
	}
	bps := uint64(0)
	for i, t := range tiers {
		if _, err := pledgeway.Address("tier recipient", t.Recipient); err != nil {
			return err
		}
		if len(t.Label) > MaxLabelLength {
			return errorsmod.Wrapf(pledgeway.ErrLimit, "a tier label has at most %d bytes", MaxLabelLength)
		}
		if t.Fixed.IsNegative() || t.Fixed.GT(MaxAmount) {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "tier %d has an invalid fixed amount", i)
		}
		if last := i == len(tiers)-1; last && (t.Bps != 0 || !t.Fixed.IsZero()) {
			return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "the last tier takes the rest, so it sets neither bps nor fixed")
		} else if !last && (t.Bps != 0) == !t.Fixed.IsZero() {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "tier %d must set exactly one of bps and fixed", i)
		}
		bps += uint64(t.Bps)
	}
	if bps > BasisPoints {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "the tiers share out %d of %d basis points", bps, BasisPoints)
	}
	return nil
}

// ValidateNew checks the terms of a new obligation against the current
// parameters.
func (t Terms) ValidateNew(p Params) error {
	if len(t.Waterfall) > int(p.MaxWaterfallTiers) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "a waterfall has at most %d tiers", p.MaxWaterfallTiers)
	}
	if p.ServicingFeeBps == 0 {
		return nil
	}
	if first := t.Waterfall[0]; first.Bps != p.ServicingFeeBps || first.Recipient != p.ServicingFeeRecipient {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "the first tier must pay the servicing fee of %d basis points to %s", p.ServicingFeeBps, p.ServicingFeeRecipient)
	}
	return nil
}

// Commitment returns the hash that the buyer approves. TermsBinding gives the
// rule.
func (t Terms) Commitment(chainID, obligation string) ([]byte, error) {
	b, err := pledgeway.SigningBytes(pledgeway.ObligationDomain, &TermsBinding{ChainId: chainID, Obligation: obligation, Terms: t.Normalize()})
	if err != nil {
		return nil, err
	}
	return pledgeway.Hash(b), nil
}

// FaceToCollect is the face after adjustments.
func (o Obligation) FaceToCollect() sdkmath.Int { return o.Terms.Face.Sub(o.Adjusted) }
