package keeper

import (
	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/obligations/types"
	"github.com/terra-money/core/v2/x/pledgeway"
)

// transferID is unique because a payer uses an operation ID only once. The
// prefix keeps it apart from attestation IDs, which are bare hashes.
func transferID(payer, operation string) string {
	return "transfer-" + pledgeway.HashHex([]byte(payer+"/"+operation))
}

// transfer pays a beneficiary and keeps a receipt that remittances can use.
func (k *Keeper) transfer(ctx sdk.Context, msg *types.MsgTransfer) (string, error) {
	payer, err := pledgeway.Address("payer", msg.Payer)
	if err != nil {
		return "", err
	}
	beneficiary, err := pledgeway.Address("beneficiary", msg.Beneficiary)
	if err != nil {
		return "", err
	}
	servicer := msg.Servicer
	if servicer == "" {
		servicer = msg.Payer
	}
	if _, err := pledgeway.Address("servicer", servicer); err != nil {
		return "", err
	}
	if err := types.ValidateAmount("amount", msg.Amount.Amount); err != nil {
		return "", err
	}
	if err := msg.Amount.Validate(); err != nil {
		return "", errorsmod.Wrap(sdkerrors.ErrInvalidCoins, err.Error())
	}
	if err := k.checkBeneficiary(msg.Beneficiary); err != nil {
		return "", err
	}
	if err := k.bank.IsSendEnabledCoins(ctx, msg.Amount); err != nil {
		return "", err
	}
	// The record comes first, because a denom's send hook can call back and
	// must not be able to send the same operation again.
	id := transferID(msg.Payer, msg.OperationId)
	if has, err := k.Transfers.Has(ctx, id); err != nil {
		return "", err
	} else if has {
		return "", errorsmod.Wrapf(pledgeway.ErrConflict, "transfer %s is already being made", id)
	}
	t := types.Transfer{
		Id: id, Payer: msg.Payer, Beneficiary: msg.Beneficiary, Amount: msg.Amount, Servicer: servicer,
		Effect: pledgeway.NewEffect(ctx, types.ModuleName, "transfer", id),
	}
	if err := k.Transfers.Set(ctx, id, t); err != nil {
		return "", err
	}
	if err := k.SourceUses.Set(ctx, id, types.SourceUse{
		Source: id, Unit: msg.Amount.Denom, Total: msg.Amount.Amount, Allocated: sdkmath.ZeroInt(),
	}); err != nil {
		return "", err
	}
	if err := k.pay(ctx, payer, beneficiary, msg.Amount); err != nil {
		return "", err
	}
	emit(ctx, types.EventTransferred, id, msg.OperationId, attribute(types.AttributeRecipient, msg.Beneficiary),
		attribute(types.AttributeAmount, msg.Amount.Amount.String()), attribute(types.AttributeUnit, msg.Amount.Denom))
	return id, nil
}

// pay sends an amount to a beneficiary. The community pool keeps a ledger, so
// it is paid through x/distribution, which credits it. The credit must be
// backed, and a send restriction can redirect a transfer without an error.
func (k *Keeper) pay(ctx sdk.Context, payer, beneficiary sdk.AccAddress, amount sdk.Coin) error {
	if !beneficiary.Equals(types.CommunityPoolAddress()) {
		return k.bank.SendCoins(ctx, payer, beneficiary, sdk.NewCoins(amount))
	}
	before := k.bank.GetBalance(ctx, beneficiary, amount.Denom).Amount
	if err := k.pool.FundCommunityPool(ctx, sdk.NewCoins(amount), payer); err != nil {
		return err
	}
	if arrived := k.bank.GetBalance(ctx, beneficiary, amount.Denom).Amount.Sub(before); !arrived.Equal(amount.Amount) {
		return errorsmod.Wrapf(sdkerrors.ErrLogic, "the community pool received %s instead of %s", arrived, amount)
	}
	return nil
}

