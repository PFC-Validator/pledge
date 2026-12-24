package keeper

import (
	"errors"
	"math/big"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	operationalrisk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/exact"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	"github.com/terra-money/core/v2/x/poolguard/types"
)

// addLiquidity adds both assets in the proportion of the reserves, which does
// not change the price.
func (k *Keeper) addLiquidity(ctx sdk.Context, msg *types.MsgAddLiquidity) (types.Receipt, error) {
	fail := func(err error) (types.Receipt, error) { return types.Receipt{}, err }
	if len(msg.MaxAmounts) != 2 {
		return fail(errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "max_amounts needs one amount for each denom"))
	}
	for _, a := range msg.MaxAmounts {
		if err := positive("max_amounts", a); err != nil {
			return fail(err)
		}
	}
	p, err := k.guarded(ctx, msg.Pool, msg.GuardVersion)
	if err != nil {
		return fail(err)
	}
	r := newReceipt(p, types.ActionAdd, msg.Owner, msg.OperationId)
	after := p.Copy()
	var paid []sdkmath.Int
	if p.Shares.IsZero() {
		if after, err = k.start(ctx, p, msg, &r); err != nil {
			return fail(err)
		}
		paid = msg.MaxAmounts
	} else {
		minted := exact.MaxAmount()
		for i, most := range msg.MaxAmounts {
			if !p.Reserves[i].IsPositive() {
				return fail(errorsmod.Wrapf(pledgeway.ErrState, "pool %s has lost all of a reserve", p.Id))
			}
			minted = sdkmath.MinInt(minted, exact.Capped(most, p.Shares, p.Reserves[i]))
		}
		if !minted.IsPositive() {
			return fail(errorsmod.Wrap(pledgeway.ErrInsufficient, "the amounts are too small for a share"))
		}
		for i := range p.Denoms {
			a := exact.MulDivUp(p.Reserves[i], minted, p.Shares)
			paid = append(paid, a)
			after.Reserves[i] = after.Reserves[i].Add(a)
		}
		after.Shares, r.Minted = p.Shares.Add(minted), minted
	}
	for i := range after.Denoms {
		if after.Owed(i).GT(exact.MaxAmount()) || after.Shares.GT(exact.MaxAmount()) {
			return fail(errorsmod.Wrap(pledgeway.ErrLimit, "the pool would hold more than 2^128"))
		}
	}
	if err := proportional(p, after); err != nil {
		return fail(err)
	}
	if err := atLeast("shares", r.Minted, msg.MinShares); err != nil {
		return fail(err)
	}
	r.Paid = positiveCoins(p, paid)
	for i, c := range r.Paid {
		one := r
		one.OperationId += "/" + strconv.Itoa(i)
		if err := k.authorize(ctx, p, one, c); err != nil {
			return fail(err)
		}
	}
	if _, err := k.charge(ctx, &r, true, nil); err != nil {
		return fail(err)
	}
	s, err := k.share(ctx, after, msg.Owner)
	if err != nil {
		return fail(err)
	}
	s.Shares = s.Shares.Add(r.Minted)
	return r, k.finish(ctx, p, after, s, &r)
}

// start takes the first liquidity, whose proportion becomes the price. Only
// the owner can choose it.
func (k *Keeper) start(ctx sdk.Context, p types.Pool, msg *types.MsgAddLiquidity, r *types.Receipt) (types.Pool, error) {
	if msg.Owner != p.Owner {
		return p, errorsmod.Wrapf(pledgeway.ErrUnauthorized, "only %s can start pool %s", p.Owner, p.Id)
	}
	after := p.Copy()
	for i, a := range msg.MaxAmounts {
		if a.LT(p.Guard.Bounds.MinReserves[i]) {
			return p, refuse(types.ReasonFloor, "the pool needs at least %s%s", p.Guard.Bounds.MinReserves[i], p.Denoms[i])
		}
		after.Reserves[i] = a
	}
	a, b := after.Reserves[0].BigInt(), after.Reserves[1].BigInt()
	supply := new(big.Int).Mul(a, b)
	after.Shares = sdkmath.NewIntFromBigInt(supply.Sqrt(supply))
	price := exact.Capped(after.Reserves[1], types.Unit, after.Reserves[0])
	if !price.IsPositive() {
		return p, errorsmod.Wrap(pledgeway.ErrLimit, "the price is out of range")
	}
	after = recentered(after, price)
	after.AverageUnixTime, after.AnchorPrice, after.AnchorHeight = ctx.BlockTime().Unix(), price, ctx.BlockHeight()
	var err error
	if after.MinValue, err = value(after); err != nil {
		return p, err
	}
	if r.PriceAfter, err = after.Price(); err != nil {
		return p, err
	}
	reference, err := k.reference(ctx, p, r)
	if err != nil {
		return p, err
	}
	r.Minted = after.Shares
	return after, within(after, r.PriceAfter, reference)
}

