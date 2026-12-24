package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	attestation "github.com/terra-money/core/v2/x/attestation/types"
	"github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// source returns what is recorded about a receipt, conversion or transfer.
func (k *Keeper) source(ctx sdk.Context, id string) (types.SourceUse, error) {
	u, err := k.SourceUses.Get(ctx, id)
	return u, notFound(err, "source", id)
}

// standing adds up what the record that a corrects, and the ones before it,
// still have allocated. A correction is another statement about the same
// money, so until those postings are reversed they count against it too.
func (k *Keeper) standing(ctx sdk.Context, a attestation.Attestation) (sdkmath.Int, error) {
	sum := sdkmath.ZeroInt()
	for id := a.Statement.Corrects; id != ""; {
		u, err := k.SourceUses.Get(ctx, id)
		if err == nil {
			sum = sum.Add(u.Allocated)
		} else if !errors.Is(err, collections.ErrNotFound) {
			return sum, err
		}
		before, _, err := k.attestation.Verify(ctx, id)
		if err != nil {
			return sum, err
		}
		id = before.Statement.Corrects
	}
	return sum, nil
}

// residual returns a source as it is now and what is left of it. A receipt or
// conversion that nobody has used yet is read from its attestation.
func (k *Keeper) residual(ctx sdk.Context, id string) (types.SourceUse, sdkmath.Int, error) {
	u, err := k.source(ctx, id)
	if !attestation.IsAttestationID(id) {
		if err != nil {
			return u, sdkmath.Int{}, err
		}
		return u, u.Total.Sub(u.Allocated), nil
	}
	used := err == nil
	if err != nil && !errors.Is(err, pledgeway.ErrNotFound) {
		return u, sdkmath.Int{}, err
	}
	a, v, err := k.attestation.Verify(ctx, id)
	if err != nil {
		return u, sdkmath.Int{}, err
	}
	if !used {
		if u, err = unused(a); err != nil {
			return u, sdkmath.Int{}, err
		}
	}
	u.Superseded = u.Superseded || !v.Valid
	standing, err := k.standing(ctx, a)
	return u, sdkmath.MaxInt(u.Total.Sub(u.Allocated).Sub(standing), sdkmath.ZeroInt()), err
}

// unused describes a receipt or conversion before its first allocation.
func unused(a attestation.Attestation) (types.SourceUse, error) {
	u := types.SourceUse{Source: a.Id, Allocated: sdkmath.ZeroInt()}
	switch a.Statement.Schema {
	case types.SchemaClearedReceipt:
		var c types.ClearedReceipt
		if err := claims(a, &c); err != nil {
			return u, err
		}
		u.Unit, u.Total = c.Currency, c.Amount
	case types.SchemaConversion:
		var c types.ConversionRecord
		if err := claims(a, &c); err != nil {
			return u, err
		}
		u.Unit, u.Total = c.Currency, c.CurrencyAmount
	default:
		return u, errorsmod.Wrapf(pledgeway.ErrNotFound, "attestation %s is %s, which has no amount to allocate", a.Id, a.Statement.Schema)
	}
	return u, types.ValidateAmount("the amount of "+a.Id, u.Total)
}

// allocate records one allocation of a source. The caller saves the use.
func (k *Keeper) allocate(ctx sdk.Context, use *types.SourceUse, a types.Allocation) error {
	use.Allocated = use.Allocated.Add(a.Amount)
	return k.Allocations.Set(ctx, collections.Join3(use.Source, a.Obligation, a.Entry), a)
}

// support counts one more posting of an obligation that rests on a source.
func (k *Keeper) support(ctx sdk.Context, obligation, source string) error {
	key := collections.Join(obligation, source)
	n, err := k.Support.Get(ctx, key)
	if errors.Is(err, collections.ErrNotFound) {
		sources := 0
		err = k.Support.Walk(ctx, collections.NewPrefixedPairRange[string, string](obligation), func(pairKey, uint64) (bool, error) {
			sources++
			return false, nil
		})
		if err == nil && sources >= types.MaxSources {
			return errorsmod.Wrapf(pledgeway.ErrLimit, "obligation %s already rests on %d receipts and conversions", obligation, sources)
		}
	}
	if err != nil {
		return err
	}
	return k.Support.Set(ctx, key, n+1)
}

// unsupport undoes support for a posting that is reversed.
func (k *Keeper) unsupport(ctx sdk.Context, obligation, source string) error {
	key := collections.Join(obligation, source)
	n, err := k.Support.Get(ctx, key)
	if err != nil {
		return err
	}
	if n == 1 {
		return k.Support.Remove(ctx, key)
	}
	return k.Support.Set(ctx, key, n-1)
}

