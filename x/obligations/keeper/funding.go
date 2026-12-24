package keeper

import (
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	collateral "github.com/terra-money/core/v2/x/collateral/types"
	intents "github.com/terra-money/core/v2/x/intents/types"
	"github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

// fundHandler pays the supplier the advance, once for each obligation.
type fundHandler struct{ k *Keeper }

var _ expected.IntentHandler = fundHandler{}

// FundHandler returns the handler of intents that fund an obligation.
func (k *Keeper) FundHandler() expected.IntentHandler { return fundHandler{k} }

// never marks a refusal Terminal when it rests on something that cannot
// change back: terms, a payload, or evidence that no longer holds. A store
// error passes through unmarked.
func never(err error) error {
	for _, final := range []error{pledgeway.ErrEvidence, pledgeway.ErrNotFound, pledgeway.ErrState, sdkerrors.ErrInvalidRequest, pledgeway.ErrUnauthorized} {
		if errors.Is(err, final) {
			return pledgeway.Terminal(err)
		}
	}
	return err
}

// check reads everything a funding rests on as it is now. It returns only
// refusals that no later change can lift, and store errors.
func (h fundHandler) check(ctx sdk.Context, intent intents.Intent) (types.Obligation, types.FundPayload, error) {
	var p types.FundPayload
	if err := pledgeway.DecodeCanonical(intent.Doc.Payload, &p); err != nil {
		return types.Obligation{}, p, err
	}
	o, err := h.k.GetObligation(ctx, p.Obligation)
	if err != nil {
		return o, p, err
	}
	if intent.Doc.Principal != o.Terms.Funder {
		return o, p, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s can fund obligation %s", o.Terms.Funder, o.Id)
	}
	for _, f := range []struct {
		name string
		same bool
	}{
		{"supplier", p.Supplier == o.Terms.Supplier},
		{"denom", p.Denom == o.Terms.SettlementDenom && intent.Doc.Denom == p.Denom},
		{"amount", p.Amount.Equal(o.Terms.Advance) && intent.Doc.Quantity.Equal(p.Amount)},
	} {
		if !f.same {
			return o, p, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "the intent's %s is not that of obligation %s", f.name, o.Id)
		}
	}
	// The approval comes before the state, because losing it also changes the
	// state and is the reason worth reporting.
	if err := h.k.checkApproval(ctx, o, p.Approval); err != nil {
		return o, p, err
	}
	if o.State != types.ObligationState_OBLIGATION_STATE_APPROVED || o.Approval != p.Approval {
		return o, p, errorsmod.Wrapf(pledgeway.ErrState, "obligation %s is %s", o.Id, stateName(o.State))
	}
	r, err := h.k.collateral.GetReservation(ctx, p.Reservation)
	if err != nil {
		return o, p, err
	}
	if r.Vault != p.Vault || r.Purpose != o.Id || r.Beneficiary != o.Terms.Supplier || r.Handler != expected.HandlerFund || r.Denom != p.Denom {
		return o, p, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "reservation %s is not for obligation %s", r.Id, o.Id)
	}
	if r.State != collateral.ReservationState_RESERVATION_STATE_ACTIVE || r.Remaining.LT(p.Amount) || !r.AllowPartial && !r.Remaining.Equal(p.Amount) {
		return o, p, errorsmod.Wrapf(pledgeway.ErrState, "reservation %s cannot pay %s", r.Id, p.Amount)
	}
	return o, p, nil
}

// Open accepts an intent only when it could be filled now, and keeps its
// reservation from being released.
func (h fundHandler) Open(ctx sdk.Context, intent intents.Intent) error {
	_, p, err := h.check(ctx, intent)
	if err != nil {
		return err
	}
	return h.k.OpenFundings.Set(ctx, collections.Join(p.Reservation, intent.Id))
}

// Fill pays the supplier. Any number of intents and fills can name an
// obligation: only the first finds it approved.
func (h fundHandler) Fill(ctx sdk.Context, intent intents.Intent, req expected.FillRequest) (effects []pledgeway.EffectRef, err error) {
	err = atomically(ctx, func(ctx sdk.Context) error {
		effects, err = h.fill(ctx, intent, req)
		return err
	})
	if err != nil {
		return nil, err
	}
	return effects, nil
}