// proportional makes sure that no share holds less of either reserve than
// before.
func proportional(p, after types.Pool) error {
	for i := range p.Denoms {
		if after.Reserves[i].BigInt().Cmp(new(big.Int)) < 0 ||
			new(big.Int).Mul(after.Reserves[i].BigInt(), p.Shares.BigInt()).Cmp(new(big.Int).Mul(p.Reserves[i].BigInt(), after.Shares.BigInt())) < 0 {
			return refuse(types.ReasonInvariant, "the operation would take %s from the other shares", p.Denoms[i])
		}
	}
	return nil
}

// exit burns shares for their part of both reserves. It asks for no price and
// no guard version. If custody is short, the shares bear their part of what is
// missing, so that leaving first is no advantage.
func (k *Keeper) exit(ctx sdk.Context, msg *types.MsgExit) (types.Receipt, error) {
	fail := func(err error) (types.Receipt, error) { return types.Receipt{}, err }
	if err := positive("shares", msg.Shares); err != nil {
		return fail(err)
	}
	if len(msg.MinAmounts) != 2 {
		return fail(errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "min_amounts needs one amount for each denom"))
	}
	p, err := k.load(ctx, msg.Pool)
	if err != nil {
		return fail(err)
	}
	s, err := k.share(ctx, p, msg.Owner)
	if err != nil {
		return fail(err)
	}
	if err := s.Burn(msg.Shares); err != nil {
		return fail(err)
	}
	r := newReceipt(p, types.ActionExit, msg.Owner, msg.OperationId)
	r.Burned = msg.Shares
	after := p.Copy()
	after.Shares = p.Shares.Sub(msg.Shares)
	received := make([]sdkmath.Int, 2)
	for i := range p.Denoms {
		missing := sdkmath.MinInt(p.Reserves[i], k.gap(ctx, p, i))
		received[i] = exact.MulDiv(p.Reserves[i].Sub(missing), msg.Shares, p.Shares)
		lost := exact.MulDiv(missing, msg.Shares, p.Shares)
		after.Reserves[i] = p.Reserves[i].Sub(received[i]).Sub(lost)
		after.Losses[i] = p.Losses[i].Add(lost)
		if err := atLeast(p.Denoms[i], received[i], msg.MinAmounts[i]); err != nil {
			return fail(err)
		}
	}
	if err := proportional(p, after); err != nil {
		return fail(err)
	}
	if r.Received = positiveCoins(p, received); len(r.Received) == 0 {
		return fail(errorsmod.Wrap(pledgeway.ErrInsufficient, "the shares are too few to get anything for them"))
	}
	return r, k.payOut(ctx, p, after, s, &r)
}

// payOut pays what already belongs to an account.
func (k *Keeper) payOut(ctx sdk.Context, p, after types.Pool, s types.Share, r *types.Receipt) error {
	for _, c := range r.Received {
		if err := market.Payout(ctx, k.policy, r.Action, r.Account, r.Account, c); err != nil {
			return err
		}
	}
	if _, err := k.charge(ctx, r, false, nil); err != nil {
		return err
	}
	return k.finish(ctx, p, after, s, r)
}

func (k *Keeper) claimFees(ctx sdk.Context, msg *types.MsgClaimFees) (types.Receipt, error) {
	fail := func(err error) (types.Receipt, error) { return types.Receipt{}, err }
	p, err := k.load(ctx, msg.Pool)
	if err != nil {
		return fail(err)
	}
	s, err := k.share(ctx, p, msg.Owner)
	if err != nil {
		return fail(err)
	}
	r, after := newReceipt(p, types.ActionClaimFees, msg.Owner, msg.OperationId), p.Copy()
	if r.Received = positiveCoins(p, s.Owed); len(r.Received) == 0 {
		return fail(errorsmod.Wrap(pledgeway.ErrState, "there are no fees to claim"))
	}
	for i := range p.Denoms {
		after.Fees[i], s.Owed[i] = p.Fees[i].Sub(s.Owed[i]), sdkmath.ZeroInt()
	}
	return r, k.payOut(ctx, p, after, s, &r)
}