// allocations returns what one source allocated to one obligation.
func (k *Keeper) allocations(ctx sdk.Context, source, obligation string) ([]types.Allocation, error) {
	it, err := k.Allocations.Iterate(ctx, collections.NewSuperPrefixedTripleRange[string, string, uint64](source, obligation))
	if err != nil {
		return nil, err
	}
	return it.Values()
}

// checkAllocations checks the shape of a request's allocations.
func checkAllocations(allocations []types.Allocation, params types.Params) error {
	if len(allocations) == 0 {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "at least one allocation is required")
	}
	if len(allocations) > int(params.MaxAllocations) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "a message can have at most %d allocations", params.MaxAllocations)
	}
	for _, a := range allocations {
		if err := types.ValidateAmount("allocation", a.Amount); err != nil {
			return err
		}
		if a.Entry != 0 || a.ReversedBy != 0 {
			return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "entry and reversed_by are assigned")
		}
	}
	return nil
}

// funded returns an obligation that servicer may post to.
func (k *Keeper) funded(ctx sdk.Context, id, servicer string) (types.Obligation, error) {
	o, err := k.GetObligation(ctx, id)
	if err != nil {
		return o, err
	}
	if servicer != o.Terms.Servicer {
		return o, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%s is not the servicer of obligation %s", servicer, o.Id)
	}
	if o.State != types.ObligationState_OBLIGATION_STATE_FUNDED {
		return o, errorsmod.Wrapf(pledgeway.ErrState, "obligation %s is %s", o.Id, stateName(o.State))
	}
	return o, nil
}

// recordCollection posts a cleared receipt to obligations. It moves no funds.
// The receipt's own record caps what can be posted from it, whatever the
// operation ID and however often it is sent.
func (k *Keeper) recordCollection(ctx sdk.Context, msg *types.MsgRecordCollection) (sdkmath.Int, error) {
	none := sdkmath.ZeroInt()
	params, err := k.Params.Get(ctx)
	if err != nil {
		return none, err
	}
	if err := checkAllocations(msg.Allocations, params); err != nil {
		return none, err
	}
	first, err := k.funded(ctx, msg.Allocations[0].Obligation, msg.Servicer)
	if err != nil {
		return none, err
	}
	a, err := k.evidence(ctx, msg.AttestationId, first.Terms.ServicerIssuer, types.SchemaClearedReceipt)
	if err != nil {
		return none, err
	}
	var receipt types.ClearedReceipt
	if err := claims(a, &receipt); err != nil {
		return none, err
	}
	if err := types.ValidateAmount("the receipt's amount", receipt.Amount); err != nil {
		return none, err
	}
	use, err := k.SourceUses.Get(ctx, a.Id)
	if errors.Is(err, collections.ErrNotFound) {
		use, err = types.SourceUse{Source: a.Id, Unit: receipt.Currency, Total: receipt.Amount, Allocated: none}, nil
	}
	if err != nil {
		return none, err
	}
	if use.Superseded {
		return none, errorsmod.Wrapf(pledgeway.ErrEvidence, "receipt %s was revoked or corrected", a.Id)
	}
	standing, err := k.standing(ctx, a)
	if err != nil {
		return none, err
	}
	for _, alloc := range msg.Allocations {
		o, err := k.funded(ctx, alloc.Obligation, msg.Servicer)
		if err != nil {
			return none, err
		}
		if o.Terms.ServicerIssuer != a.Statement.Issuer || o.Terms.Currency != receipt.Currency {
			return none, errorsmod.Wrapf(pledgeway.ErrEvidence, "receipt %s is not from the issuer or in the currency of obligation %s", a.Id, o.Id)
		}
		if use.Allocated.Add(standing).Add(alloc.Amount).GT(use.Total) {
			return none, errorsmod.Wrapf(pledgeway.ErrInsufficient, "receipt %s for %s has %s allocated, and %s by records it corrects", a.Id, use.Total, use.Allocated, standing)
		}
		if o.Cleared.Add(alloc.Amount).GT(o.FaceToCollect()) {
			return none, errorsmod.Wrapf(pledgeway.ErrInsufficient, "obligation %s has %s left to collect", o.Id, o.FaceToCollect().Sub(o.Cleared))
		}
		if before, err := k.allocations(ctx, a.Id, o.Id); err != nil {
			return none, err
		} else if len(before) >= types.MaxPostings {
			return none, errorsmod.Wrapf(pledgeway.ErrLimit, "receipt %s was already posted to obligation %s %d times", a.Id, o.Id, len(before))
		}
		if alloc.Tier != 0 {
			return none, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a collection has no tier")
		}
		alloc.SettlementAmount = types.OrZero(alloc.SettlementAmount)
		alloc.Entry = o.NextEntry
		settled := alloc.Amount
		if o.Terms.SameUnit {
			if alloc.Conversion != "" || !alloc.SettlementAmount.IsZero() {
				return none, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "obligation %s needs no conversion", o.Id)
			}
		} else {
			if err := k.convert(ctx, o, alloc); err != nil {
				return none, err
			}
			settled = alloc.SettlementAmount
		}
		if _, err := k.post(ctx, &o, types.JournalEntry{
			Kind: types.EntryKind_ENTRY_KIND_COLLECTED, Unit: receipt.Currency, Amount: alloc.Amount, SettlementAmount: settled,
			Reference: a.Id, Note: alloc.Conversion,
		}); err != nil {
			return none, err
		}
		o.Cleared, o.Collected = o.Cleared.Add(alloc.Amount), o.Collected.Add(settled)
		if err := k.save(ctx, o); err != nil {
			return none, err
		}
		if err := k.allocate(ctx, &use, alloc); err != nil {
			return none, err
		}
		if err := k.support(ctx, o.Id, a.Id); err != nil {
			return none, err
		}
		emit(ctx, types.EventCollectionAllocated, o.Id, msg.OperationId,
			attribute(types.AttributeSource, a.Id), attribute(types.AttributeAmount, alloc.Amount.String()), attribute(types.AttributeUnit, receipt.Currency))
	}
	if err := k.SourceUses.Set(ctx, a.Id, use); err != nil {
		return none, err
	}
	// A collection completes a claim when an earlier reversal left it paid up.
	if _, err := k.closeEach(ctx, msg.Allocations, msg.OperationId); err != nil {
		return none, err
	}
	return use.Total.Sub(use.Allocated).Sub(standing), nil
}