func (h fundHandler) fill(ctx sdk.Context, intent intents.Intent, req expected.FillRequest) ([]pledgeway.EffectRef, error) {
	o, p, err := h.check(ctx, intent)
	if err != nil {
		return nil, never(err)
	}
	if req.Quantity.IsNil() || !req.Quantity.Equal(p.Amount) {
		return nil, pledgeway.Terminal(errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "obligation %s is funded with exactly %s", o.Id, p.Amount))
	}
	// A dispute can be resolved, so the instruction may wait for that.
	if o.OpenExceptions > 0 {
		return nil, errorsmod.Wrapf(pledgeway.ErrState, "obligation %s has %d open exceptions", o.Id, o.OpenExceptions)
	}
	// The obligation is funded before the funds move, because a denom's send
	// hook can call back and must not find it still waiting for them.
	o.State = types.ObligationState_OBLIGATION_STATE_FUNDED
	entry := types.JournalEntry{
		Kind: types.EntryKind_ENTRY_KIND_FUNDED, Unit: p.Denom, Amount: p.Amount, Party: o.Terms.Supplier,
		Reference: o.Approval, Note: "intent " + intent.Id,
	}
	sequence, err := h.k.post(ctx, &o, entry)
	if err != nil {
		return nil, err
	}
	if err := h.k.save(ctx, o); err != nil {
		return nil, err
	}
	receipt, err := h.k.collateral.Consume(ctx, expected.ConsumeRequest{
		Handler: expected.HandlerFund, Reservation: p.Reservation, Operation: intent.Id, Vault: p.Vault,
		Beneficiary: o.Terms.Supplier, Denom: p.Denom, Amount: p.Amount,
		Principal: intent.Doc.Principal, Signer: req.Executor,
	})
	if err != nil {
		return nil, err
	}
	if receipt.Recipient != o.Terms.Supplier || receipt.Denom != p.Denom || !receipt.Amount.Equal(p.Amount) {
		return nil, errorsmod.Wrapf(sdkerrors.ErrLogic, "reservation %s paid something other than the advance", p.Reservation)
	}
	if err := h.k.recordFunding(ctx, o.Id, sequence, receipt.Effect); err != nil {
		return nil, err
	}
	emit(ctx, types.EventFunded, o.Id, intent.Id,
		attribute(types.AttributeRecipient, o.Terms.Supplier), attribute(types.AttributeAmount, p.Amount.String()), attribute(types.AttributeUnit, p.Denom))
	return []pledgeway.EffectRef{receipt.Effect, pledgeway.NewEffect(ctx, types.ModuleName, "funding", o.Id)}, nil
}

// recordFunding completes the funding entry, within the fill that made it,
// with the payment's reference. It reads both records again in case the
// payment's hook changed them.
func (k *Keeper) recordFunding(ctx sdk.Context, id string, sequence uint64, effect pledgeway.EffectRef) error {
	entry, err := k.Entries.Get(ctx, collections.Join(id, sequence))
	if err != nil {
		return err
	}
	entry.Effect = &effect
	if err := k.Entries.Set(ctx, collections.Join(id, sequence), entry); err != nil {
		return err
	}
	o, err := k.GetObligation(ctx, id)
	if err != nil {
		return err
	}
	o.Funding = &effect
	return k.save(ctx, o)
}

// Closed lets go of the reservation.
func (h fundHandler) Closed(ctx sdk.Context, intent intents.Intent) error {
	var p types.FundPayload
	if err := pledgeway.DecodeCanonical(intent.Doc.Payload, &p); err != nil {
		return err
	}
	return h.k.OpenFundings.Remove(ctx, collections.Join(p.Reservation, intent.Id))
}

// CanRelease refuses while an intent that may still use the reservation is
// open. The funder can cancel the intent.
func (k *Keeper) CanRelease(ctx sdk.Context, reservation collateral.Reservation) error {
	it, err := k.OpenFundings.Iterate(ctx, collections.NewPrefixedPairRange[string, string](reservation.Id))
	if err != nil {
		return err
	}
	defer it.Close()
	if !it.Valid() {
		return nil
	}
	key, err := it.Key()
	if err != nil {
		return err
	}
	return errorsmod.Wrapf(pledgeway.ErrState, "reservation %s is wanted by the open intent %s", reservation.Id, key.K2())
}