// observe reports the pool to its scope. Signals that the scope does not have,
// or expects from someone else, are left out.
func (k *Keeper) observe(ctx sdk.Context, id string) ([]string, error) {
	p, err := k.load(ctx, id)
	if err != nil {
		return nil, err
	}
	if p.ObservedHeight == ctx.BlockHeight() {
		return nil, errorsmod.Wrap(pledgeway.ErrState, "this block already has an observation of the pool")
	}
	p.ObservedHeight = ctx.BlockHeight()
	if err := k.Pools.Set(ctx, id, p); err != nil {
		return nil, err
	}
	now, gap := ctx.BlockTime().Unix(), sdkmath.ZeroInt()
	for i := range p.Denoms {
		if missing := k.gap(ctx, p, i); missing.IsPositive() {
			gap = sdkmath.MaxInt(gap, exact.MulDivUp(missing, sdkmath.NewInt(types.BasisPoints), p.Owed(i)))
		}
	}
	list := []operationalrisk.Observation{{Signal: types.SignalReserveGap, Unit: types.GapUnit, ObservedUnixTime: now, Value: gap}}
	price, priceErr := p.Price()
	// Without a usable reference the scope's own rule for a stale signal
	// applies.
	if p.Guard.Bounds.NoReferenceReason == "" {
		var r types.Receipt
		if reference, err := k.reference(ctx, p, &r); err == nil {
			list = append(list, operationalrisk.Observation{Signal: types.SignalReferencePrice, Unit: types.PriceUnit, ObservedUnixTime: r.Reference.ObservedUnixTime, Value: sdkmath.MinInt(*reference, exact.MaxAmount())})
			// An empty pool has no price of its own. Its first liquidity has to
			// meet the reference, and needs the signal to be there.
			if p.Shares.IsZero() {
				price, priceErr = *reference, nil
			}
		} else if !errors.Is(err, pledgeway.ErrHeld) {
			return nil, err
		}
	}
	if priceErr == nil {
		list = append(list, operationalrisk.Observation{Signal: types.SignalPoolPrice, Unit: types.PriceUnit, ObservedUnixTime: now, Value: sdkmath.MinInt(price, exact.MaxAmount())})
	}
	commitment, err := p.Digest(ctx.ChainID())
	if err != nil {
		return nil, err
	}
	var accepted []string
	for _, o := range list {
		o.SchemaVersion, o.Revision, o.Commitment = 1, uint64(ctx.BlockHeight()), commitment
		outcome, err := k.risk.Observe(ctx, scope(id), o)
		switch {
		case errors.Is(err, pledgeway.ErrNotAllowed) || errors.Is(err, pledgeway.ErrUnauthorized):
		case err != nil:
			return nil, err
		case outcome != operationalrisk.SignalOutcome_SIGNAL_OUTCOME_UNSPECIFIED:
			accepted = append(accepted, o.Signal)
		}
	}
	return accepted, nil
}

// reconcile writes off what custody does not have and commits to the state
// that is left. The loss is on every share alike.
func (k *Keeper) reconcile(ctx sdk.Context, id string) (commitment []byte, writtenOff []sdk.Coin, err error) {
	fail := func(err error) ([]byte, []sdk.Coin, error) { return nil, nil, err }
	p, err := k.load(ctx, id)
	if err != nil {
		return fail(err)
	}
	lost := make([]sdkmath.Int, 2)
	for i := range p.Denoms {
		lost[i] = k.gap(ctx, p, i)
		if lost[i].GT(p.Reserves[i]) {
			return fail(errorsmod.Wrapf(pledgeway.ErrInsufficient, "custody of pool %s does not even cover the fees in %s", id, p.Denoms[i]))
		}
		p.Reserves[i], p.Losses[i] = p.Reserves[i].Sub(lost[i]), p.Losses[i].Add(lost[i])
	}
	writtenOff = positiveCoins(p, lost)
	if len(writtenOff) > 0 && p.Reserves[0].IsPositive() && p.Reserves[1].IsPositive() {
		left, err := value(p)
		if err != nil {
			return fail(err)
		}
		p.MinValue = sdkmath.MinInt(p.MinValue, left)
	}
	if err := k.Pools.Set(ctx, id, p); err != nil {
		return fail(err)
	}
	if commitment, err = p.Digest(ctx.ChainID()); err != nil {
		return fail(err)
	}
	emit(ctx, "PoolReconciled", id, attr("written_off", sdk.Coins(writtenOff).String()))
	return commitment, writtenOff, k.risk.Reconcile(ctx, scope(id), commitment, ctx.BlockHeight(), 0)
}

func (k *Keeper) receipt(ctx sdk.Context, pool string, id uint64) (types.Receipt, error) {
	r, err := k.Receipts.Get(ctx, collections.Join(pool, id))
	return r, market.NotFound(err, "receipt", id)
}
