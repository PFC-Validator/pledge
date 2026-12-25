package keeper

import (
	"errors"
	"strconv"
	"strings"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/vaults/types"
)

// Reasons why a pool has no value now. Clients match on them, so they never
// change.
const (
	ReasonLoanOverdue  = "loan_overdue"
	ReasonPriceMissing = "price_missing"
	ReasonPriceStale   = "price_stale"
)

func unpriced(reason, format string, args ...any) error {
	return pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrHeld, format, args...), reason)
}

// price returns the reference price of a holding, if it is usable now.
func (k *Keeper) price(ctx sdk.Context, p types.Pool, i int) (expected.ReferencePrice, error) {
	h, now := p.Terms.Holdings[i], ctx.BlockTime().Unix()
	q, err := k.prices.ReferencePrice(ctx, h.Denom, p.Terms.Denom)
	switch {
	case errors.Is(err, pledgeway.ErrNotFound) || errors.Is(err, pledgeway.ErrHeld):
		return q, unpriced(ReasonPriceMissing, "%s has no price: %v", h.Denom, err)
	case err != nil:
		return q, err
	case q.Mantissa.IsNil() || !q.Mantissa.IsPositive() || q.Mantissa.GT(types.MaxAmount) || q.Scale > types.MaxPriceScale:
		return q, unpriced(ReasonPriceMissing, "the price of %s is unusable", h.Denom)
	case q.ObservedUnixTime > now || now-q.ObservedUnixTime > h.MaxPriceAgeSeconds:
		return q, unpriced(ReasonPriceStale, "the price of %s is from %d", h.Denom, q.ObservedUnixTime)
	}
	return q, nil
}

// value returns what the pool's shares own, and the time of the oldest price
// in it. While a loan is overdue its worth is unknown, and nobody may enter or
// leave at the old one.
func (k *Keeper) value(ctx sdk.Context, p types.Pool) (types.Value, int64, error) {
	now := ctx.BlockTime().Unix()
	if p.Principal.IsPositive() {
		if err := k.Lines.Walk(ctx, collections.NewPrefixedPairRange[string, string](p.Id), func(_ pairKey, l types.Line) (bool, error) {
			if l.Overdue(now) {
				return true, unpriced(ReasonLoanOverdue, "the loan of %s is overdue", l.Borrower)
			}
			return false, nil
		}); err != nil {
			return types.Value{}, 0, err
		}
	}
	oldest, prices := now, make([]expected.ReferencePrice, len(p.Holdings))
	for i, h := range p.Holdings {
		if h.Amount.IsZero() {
			continue
		}
		q, err := k.price(ctx, p, i)
		if err != nil {
			return types.Value{}, 0, err
		}
		prices[i], oldest = q, min(oldest, q.ObservedUnixTime)
	}
	v, err := p.Value(prices)
	return v, oldest, err
}

// settleDeposit turns a pending deposit into shares, or gives it back when it
// misses the owner's bound or a limit of the pool. A deposit that settles in
// its own transaction fails instead.
func (k *Keeper) settleDeposit(ctx sdk.Context, p *types.Pool, r *types.Request, v *types.Value) error {
	amount := r.Remaining
	shares, err := p.SharesFor(amount, *v)
	reason := ""
	switch {
	case err != nil || p.TotalShares.Add(shares).GT(types.MaxShares):
		reason = "share_limit"
	case p.DepositsClosed:
		reason = "deposits_closed"
	case p.TotalShares.IsPositive() && v.Low.IsZero():
		// The old shares are worth nothing and would take part of it.
		reason = "insolvent"
	case v.High.Add(amount).GT(p.Terms.MaxAssets):
		reason = "pool_full"
	case shares.IsZero() || shares.LT(r.MinOut):
		reason = "below_minimum"
	}
	if reason != "" {
		if r.DueUnixTime == r.RequestedUnixTime {
			return pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrLimit, "the deposit would buy %s shares: %s", shares, reason), reason)
		}
		r.State = types.RequestState_REQUEST_STATE_RETURNED
		return k.giveBack(ctx, p, r, reason)
	}
	if err := k.changeShares(ctx, p.Id, r.Owner, shares, zero()); err != nil {
		return err
	}
	p.PendingDeposits, p.Cash = p.PendingDeposits.Sub(amount), p.Cash.Add(amount)
	p.TotalShares = p.TotalShares.Add(shares)
	v.Low, v.High = v.Low.Add(amount), v.High.Add(amount)
	r.Remaining, r.Out, r.MinOut = zero(), shares, zero()
	r.State, r.ClosedHeight = types.RequestState_REQUEST_STATE_SETTLED, ctx.BlockHeight()
	emitSettled(ctx, *r, amount, shares)
	return nil
}

