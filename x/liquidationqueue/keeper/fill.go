package keeper

import (
	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/liquidationqueue/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/exact"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/pledgeway/market"
)

// maxAmount is the largest amount a request may state.
var maxAmount = exact.MaxAmount()

// maxPrice bounds both halves of a price, so that no product with an amount
// and a discount overflows.
var maxPrice = exact.MulDiv(maxAmount, exact.Pow10(24), sdkmath.OneInt())

// For returns the handle of one module. The application calls it while it
// wires the keepers and gives each module only its own.
func (k *Keeper) For(module string) expected.LiquidationQueue { return handle{k, module} }

type handle struct {
	*Keeper
	module string
}

func (h handle) Quote(ctx sdk.Context, req expected.LiquidationSale) (types.Fill, error) {
	q, err := h.accepted(ctx, req)
	if err != nil {
		return types.Fill{}, err
	}
	f, _, err := h.plan(ctx, q, req)
	return f, err
}

func (h handle) Fill(ctx sdk.Context, req expected.LiquidationSale, deliver expected.CollateralDelivery) (f types.Fill, err error) {
	err = market.Atomic(ctx, func(ctx sdk.Context) (err error) {
		q, err := h.accepted(ctx, req)
		if err != nil {
			return err
		}
		f, err = h.fill(ctx, q, req, deliver)
		return err
	})
	return f, err
}

// accepted returns the queue to the module and market it belongs to.
func (h handle) accepted(ctx sdk.Context, req expected.LiquidationSale) (types.Queue, error) {
	q, err := h.GetQueue(ctx, req.Queue)
	if err != nil {
		return q, err
	}
	if q.Terms.Handler != h.module || q.Terms.Market != req.Market {
		return q, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "queue %s serves market %s of %s, not %.80q of %s", q.Id, q.Terms.Market, q.Terms.Handler, req.Market, h.module)
	}
	return q, nil
}

