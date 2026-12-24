package keeper

import (
	"math/big"
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	operationalrisk "github.com/terra-money/core/v2/x/operationalrisk/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/exact"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	"github.com/terra-money/core/v2/x/poolguard/curve"
	"github.com/terra-money/core/v2/x/poolguard/types"
)

// curveGas pays for the bisections of one trade, whose number is bounded.
const curveGas = 60_000

func refuse(reason, format string, args ...any) error {
	return pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrNotAllowed, reason+": "+format, args...), reason)
}

func integer(n *big.Int) (sdkmath.Int, error) {
	if n.BitLen() > 250 {
		return sdkmath.Int{}, errorsmod.Wrap(pledgeway.ErrLimit, "a result is out of range")
	}
	return sdkmath.NewIntFromBigInt(n), nil
}

// guarded returns a pool for an operation that the current guard must cover.
func (k *Keeper) guarded(ctx sdk.Context, id string, version uint64) (types.Pool, error) {
	p, err := k.load(ctx, id)
	if err != nil {
		return p, err
	}
	if version != p.Guard.Version {
		return p, refuse(types.ReasonGuardChange, "pool %s is under guard %d and not %d", p.Id, p.Guard.Version, version)
	}
	for i, d := range p.Denoms {
		if gap := k.gap(ctx, p, i); gap.IsPositive() {
			return p, pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrHeld, "%s: pool %s misses %s%s", types.ReasonReserveGap, p.Id, gap, d), types.ReasonReserveGap)
		}
	}
	return p, nil
}

func trading(p types.Pool) error {
	if p.Shares.IsZero() {
		return errorsmod.Wrapf(pledgeway.ErrState, "pool %s has no liquidity", p.Id)
	}
	return nil
}

// fee takes a trade's fee out of an amount and gives the part that is not
// retained to the present shares. off are the reserves that set its rate. It
// returns the whole fee and the part that leaves the reserves.
func fee(p *types.Pool, i int, amount sdkmath.Int, off types.Pool) (all, leaves sdkmath.Int, err error) {
	c := p.Guard.Curve
	all = sdkmath.NewIntFromBigInt(p.At().Fee(amount.BigInt(), off.Big(), c.FeeBps, c.MaxFeeBps, c.FeeGamma))
	leaves = all.Sub(exact.MulDiv(all, sdkmath.NewInt(int64(c.RetainedFeeBps)), sdkmath.NewInt(types.BasisPoints)))
	return all, leaves, p.Credit(i, leaves)
}

// release lowers asset out to the least reserve that holds an invariant, and
// returns what is freed.
func release(p *types.Pool, d *big.Int, out int) (sdkmath.Int, error) {
	least, err := p.At().Reserve(d, p.Big(), out)
	if err != nil {
		return sdkmath.Int{}, errorsmod.Wrap(pledgeway.ErrState, err.Error())
	}
	to, err := integer(least)
	if err != nil {
		return sdkmath.Int{}, err
	}
	freed := p.Reserves[out].Sub(to)
	if !freed.IsPositive() {
		return freed, errorsmod.Wrap(pledgeway.ErrInsufficient, "the amount is too small to get anything for it")
	}
	p.Reserves[out] = to
	return freed, nil
}

func invariant(p types.Pool) (down, up *big.Int, err error) {
	down, up, err = p.At().Invariant(p.Big())
	if err != nil {
		err = errorsmod.Wrap(pledgeway.ErrState, err.Error())
	}
	return down, up, err
}

// swapped works out a sale of an amount of asset in.
func swapped(p types.Pool, in int, amount sdkmath.Int, r *types.Receipt) (types.Pool, error) {
	after, out := p.Copy(), 1-in
	_, d, err := invariant(p)
	if err != nil {
		return p, err
	}
	after.Reserves[in] = after.Reserves[in].Add(amount)
	gross, err := release(&after, d, out)
	if err != nil {
		return p, err
	}
	all, leaves, err := fee(&after, out, gross, after)
	if err != nil {
		return p, err
	}
	received := gross.Sub(all)
	if !received.IsPositive() {
		return p, errorsmod.Wrap(pledgeway.ErrInsufficient, "the amount is too small to get anything for it")
	}
	after.Reserves[out] = after.Reserves[out].Add(all.Sub(leaves))
	r.Paid, r.Received, r.Fees = []sdk.Coin{p.Coin(in, amount)}, []sdk.Coin{p.Coin(out, received)}, []sdk.Coin{p.Coin(out, all)}
	r.Outflow = []sdk.Coin{p.Coin(out, received.Add(leaves))}
	return after, nil
}