// settleExit prices as many shares as the pool's cash can pay. What it owes
// for them then no longer depends on the pool's value. It changes nothing when
// there is too little cash for even a part.
func (k *Keeper) settleExit(ctx sdk.Context, p *types.Pool, r *types.Request, v *types.Value) error {
	amount, err := p.AmountFor(r.Remaining, *v)
	if err != nil {
		return err
	}
	if amount.IsZero() || amount.LT(r.MinOut) {
		if r.DueUnixTime == r.RequestedUnixTime {
			return pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrLimit, "the shares are worth %s", amount), "below_minimum")
		}
		r.State = types.RequestState_REQUEST_STATE_RETURNED
		return k.giveBack(ctx, p, r, "below_minimum")
	}
	shares := r.Remaining
	if amount.GT(p.Cash) {
		amount = p.Cash
		if amount.LT(p.Terms.MinDeposit) {
			return nil
		}
		if shares, err = p.SharesToPay(amount, *v); err != nil {
			return err
		}
		if shares.GTE(r.Remaining) {
			return nil
		}
	}
	if err := k.changeShares(ctx, p.Id, r.Owner, shares.Neg(), shares.Neg()); err != nil {
		return err
	}
	p.Cash, p.Payable = p.Cash.Sub(amount), p.Payable.Add(amount)
	p.TotalShares = p.TotalShares.Sub(shares)
	v.Low, v.High = v.Low.Sub(amount), v.High.Sub(amount)
	r.Remaining, r.Out, r.Payable = r.Remaining.Sub(shares), r.Out.Add(amount), r.Payable.Add(amount)
	r.MinOut = sdkmath.MaxInt(r.MinOut.Sub(amount), zero())
	if r.Remaining.IsZero() {
		r.State, r.ClosedHeight = types.RequestState_REQUEST_STATE_SETTLED, ctx.BlockHeight()
	}
	emitSettled(ctx, *r, shares, amount)
	return nil
}

func emitSettled(ctx sdk.Context, r types.Request, given, received sdkmath.Int) {
	emit(ctx, types.EventRequestSettled, r.Pool,
		attribute(types.AttributeRequest, strconv.FormatUint(r.Id, 10)),
		attribute(types.AttributeKind, kindName(r.Kind)),
		attribute(types.AttributeOperationID, r.OperationId),
		attribute(types.AttributeOwner, r.Owner),
		attribute(types.AttributeAmount, given.String()),
		attribute(types.AttributeReceived, received.String()),
		attribute(types.AttributeRemaining, r.Remaining.String()))
}

func kindName(kind types.RequestKind) string {
	return strings.ToLower(strings.TrimPrefix(kind.String(), "REQUEST_KIND_"))
}

// giveBack returns what is left of a request whose state the caller has set.
// Shares are free again at once and coins become payable.
func (k *Keeper) giveBack(ctx sdk.Context, p *types.Pool, r *types.Request, reason string) error {
	left := r.Remaining
	if r.Kind == types.RequestKind_REQUEST_KIND_DEPOSIT {
		p.PendingDeposits, p.Payable = p.PendingDeposits.Sub(left), p.Payable.Add(left)
		r.Payable = r.Payable.Add(left)
	} else if err := k.changeShares(ctx, p.Id, r.Owner, zero(), left.Neg()); err != nil {
		return err
	}
	r.Remaining, r.ClosedHeight = zero(), ctx.BlockHeight()
	emit(ctx, types.EventRequestClosed, r.Pool,
		attribute(types.AttributeRequest, strconv.FormatUint(r.Id, 10)),
		attribute(types.AttributeKind, kindName(r.Kind)),
		attribute(types.AttributeOperationID, r.OperationId),
		attribute(types.AttributeOwner, r.Owner),
		attribute(types.AttributeAmount, left.String()),
		attribute(types.AttributeReason, reason))
	return nil
}

