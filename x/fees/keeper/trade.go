package keeper

import (
	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/fees/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
)

const (
	tradeModule = "marketexecution"
	tradeAction = "trade"
)

type tradeFees struct{ k *Keeper }

// TradeFees returns the handle of x/marketexecution, which checks the signed
// fee itself and pays from its clearing account.
func (k *Keeper) TradeFees() expected.TradeFees {
	k.collectors[tradeModule] = true
	return tradeFees{k}
}

func (t tradeFees) TradeFee(ctx sdk.Context, market string) (uint64, uint32, error) {
	active, _, err := t.k.schedules(ctx)
	return active.Revision, active.Resolve(tradeModule, tradeAction, market).RateBps, err
}

// CreditTradeFee takes the fee of one fill. The fee has to be what the signed
// revision makes of everything the order has settled. An order whose rate has
// changed since it was signed is refused, and its owner signs again.
func (t tradeFees) CreditTradeFee(ctx sdk.Context, from sdk.AccAddress, fee expected.TradeFeeCredit) error {
	c := types.Charge{Module: tradeModule, Action: tradeAction, Instance: fee.Market, Operation: fee.Operation, Fill: fee.Fill,
		Payer: from.String(), Basis: fee.Basis}.Normalize()
	if err := c.Validate(); err != nil {
		return err
	}
	if err := types.CheckAmount("fee", fee.Amount); err != nil {
		return err
	}
	return atomically(ctx, func(ctx sdk.Context) error { return t.k.creditTrade(ctx, from, c, fee) })
}

func (k *Keeper) creditTrade(ctx sdk.Context, from sdk.AccAddress, c types.Charge, fee expected.TradeFeeCredit) error {
	active, _, err := k.schedules(ctx)
	if err != nil {
		return err
	}
	var signed types.Schedule
	if fee.Revision != 0 {
		if signed, err = k.Schedules.Get(ctx, fee.Revision); err != nil {
			return errorsmod.Wrapf(pledgeway.ErrNotFound, "fee schedule %d", fee.Revision)
		}
	}
	rule, now := signed.Resolve(c.Module, c.Action, c.Instance), active.Resolve(c.Module, c.Action, c.Instance)
	if fee.Revision > active.Revision || rule.RateBps != now.RateBps {
		return errorsmod.Wrapf(pledgeway.ErrState, "the order was signed for %d basis points in schedule %d, and %d are in force", rule.RateBps, fee.Revision, now.RateBps)
	}
	if rule.Formula == types.Formula_FORMULA_ZERO {
		if !fee.Amount.IsZero() {
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "trades in %s have no fee", c.Instance)
		}
		return nil
	}
	if charged, err := k.Receipts.Has(ctx, collections.Join3(c.Module, c.Operation, c.Fill)); err != nil {
		return err
	} else if charged {
		return used(c)
	}
	key := collections.Join(c.Module, c.Operation)
	series, continued, err := find(ctx, k.Series, key)
	if err != nil {
		return err
	}
	zero := sdk.Coin{Denom: c.Basis.Denom, Amount: sdkmath.ZeroInt()}
	if !continued {
		series = types.Series{Module: c.Module, Operation: c.Operation, Payer: c.Payer, Action: c.Action, Instance: c.Instance,
			Basis: zero, Fee: zero, Revision: fee.Revision}
	} else if series.Payer != c.Payer || series.Instance != c.Instance || series.Basis.Denom != c.Basis.Denom || series.Revision != fee.Revision {
		return used(c)
	}
	paid := series.Fee.Amount
	series.Basis.Amount = series.Basis.Amount.Add(c.Basis.Amount)
	if err := types.CheckAmount("the settled total", series.Basis.Amount); err != nil {
		return err
	}
	if series.Fee, err = rule.Due(series.Basis, series.Basis.Denom); err != nil {
		return err
	}
	if due := series.Fee.Amount.Sub(paid); !due.Equal(fee.Amount) {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "the fee of fill %s is %s and not %s", c.Fill, due, fee.Amount)
	}
	digest, err := c.Digest()
	if err != nil {
		return err
	}
	receipt := types.Receipt{
		Module: c.Module, Action: c.Action, Instance: c.Instance, Operation: c.Operation, Fill: c.Fill, Payer: c.Payer,
		Revision: fee.Revision, Basis: c.Basis, Fee: sdk.Coin{Denom: series.Fee.Denom, Amount: fee.Amount}, Credits: rule.Split(fee.Amount),
		Refunded: sdkmath.ZeroInt(), Outcome: types.Outcome_OUTCOME_COLLECTED, Height: ctx.BlockHeight(), Digest: digest,
	}
	if err := k.Series.Set(ctx, key, series); err != nil {
		return err
	}
	if err := k.finish(ctx, receipt); err != nil {
		return err
	}
	return k.credit(ctx, from, receipt)
}