// addedOneSided works out shares for one asset. The fee is taken from all of
// it, as if all of it were traded. The new shares can take a part of the other
// asset at once, so that part counts as extracted.
func addedOneSided(p types.Pool, in int, amount sdkmath.Int, r *types.Receipt) (types.Pool, error) {
	after := p.Copy()
	_, d, err := invariant(p)
	if err != nil {
		return p, err
	}
	off := p.Copy()
	off.Reserves[in] = off.Reserves[in].Add(amount)
	all, leaves, err := fee(&after, in, amount, off)
	if err != nil {
		return p, err
	}
	// What is retained belongs to the shares that were there before.
	after.Reserves[in] = after.Reserves[in].Add(amount.Sub(all))
	down, _, err := invariant(after)
	if err != nil {
		return p, err
	}
	supply, err := integer(new(big.Int).Quo(new(big.Int).Mul(p.Shares.BigInt(), down), d))
	if err != nil {
		return p, err
	}
	after.Reserves[in] = after.Reserves[in].Add(all.Sub(leaves))
	r.Minted = supply.Sub(p.Shares)
	if !r.Minted.IsPositive() {
		return p, errorsmod.Wrap(pledgeway.ErrInsufficient, "the amount is too small for a share")
	}
	after.Shares = supply
	r.Paid, r.Fees = []sdk.Coin{p.Coin(in, amount)}, []sdk.Coin{p.Coin(in, all)}
	r.Outflow = []sdk.Coin{p.Coin(1-in, exact.MulDivUp(p.Reserves[1-in], r.Minted, supply))}
	return after, nil
}

// exitedOneSided works out one asset for shares.
func exitedOneSided(p types.Pool, out int, shares sdkmath.Int, r *types.Receipt) (types.Pool, error) {
	after := p.Copy()
	after.Shares = p.Shares.Sub(shares)
	if !after.Shares.IsPositive() {
		return p, errorsmod.Wrap(pledgeway.ErrState, "the last shares can only leave in proportion")
	}
	_, d, err := invariant(p)
	if err != nil {
		return p, err
	}
	target := curve.Up(new(big.Int).Mul(d, after.Shares.BigInt()), p.Shares.BigInt())
	gross, err := release(&after, target, out)
	if err != nil {
		return p, err
	}
	all, leaves, err := fee(&after, out, gross, after)
	if err != nil {
		return p, err
	}
	received := gross.Sub(all)
	if !received.IsPositive() {
		return p, errorsmod.Wrap(pledgeway.ErrInsufficient, "the shares are too few to get anything for them")
	}
	after.Reserves[out] = after.Reserves[out].Add(all.Sub(leaves))
	r.Burned = shares
	r.Received, r.Fees = []sdk.Coin{p.Coin(out, received)}, []sdk.Coin{p.Coin(out, all)}
	r.Outflow = []sdk.Coin{p.Coin(out, received.Add(leaves))}
	return after, nil
}

// check decides whether a pool may go from one state to another through a
// trade, whatever computed it. It follows the average price with the center
// and returns the state that is left. Nothing has moved yet.
func (k *Keeper) check(ctx sdk.Context, p, after types.Pool, r *types.Receipt) (types.Pool, error) {
	fail := func(err error) (types.Pool, error) { return p, err }
	ctx.GasMeter().ConsumeGas(curveGas, "pool curve")
	b := p.Guard.Bounds
	for i := range after.Denoms {
		if after.Owed(i).GT(exact.MaxAmount()) || after.Shares.GT(exact.MaxAmount()) {
			return fail(errorsmod.Wrap(pledgeway.ErrLimit, "the pool would hold more than 2^128"))
		}
		if after.Reserves[i].LT(b.MinReserves[i]) {
			return fail(refuse(types.ReasonFloor, "%s%s would be left and %s must be", after.Reserves[i], after.Denoms[i], b.MinReserves[i]))
		}
	}
	// No trade may lower what a share holds of the invariant.
	_, was, err := invariant(p)
	if err != nil {
		return fail(err)
	}
	is, _, err := invariant(after)
	if err != nil {
		return fail(err)
	}
	if new(big.Int).Mul(is, p.Shares.BigInt()).Cmp(new(big.Int).Mul(was, after.Shares.BigInt())) < 0 {
		return fail(refuse(types.ReasonInvariant, "the operation would take from the invariant"))
	}
	for _, out := range r.Outflow {
		i, err := p.Index(out.Denom)
		if err != nil {
			return fail(err)
		}
		if out.Amount.MulRaw(types.BasisPoints).GT(p.Reserves[i].MulRaw(int64(b.MaxOutflowBps))) {
			return fail(refuse(types.ReasonOutflow, "%s is more than %d bps of the reserve", out, b.MaxOutflowBps))
		}
	}

	if r.PriceBefore, err = p.Price(); err != nil {
		return fail(err)
	}
	// All trades of a block are measured from where the first one began.
	if after.AnchorHeight != ctx.BlockHeight() {
		after.AnchorHeight, after.AnchorPrice = ctx.BlockHeight(), r.PriceBefore
	}
	reference, err := k.reference(ctx, p, r)
	if err != nil {
		return fail(err)
	}
	if r.PriceAfter, err = after.Price(); err != nil {
		return fail(err)
	}
	if err := within(after, r.PriceAfter, reference); err != nil {
		return fail(err)
	}
	after = follow(ctx, after, r.PriceAfter, reference)
	r.PriceAfter = after.LastPrice
	return after, nil
}