// recordRemittance allocates a transfer to waterfall tiers. A tier is only
// satisfied by a transfer to its own recipient, and only up to what it is due.
func (k *Keeper) recordRemittance(ctx sdk.Context, msg *types.MsgRecordRemittance) (sdkmath.Int, []string, error) {
	none := sdkmath.ZeroInt()
	params, err := k.Params.Get(ctx)
	if err != nil {
		return none, nil, err
	}
	t, err := k.Transfers.Get(ctx, msg.TransferId)
	if err != nil {
		return none, nil, notFound(err, "transfer", msg.TransferId)
	}
	if msg.Servicer != t.Servicer {
		return none, nil, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s can allocate transfer %s", t.Servicer, t.Id)
	}
	use, err := k.source(ctx, t.Id)
	if err != nil {
		return none, nil, err
	}
	if err := checkAllocations(msg.Allocations, params); err != nil {
		return none, nil, err
	}
	for _, alloc := range msg.Allocations {
		o, err := k.funded(ctx, alloc.Obligation, msg.Servicer)
		if err != nil {
			return none, nil, err
		}
		if !types.OrZero(alloc.SettlementAmount).IsZero() || alloc.Conversion != "" {
			return none, nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a remittance has no conversion")
		}
		if int(alloc.Tier) >= len(o.Terms.Waterfall) {
			return none, nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "obligation %s has no tier %d", o.Id, alloc.Tier)
		}
		if recipient := o.Terms.Waterfall[alloc.Tier].Recipient; t.Beneficiary != recipient || t.Amount.Denom != o.Terms.SettlementDenom {
			return none, nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "transfer %s paid %s to %s, and tier %d of %s is owed %s by %s",
				t.Id, t.Amount.Denom, t.Beneficiary, alloc.Tier, o.Id, o.Terms.SettlementDenom, recipient)
		}
		if use.Allocated.Add(alloc.Amount).GT(use.Total) {
			return none, nil, errorsmod.Wrapf(pledgeway.ErrInsufficient, "transfer %s has %s left", t.Id, use.Total.Sub(use.Allocated))
		}
		paid, err := k.paid(ctx, o)
		if err != nil {
			return none, nil, err
		}
		due := types.Due(o.Terms.Waterfall, o.Collected)[alloc.Tier]
		now := paid[alloc.Tier].Add(alloc.Amount)
		if now.GT(due) {
			return none, nil, errorsmod.Wrapf(pledgeway.ErrInsufficient, "tier %d of %s is due %s and was paid %s", alloc.Tier, o.Id, due, paid[alloc.Tier])
		}
		alloc.SettlementAmount, alloc.Entry = none, o.NextEntry
		if _, err := k.post(ctx, &o, types.JournalEntry{
			Kind: types.EntryKind_ENTRY_KIND_REMITTED, Unit: t.Amount.Denom, Amount: alloc.Amount, Party: t.Beneficiary,
			Reference: t.Id, Effect: &t.Effect, Tier: alloc.Tier,
		}); err != nil {
			return none, nil, err
		}
		if err := k.Paid.Set(ctx, collections.Join(o.Id, alloc.Tier), now); err != nil {
			return none, nil, err
		}
		o.Remitted = o.Remitted.Add(alloc.Amount)
		if err := k.save(ctx, o); err != nil {
			return none, nil, err
		}
		if err := k.allocate(ctx, &use, alloc); err != nil {
			return none, nil, err
		}
		emit(ctx, types.EventProceedsRemitted, o.Id, msg.OperationId, attribute(types.AttributeSource, t.Id), attribute(types.AttributeTier, types.Sequence(uint64(alloc.Tier))),
			attribute(types.AttributeRecipient, t.Beneficiary), attribute(types.AttributeAmount, alloc.Amount.String()), attribute(types.AttributeUnit, t.Amount.Denom))
	}
	if err := k.SourceUses.Set(ctx, t.Id, use); err != nil {
		return none, nil, err
	}
	closed, err := k.closeEach(ctx, msg.Allocations, msg.OperationId)
	return use.Total.Sub(use.Allocated), closed, err
}