// convert uses a conversion attestation for one allocation. It is used whole
// and only once, even when the posting it supported is reversed.
func (k *Keeper) convert(ctx sdk.Context, o types.Obligation, alloc types.Allocation) error {
	if err := types.ValidateAmount("settlement_amount", alloc.SettlementAmount); err != nil {
		return err
	}
	a, err := k.evidence(ctx, alloc.Conversion, o.Terms.ServicerIssuer, types.SchemaConversion)
	if err != nil {
		return err
	}
	var c types.ConversionRecord
	if err := claims(a, &c); err != nil {
		return err
	}
	if c.Currency != o.Terms.Currency || c.Denom != o.Terms.SettlementDenom || c.Fee.IsNegative() ||
		!c.CurrencyAmount.Equal(alloc.Amount) || !c.DenomAmount.Equal(alloc.SettlementAmount) {
		return errorsmod.Wrapf(pledgeway.ErrEvidence, "conversion %s does not match the allocation to %s", a.Id, o.Id)
	}
	if used, err := k.SourceUses.Has(ctx, a.Id); err != nil {
		return err
	} else if used {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "conversion %s was already used", a.Id)
	}
	if standing, err := k.standing(ctx, a); err != nil {
		return err
	} else if standing.IsPositive() {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "conversion %s corrects one whose posting still stands", a.Id)
	}
	alloc.Conversion = ""
	use := types.SourceUse{Source: a.Id, Unit: c.Currency, Total: alloc.Amount, Allocated: sdkmath.ZeroInt()}
	if err := k.allocate(ctx, &use, alloc); err != nil {
		return err
	}
	if err := k.support(ctx, o.Id, a.Id); err != nil {
		return err
	}
	return k.SourceUses.Set(ctx, a.Id, use)
}

// closeEach closes the obligations of a request that are now complete, each
// once and in the order they were named.
func (k *Keeper) closeEach(ctx sdk.Context, allocations []types.Allocation, operation string) ([]string, error) {
	var closed []string
	seen := map[string]bool{}
	for _, a := range allocations {
		if seen[a.Obligation] {
			continue
		}
		seen[a.Obligation] = true
		ok, err := k.closeIfComplete(ctx, a.Obligation, operation)
		if err != nil {
			return nil, err
		}
		if ok {
			closed = append(closed, a.Obligation)
		}
	}
	return closed, nil
}
