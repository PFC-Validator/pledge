package keeper

import (
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/vaults/types"
)

// Trade exchanges the pool's own denom for a holding, or back. The manager
// chooses the counterparty, so the terms bound what a bad one can cost: how
// far from the reference price, how much in a day, and how much of a holding.
func (k *Keeper) Trade(ctx sdk.Context, msg *types.MsgTrade) (*types.MsgTradeResponse, error) {
	for _, c := range []sdk.Coin{msg.Pay, msg.Receive} {
		if err := types.ValidateAmount(c.Amount); err != nil {
			return nil, err
		}
	}
	res := new(types.MsgTradeResponse)
	return res, k.once(ctx, msg.Manager, msg.OperationId, msg, res, func(ctx sdk.Context) error {
		p, err := k.managed(ctx, msg.Manager, msg.Pool)
		if err != nil {
			return err
		}
		if _, err := pledgeway.Address("counterparty", msg.Counterparty); err != nil {
			return err
		}
		buys := msg.Pay.Denom == p.Terms.Denom
		holding := msg.Pay.Denom
		if buys {
			holding = msg.Receive.Denom
		}
		i := p.HoldingIndex(holding)
		if i < 0 || !buys && msg.Receive.Denom != p.Terms.Denom {
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "pool %s cannot trade %s for %s", p.Id, msg.Pay.Denom, msg.Receive.Denom)
		}
		price, err := k.price(ctx, p, i)
		if err != nil {
			return err
		}
		h := &p.Holdings[i]
		paid, received := msg.Pay.Amount, msg.Receive.Amount
		if buys {
			if err := k.exitsWait(ctx, p); err != nil {
				return err
			}
			worth, err := types.Worth(received, price)
			if err != nil {
				return err
			}
			p.Cash, h.Amount, received = p.Cash.Sub(paid), h.Amount.Add(received), worth.Low
		} else {
			worth, err := types.Worth(paid, price)
			if err != nil {
				return err
			}
			p.Cash, h.Amount, paid = p.Cash.Add(received), h.Amount.Sub(paid), worth.High
		}
		if p.Cash.IsNegative() || h.Amount.IsNegative() {
			return errorsmod.Wrapf(pledgeway.ErrInsufficient, "pool %s does not have %s", p.Id, msg.Pay)
		}
		if received.MulRaw(types.BasisPoints).LT(paid.MulRaw(int64(types.BasisPoints - p.Terms.MaxSlippageBps))) {
			return errorsmod.Wrapf(pledgeway.ErrLimit, "the pool would give %s for %s in value", paid, received)
		}
		if err := p.Trade(ctx.BlockTime().Unix(), paid); err != nil {
			return err
		}
		if buys {
			if err := k.checkWeight(ctx, p, i, price); err != nil {
				return err
			}
		}
		if err := k.authorize(ctx, p.Id, expected.ActionVaultTrade, msg.Manager, msg.Counterparty, msg.Pay, msg.Manager+"/"+msg.OperationId); err != nil {
			return err
		}
		if err := k.collect(ctx, &p, msg.Counterparty, msg.Receive); err != nil {
			return err
		}
		if err := k.pay(ctx, &p, msg.Counterparty, msg.Pay); err != nil {
			return err
		}
		emit(ctx, types.EventTraded, p.Id,
			attribute(types.AttributeOperationID, msg.OperationId), attribute(types.AttributeAccount, msg.Counterparty),
			attribute(types.AttributeAmount, msg.Pay.String()), attribute(types.AttributeReceived, msg.Receive.String()))
		return k.setPool(ctx, p)
	})
}

// checkWeight bounds a holding's part of the pool after a purchase.
func (k *Keeper) checkWeight(ctx sdk.Context, p types.Pool, i int, price expected.ReferencePrice) error {
	v, _, err := k.value(ctx, p)
	if err != nil {
		return err
	}
	worth, err := types.Worth(p.Holdings[i].Amount, price)
	if err != nil {
		return err
	}
	if most := p.Terms.Holdings[i].MaxWeightBps; worth.High.MulRaw(types.BasisPoints).GT(v.Low.MulRaw(int64(most))) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "%s may be %d basis points of pool %s", p.Holdings[i].Denom, most, p.Id)
	}
	return nil
}