// plan works out a sale without writing anything. It reads each slot once.
func (k *Keeper) plan(ctx sdk.Context, q types.Queue, req expected.LiquidationSale) (types.Fill, []types.Round, error) {
	fail := func(err error) (types.Fill, []types.Round, error) { return types.Fill{}, nil, err }
	for _, a := range []sdkmath.Int{req.PriceNum, req.PriceDen} {
		if a.IsNil() || !a.IsPositive() || a.GT(maxPrice) {
			return fail(errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a sale needs a positive price"))
		}
	}
	if !exact.Positive(req.MaxCollateral) || !exact.Positive(req.Target) {
		return fail(errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a sale needs a positive target and collateral"))
	}
	zero := sdkmath.ZeroInt()
	f := types.Fill{
		Queue: q.Id, Liquidation: req.Liquidation, Collateral: zero, Proceeds: zero, LiquidatorFee: zero, ReserveFee: zero,
		Liquidator: req.Liquidator, PriceNum: req.PriceNum, PriceDen: req.PriceDen, Height: ctx.BlockHeight(),
	}
	var rounds []types.Round
	collateral, wanted := req.MaxCollateral, q.Terms.Gross(req.Target)
	den := req.PriceDen.MulRaw(types.BasisPoints)
	for slot, discount := range q.Terms.DiscountsBps {
		if discount > req.MaxDiscountBps || len(f.Parts) == int(q.Terms.MaxSlotsPerFill) || !wanted.IsPositive() || collateral.IsZero() {
			break
		}
		r, found, err := k.current(ctx, q.Id, uint32(slot))
		if err != nil {
			return fail(err)
		}
		if !found {
			continue
		}
		// Only whole units are sold. The buyers pay the rounding, which is
		// below one unit of the settlement asset.
		num := req.PriceNum.MulRaw(int64(types.BasisPoints - discount))
		sold := sdkmath.MinInt(collateral, exact.Capped(r.Funds, den, num))
		if sold.IsZero() {
			continue
		}
		cost := exact.CappedUp(sold, num, den)
		if cost.GT(wanted) {
			// The least number of units whose rounded cost reaches it.
			sold = sdkmath.MinInt(sold, exact.Capped(wanted.SubRaw(1), den, num).AddRaw(1))
			cost = exact.CappedUp(sold, num, den)
		}
		r.Buy(sold, cost)
		rounds = append(rounds, r)
		f.Parts = append(f.Parts, types.FillPart{Slot: r.Slot, Round: r.Round, Collateral: sold, Cost: cost})
		f.Collateral, f.Proceeds = f.Collateral.Add(sold), f.Proceeds.Add(cost)
		collateral, wanted = collateral.Sub(sold), wanted.Sub(cost)
	}
	f.LiquidatorFee, f.ReserveFee = q.Terms.Fees(f.Proceeds)
	return f, rounds, nil
}

func (k *Keeper) fill(ctx sdk.Context, q types.Queue, req expected.LiquidationSale, deliver expected.CollateralDelivery) (types.Fill, error) {
	fail := func(err error) (types.Fill, error) { return types.Fill{}, err }
	key := collections.Join(q.Id, req.Liquidation)
	if req.Liquidation == "" || len(req.Liquidation) > pledgeway.MaxOperationIDLength {
		return fail(errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a sale needs a liquidation ID"))
	}
	if has, err := k.Fills.Has(ctx, key); err != nil {
		return fail(err)
	} else if has {
		return fail(errorsmod.Wrapf(pledgeway.ErrConflict, "liquidation %s was sold before", req.Liquidation))
	}
	liquidator, err := pledgeway.Address("liquidator", req.Liquidator)
	if err != nil {
		return fail(err)
	}
	if err := k.backed(ctx, q); err != nil {
		return fail(err)
	}
	f, rounds, err := k.plan(ctx, q, req)
	if err != nil {
		return fail(err)
	}
	if len(f.Parts) == 0 {
		return fail(errorsmod.Wrapf(pledgeway.ErrInsufficient, "queue %s has no active bid that can buy", q.Id))
	}
	for i, r := range rounds {
		q.Active = q.Active.Sub(f.Parts[i].Cost)
		if r.Over {
			q.Active, q.Residual = q.Active.Sub(r.Funds), q.Residual.Add(r.Funds)
		}
		if err := k.setRound(ctx, &q, r); err != nil {
			return fail(err)
		}
	}
	q.Spent, q.Received, q.Collateral = q.Spent.Add(f.Proceeds), q.Received.Add(f.Collateral), q.Collateral.Add(f.Collateral)
	q.Fills++
	if err := k.Fills.Set(ctx, key, f); err != nil {
		return fail(err)
	}
	if err := k.Queues.Set(ctx, q.Id, q); err != nil {
		return fail(err)
	}
	collateral := sdk.NewCoin(q.Terms.CollateralDenom, f.Collateral)
	if err := k.escrow.Expect(ctx, q.Id, collateral, func(ctx sdk.Context) error {
		return deliver(ctx, k.escrow.Address(q.Id), collateral)
	}); err != nil {
		return fail(err)
	}
	fee := sdk.NewCoin(q.Terms.SettlementDenom, f.LiquidatorFee)
	if err := market.Payout(ctx, k.policy, types.ActionPayout, req.Liquidator, req.Liquidator, fee); err != nil {
		return fail(err)
	}
	if err := k.escrow.Pay(ctx, q.Id, liquidator, fee); err != nil {
		return fail(err)
	}
	if err := k.escrow.Pay(ctx, q.Id, req.ProceedsTo, sdk.NewCoin(q.Terms.SettlementDenom, f.Net())); err != nil {
		return fail(err)
	}
	k.emit(ctx, "QueueFilled", q.Id, attr("liquidation", f.Liquidation), attr("collateral", collateral.String()), attr("proceeds", f.Proceeds.String()),
		attr("liquidator_fee", f.LiquidatorFee.String()), attr("reserve_fee", f.ReserveFee.String()))
	return f, k.backed(ctx, q)
}
