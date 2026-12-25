package keeper

import (
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/jobs/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

// payment is money for someone who was not known when it was reserved.
type payment struct {
	reservation string
	purpose     types.Purpose
	// operation is unique for the reservation.
	operation string
	to        string
	amount    sdkmath.Int
	signer    string
}

// pay takes an amount from a job's reservation to the module's account and
// sends it on. x/collateral sees only the module as the recipient, so the
// checks of the real one are made here.
func (k *Keeper) pay(ctx sdk.Context, job types.Job, p payment) error {
	b, err := k.Bindings.Get(ctx, p.reservation)
	if err != nil {
		return err
	}
	if b.Job != job.Id || b.Purpose != p.purpose {
		return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "reservation %s belongs to job %s", p.reservation, b.Job)
	}
	r, err := k.collateral.GetReservation(ctx, p.reservation)
	if err != nil {
		return err
	}
	to, err := pledgeway.Address("recipient", p.to)
	if err != nil {
		return err
	}
	coin := sdk.NewCoin(r.Denom, p.amount)
	if err := k.bank.IsSendEnabledCoins(ctx, coin); err != nil {
		return err
	}
	if k.bank.BlockedAddr(to) || to.Equals(k.address) {
		return errorsmod.Wrapf(sdkerrors.ErrUnauthorized, "%s may not receive funds", p.to)
	}
	decision, err := k.policy.Evaluate(ctx, policytypes.Action{
		Scope: r.Vault, Action: expected.ActionConsume, Principal: job.Owner, Signer: p.signer,
		Denom: r.Denom, Amount: p.amount, Recipient: p.to,
	})
	if err != nil {
		return err
	}
	if err := decision.Err(); err != nil {
		return err
	}
	if _, err := k.collateral.Consume(ctx, expected.ConsumeRequest{
		Handler: expected.HandlerJobPay, Reservation: r.Id, Operation: p.operation, Vault: r.Vault,
		Beneficiary: r.Beneficiary, Denom: r.Denom, Amount: p.amount, Principal: job.Owner, Signer: p.signer,
	}); err != nil {
		return err
	}
	before := k.bank.GetBalance(ctx, to, r.Denom)
	if err := k.bank.SendCoinsFromModuleToAccount(ctx, types.ModuleName, to, sdk.NewCoins(coin)); err != nil {
		return err
	}
	if after := k.bank.GetBalance(ctx, to, r.Denom); !after.Amount.Sub(before.Amount).Equal(p.amount) {
		return errorsmod.Wrapf(sdkerrors.ErrLogic, "%s did not receive exactly %s", p.to, coin)
	}
	return nil
}