// reference reads the price that trades are compared with. It is nil for a
// guard that declares why it has none.
func (k *Keeper) reference(ctx sdk.Context, p types.Pool, r *types.Receipt) (*sdkmath.Int, error) {
	b := p.Guard.Bounds
	if b.NoReferenceReason != "" {
		return nil, nil
	}
	q, err := market.Price(ctx, k.prices, p.Denoms[0], p.Denoms[1], b.MaxPriceAgeSeconds, 0)
	if err != nil {
		return nil, err
	}
	r.Reference = &types.Reference{Mantissa: q.Mantissa, Scale: q.Scale, ObservedUnixTime: q.ObservedUnixTime}
	price := exact.Capped(q.Mantissa, types.Unit, exact.Pow10(q.Scale))
	if !price.IsPositive() {
		return nil, pledgeway.WithReasons(errorsmod.Wrap(pledgeway.ErrHeld, market.ReasonPriceInvalid), market.ReasonPriceInvalid)
	}
	return &price, nil
}

// within checks a price against the block's anchor and the reference.
func within(p types.Pool, price sdkmath.Int, reference *sdkmath.Int) error {
	b := p.Guard.Bounds
	if d := types.Distance(price, p.AnchorPrice); d.GT(sdkmath.NewInt(int64(b.MaxPriceMoveBps))) {
		return refuse(types.ReasonPriceMove, "the price would be %s bps from where the block began", d)
	}
	if reference == nil {
		return nil
	}
	if d := types.Distance(price, *reference); d.GT(sdkmath.NewInt(int64(b.MaxDivergenceBps))) {
		return refuse(types.ReasonDivergence, "the price would be %s bps from the reference", d)
	}
	return nil
}

// follow moves the center of a concentrated curve towards the average price.
// The move costs the shares some of the invariant, so it happens only while
// retained fees pay for it, and only when the price stays within its bounds.
func follow(ctx sdk.Context, p types.Pool, price sdkmath.Int, reference *sdkmath.Int) types.Pool {
	c := p.Guard.Curve
	if c.Kind != types.CurveKind_CURVE_KIND_PCL {
		p.LastPrice = price
		return p
	}
	// The average uses the price that stood since the last trade, so a price
	// that lasts for less than a block has no weight.
	if passed := ctx.BlockTime().Unix() - p.AverageUnixTime; passed > 0 {
		weight := new(big.Int).Add(big.NewInt(passed), big.NewInt(c.HalfTimeSeconds))
		sum := new(big.Int).Mul(p.LastPrice.BigInt(), big.NewInt(passed))
		sum.Add(sum, new(big.Int).Mul(p.AveragePrice.BigInt(), big.NewInt(c.HalfTimeSeconds)))
		p.AveragePrice, p.AverageUnixTime = sdkmath.NewIntFromBigInt(sum.Quo(sum, weight)), ctx.BlockTime().Unix()
	}
	p.LastPrice = price
	if types.Distance(p.AveragePrice, p.Center).LT(sdkmath.NewInt(int64(c.MinStepBps))) {
		return p
	}
	step := exact.MulDiv(p.Center, sdkmath.NewInt(int64(c.MaxStepBps)), sdkmath.NewInt(types.BasisPoints))
	moved := p.Copy()
	if p.AveragePrice.GT(p.Center) {
		moved.Center = sdkmath.MinInt(p.AveragePrice, p.Center.Add(step))
	} else {
		moved.Center = sdkmath.MaxInt(p.AveragePrice, p.Center.Sub(step))
	}
	if !moved.Center.IsPositive() {
		return p
	}
	left, err := value(moved)
	if err != nil || left.LT(p.MinValue) {
		return p
	}
	now, err := moved.Price()
	if err != nil || within(moved, now, reference) != nil {
		return p
	}
	moved.LastPrice = now
	return moved
}