// settlePool settles the pool's due requests in order, deposits first, since
// they bring cash for the exits. It stops a queue at the first request that
// has to wait, so no one overtakes. With no gas for payments it leaves what it
// prices payable. It returns how many requests it changed.
func (k *Keeper) settlePool(ctx sdk.Context, id string, most int, paymentGas uint64) (int, error) {
	p, err := k.pool(ctx, id)
	if err != nil {
		return 0, err
	}
	v, priced, err := k.value(ctx, p)
	if errors.Is(err, pledgeway.ErrHeld) || errors.Is(err, pledgeway.ErrLimit) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	settled := 0
	for _, kind := range []types.RequestKind{types.RequestKind_REQUEST_KIND_DEPOSIT, types.RequestKind_REQUEST_KIND_EXIT} {
		for settled < most {
			r, found, err := k.head(ctx, id, kind)
			if err != nil {
				return settled, err
			}
			if !found || r.DueUnixTime > priced {
				break
			}
			before := r.Remaining
			if kind == types.RequestKind_REQUEST_KIND_DEPOSIT {
				err = k.settleDeposit(ctx, &p, &r, &v)
			} else {
				err = k.settleExit(ctx, &p, &r, &v)
			}
			if err != nil {
				return settled, err
			}
			if r.Remaining.Equal(before) {
				break
			}
			settled++
			if paymentGas > 0 && r.Payable.IsPositive() {
				if err := guarded(ctx, paymentGas, func(ctx sdk.Context) error { return k.payRequest(ctx, &p, &r) }); err != nil {
					emit(ctx, types.EventPaymentDeferred, p.Id,
						attribute(types.AttributeRequest, strconv.FormatUint(r.Id, 10)),
						attribute(types.AttributeOwner, r.Owner),
						attribute(types.AttributeAmount, r.Payable.String()),
						attribute(types.AttributeReason, strings.Join(pledgeway.Reasons(err), ",")))
				}
			}
			if err := k.setRequest(ctx, r); err != nil {
				return settled, err
			}
			if r.IsPending() {
				break
			}
		}
	}
	return settled, k.setPool(ctx, p)
}

// EndBlocker settles what is due, within the limits of a block. It takes the
// waiting pools in turn. One that fails is left as it was and does not stop
// the others.
func (k *Keeper) EndBlocker(ctx sdk.Context) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	pools, err := k.nextPools(ctx, int(params.MaxBlockPools))
	if err != nil {
		return err
	}
	left := int(params.MaxBlockSettlements)
	for i, id := range pools {
		if left == 0 {
			return k.NextPool.Set(ctx, pools[i])
		}
		if err := atomic(ctx, func(ctx sdk.Context) error {
			settled, err := k.settlePool(ctx, id, left, params.PaymentGas)
			if err != nil {
				return err
			}
			left -= settled
			return k.dropIdle(ctx, id)
		}); err != nil {
			ctx.Logger().Error("cannot settle a pool", "pool", id, "error", err)
		}
	}
	return nil
}

// nextPools returns the pools whose turn it is, and moves the turn on.
func (k *Keeper) nextPools(ctx sdk.Context, most int) ([]string, error) {
	start, err := k.NextPool.Get(ctx)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return nil, err
	}
	var pools []string
	ranges := []*collections.Range[string]{new(collections.Range[string]).StartInclusive(start)}
	if start != "" {
		ranges = append(ranges, new(collections.Range[string]).EndExclusive(start))
	}
	for _, r := range ranges {
		if err := k.WaitingPools.Walk(ctx, r, func(id string) (bool, error) {
			pools = append(pools, id)
			return len(pools) > most, nil
		}); err != nil {
			return nil, err
		}
		if len(pools) > most {
			return pools[:most], k.NextPool.Set(ctx, pools[most])
		}
	}
	return pools, nil
}

// dropIdle forgets a pool that has nothing waiting.
func (k *Keeper) dropIdle(ctx sdk.Context, id string) error {
	for _, kind := range []types.RequestKind{types.RequestKind_REQUEST_KIND_DEPOSIT, types.RequestKind_REQUEST_KIND_EXIT} {
		if _, found, err := k.head(ctx, id, kind); err != nil || found {
			return err
		}
	}
	return k.WaitingPools.Remove(ctx, id)
}