// trade authorizes, charges and settles a checked price-taking operation.
func (k *Keeper) trade(ctx sdk.Context, p, after types.Pool, s types.Share, r *types.Receipt, amount sdk.Coin) error {
	after, err := k.check(ctx, p, after, r)
	if err != nil {
		return err
	}
	if err := k.authorize(ctx, p, *r, amount); err != nil {
		return err
	}
	op, err := k.charge(ctx, r, true, r.Outflow)
	if err != nil {
		return err
	}
	for _, out := range r.Outflow {
		if !slices.ContainsFunc(op.Charges, func(c operationalrisk.Charge) bool { return c.Measure == out.Denom }) {
			return pledgeway.WithReasons(errorsmod.Wrapf(pledgeway.ErrHeld, "%s: %s has no budget for %s", types.ReasonBudget, r.Action, out.Denom), types.ReasonBudget)
		}
	}
	return k.finish(ctx, p, after, s, r)
}

func positive(name string, amount sdkmath.Int) error {
	if !exact.Positive(amount) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "%s must be positive and at most 2^128", name)
	}
	return nil
}

func atLeast(name string, got, least sdkmath.Int) error {
	if !exact.NotNegative(least) {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "the least %s must be zero or more", name)
	}
	if got.LT(least) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "the operation gives %s %s and not %s", got, name, least)
	}
	return nil
}

func (k *Keeper) swap(ctx sdk.Context, msg *types.MsgSwap) (types.Receipt, error) {
	fail := func(err error) (types.Receipt, error) { return types.Receipt{}, err }
	if err := positive("amount", msg.Amount.Amount); err != nil {
		return fail(err)
	}
	if err := msg.Deadline.Validate(); err != nil {
		return fail(err)
	}
	if msg.Deadline.Reached(ctx) {
		return fail(errorsmod.Wrap(pledgeway.ErrExpired, "the swap came too late"))
	}
	p, err := k.guarded(ctx, msg.Pool, msg.GuardVersion)
	if err != nil {
		return fail(err)
	}
	if err := trading(p); err != nil {
		return fail(err)
	}
	in, err := p.Index(msg.Amount.Denom)
	if err != nil {
		return fail(err)
	}
	r := newReceipt(p, types.ActionSwap, msg.Trader, msg.OperationId)
	after, err := swapped(p, in, msg.Amount.Amount, &r)
	if err != nil {
		return fail(err)
	}
	if err := atLeast(p.Denoms[1-in], r.Received[0].Amount, msg.MinReceived); err != nil {
		return fail(err)
	}
	s, err := k.share(ctx, p, msg.Trader)
	if err != nil {
		return fail(err)
	}
	return r, k.trade(ctx, p, after, s, &r, r.Received[0])
}

func (k *Keeper) addOneSided(ctx sdk.Context, msg *types.MsgAddOneSided) (types.Receipt, error) {
	fail := func(err error) (types.Receipt, error) { return types.Receipt{}, err }
	if err := positive("amount", msg.Amount.Amount); err != nil {
		return fail(err)
	}
	p, err := k.guarded(ctx, msg.Pool, msg.GuardVersion)
	if err != nil {
		return fail(err)
	}
	if err := trading(p); err != nil {
		return fail(err)
	}
	in, err := p.Index(msg.Amount.Denom)
	if err != nil {
		return fail(err)
	}
	r := newReceipt(p, types.ActionAddOneSided, msg.Owner, msg.OperationId)
	after, err := addedOneSided(p, in, msg.Amount.Amount, &r)
	if err != nil {
		return fail(err)
	}
	if err := atLeast("shares", r.Minted, msg.MinShares); err != nil {
		return fail(err)
	}
	// The new shares get nothing of their own fee.
	s, err := k.share(ctx, after, msg.Owner)
	if err != nil {
		return fail(err)
	}
	s.Shares = s.Shares.Add(r.Minted)
	return r, k.trade(ctx, p, after, s, &r, msg.Amount)
}

func (k *Keeper) exitOneSided(ctx sdk.Context, msg *types.MsgExitOneSided) (types.Receipt, error) {
	fail := func(err error) (types.Receipt, error) { return types.Receipt{}, err }
	if err := positive("shares", msg.Shares); err != nil {
		return fail(err)
	}
	p, err := k.guarded(ctx, msg.Pool, msg.GuardVersion)
	if err != nil {
		return fail(err)
	}
	out, err := p.Index(msg.Denom)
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
	r := newReceipt(p, types.ActionExitOneSided, msg.Owner, msg.OperationId)
	after, err := exitedOneSided(p, out, msg.Shares, &r)
	if err != nil {
		return fail(err)
	}
	if err := atLeast(msg.Denom, r.Received[0].Amount, msg.MinReceived); err != nil {
		return fail(err)
	}
	return r, k.trade(ctx, p, after, s, &r, r.Received[0])
}
