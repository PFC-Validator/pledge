package keeper

import (
	"bytes"
	"encoding/hex"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	"github.com/terra-money/core/v2/x/poolguard/types"
)

// load returns a pool under the guard that applies now. Everything that uses a
// pool starts here, so a replaced guard cannot let anything through after its
// last block.
func (k *Keeper) load(ctx sdk.Context, id string) (types.Pool, error) {
	p, err := k.GetPool(ctx, id)
	if err != nil {
		return p, err
	}
	next, found, err := market.Lookup(ctx, k.Pending, id)
	if err != nil || !found || !next.Approved || ctx.BlockHeight() < next.EffectiveHeight {
		return p, err
	}
	version := strconv.FormatUint(next.Guard.Version, 10)
	if err := k.Pending.Remove(ctx, id); err != nil {
		return p, err
	}
	if err := k.Due.Remove(ctx, collections.Join(next.EffectiveHeight, id)); err != nil {
		return p, err
	}
	moved, err := migrate(ctx, p, next.Guard)
	if err != nil {
		// The pool goes on under the guard it has.
		ctx.Logger().Error("cannot change a pool's guard", "pool", id, "version", next.Guard.Version, "err", err)
		emit(ctx, "GuardFailed", id, attr("version", version))
		return p, nil
	}
	if err := k.Guards.Set(ctx, collections.Join(id, next.Guard.Version), types.GuardRecord{Pool: id, Guard: next.Guard}); err != nil {
		return p, err
	}
	emit(ctx, "GuardApplied", id, attr("version", version), attr("commitment", hex.EncodeToString(next.Commitment)))
	return moved, k.Pools.Set(ctx, id, moved)
}

// migrate puts a pool under another guard. Reserves, shares, fees and receipts
// stay as they are, and so does the scope with its budgets and restrictions,
// because its ID is the pool's. The price must not jump.
func migrate(ctx sdk.Context, p types.Pool, next types.Guard) (types.Pool, error) {
	m := p.Copy()
	was := p.Guard.Curve.Kind
	m.Guard = next
	if p.Shares.IsZero() {
		return recentered(m, types.Unit), nil
	}
	price, err := p.Price()
	if err != nil {
		return p, err
	}
	if next.Curve.Kind != types.CurveKind_CURVE_KIND_PCL {
		m.Center = types.Unit
	} else if was != types.CurveKind_CURVE_KIND_PCL {
		m.Center, m.AveragePrice, m.LastPrice, m.AverageUnixTime = price, price, price, ctx.BlockTime().Unix()
	}
	after, err := m.Price()
	if err != nil {
		return p, err
	}
	if d := types.Distance(after, price); d.GT(sdkmath.NewInt(int64(next.Bounds.MaxPriceMoveBps))) {
		return p, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the new curve would move the price by %s bps", d)
	}
	for i, floor := range next.Bounds.MinReserves {
		if m.Reserves[i].LT(floor) {
			return p, errorsmod.Wrapf(pledgeway.ErrNotAllowed, "the reserve of %s is below the new floor", m.Denoms[i])
		}
	}
	value, err := value(m)
	if err != nil {
		return p, err
	}
	if was != types.CurveKind_CURVE_KIND_PCL || value.LT(m.MinValue) {
		m.MinValue = value
	}
	return m, nil
}

// recentered starts the prices of a pool.
func recentered(p types.Pool, price sdkmath.Int) types.Pool {
	p.Center, p.AveragePrice, p.LastPrice = price, price, price
	if p.Guard.Curve.Kind != types.CurveKind_CURVE_KIND_PCL {
		p.Center = types.Unit
	}
	return p
}

// value is what a share is worth in geometric mean.
func value(p types.Pool) (sdkmath.Int, error) {
	c := p.At()
	d, _, err := c.Invariant(p.Big())
	if err != nil {
		return sdkmath.Int{}, errorsmod.Wrap(pledgeway.ErrState, err.Error())
	}
	v := c.Value(d, p.Shares.BigInt())
	if v.BitLen() > 250 {
		return sdkmath.Int{}, errorsmod.Wrap(pledgeway.ErrLimit, "the value of a share is out of range")
	}
	return sdkmath.NewIntFromBigInt(v), nil
}

// BeginBlocker applies a bounded number of guards that are due. The next use of
// a pool applies the ones that are left over.
func (k *Keeper) BeginBlocker(ctx sdk.Context) error {
	p, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	due, err := market.Keys(ctx, k.Due, collections.NewPrefixUntilPairRange[int64, string](ctx.BlockHeight()), int(p.MaxBlockGuards))
	if err != nil {
		return err
	}
	for _, d := range due {
		if _, err := k.load(ctx, d.K2()); err != nil {
			return err
		}
	}
	return nil
}

func (k *Keeper) createPool(ctx sdk.Context, msg *types.MsgCreatePool) (string, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return "", err
	}
	namespace, _, err := pledgeway.ParseRef(msg.Id, params.MaxIdLength)
	if err != nil {
		return "", err
	}
	if err := types.ValidateSetup(params, msg.Owner, msg.GuardAuthority, msg.Denoms, msg.NoticeBlocks); err != nil {
		return "", err
	}
	g := types.Guard{Version: 1, Curve: msg.Curve, Bounds: msg.Bounds}
	if err := g.Validate(params); err != nil {
		return "", err
	}
	owner, err := k.policy.NamespaceOwner(ctx, namespace)
	if err != nil {
		return "", err
	}
	if owner.String() != msg.Owner {
		return "", errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own namespace %s", msg.Owner, namespace)
	}
	if has, err := k.Pools.Has(ctx, msg.Id); err != nil {
		return "", err
	} else if has {
		return "", errorsmod.Wrapf(pledgeway.ErrConflict, "pool %s", msg.Id)
	}
	if err := k.policy.ClaimScope(ctx, msg.Id, owner); err != nil {
		return "", err
	}
	zero := sdkmath.ZeroInt()
	two := func() []sdkmath.Int { return []sdkmath.Int{zero, zero} }
	p := recentered(types.Pool{
		Id: msg.Id, Owner: msg.Owner, GuardAuthority: msg.GuardAuthority, NoticeBlocks: msg.NoticeBlocks, Denoms: msg.Denoms, Guard: g,
		Custody: k.escrow.Address(msg.Id).String(), Reserves: two(), Fees: two(), FeeIndex: two(), Losses: two(), Shares: zero,
		MinValue: zero, AnchorPrice: zero, LastGuard: 1, CreatedHeight: ctx.BlockHeight(),
	}, types.Unit)
	if err := k.Guards.Set(ctx, collections.Join(p.Id, g.Version), types.GuardRecord{Pool: p.Id, Guard: g}); err != nil {
		return "", err
	}
	emit(ctx, "PoolCreated", p.Id, attr("owner", p.Owner), attr("custody", p.Custody), attr("curve", g.Curve.Kind.String()))
	return p.Custody, k.Pools.Set(ctx, p.Id, p)
}

func (k *Keeper) proposeGuard(ctx sdk.Context, msg *types.MsgProposeGuard) (types.PendingGuard, error) {
	fail := func(err error) (types.PendingGuard, error) { return types.PendingGuard{}, err }
	p, err := k.load(ctx, msg.Pool)
	if err != nil {
		return fail(err)
	}
	if msg.Owner != p.Owner {
		return fail(errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own pool %s", msg.Owner, p.Id))
	}
	if has, err := k.Pending.Has(ctx, p.Id); err != nil {
		return fail(err)
	} else if has {
		return fail(errorsmod.Wrapf(pledgeway.ErrState, "pool %s has a pending guard, which has to be cancelled first", p.Id))
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return fail(err)
	}
	p.LastGuard++
	next := types.PendingGuard{Pool: p.Id, Guard: types.Guard{Version: p.LastGuard, Curve: msg.Curve, Bounds: msg.Bounds}}
	if err := next.Guard.Validate(params); err != nil {
		return fail(err)
	}
	if next.Commitment, err = next.Guard.Digest(ctx.ChainID(), p.Id); err != nil {
		return fail(err)
	}
	if err := k.Pending.Set(ctx, p.Id, next); err != nil {
		return fail(err)
	}
	emit(ctx, "GuardProposed", p.Id, attr("version", strconv.FormatUint(p.LastGuard, 10)), attr("commitment", hex.EncodeToString(next.Commitment)))
	return next, k.Pools.Set(ctx, p.Id, p)
}

func (k *Keeper) approveGuard(ctx sdk.Context, msg *types.MsgApproveGuard) error {
	p, err := k.load(ctx, msg.Pool)
	if err != nil {
		return err
	}
	if msg.GuardAuthority != p.GuardAuthority {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q is not the guard authority of pool %s", msg.GuardAuthority, p.Id)
	}
	next, err := k.Pending.Get(ctx, p.Id)
	if err != nil {
		return market.NotFound(err, "pending guard of pool", p.Id)
	}
	if next.Approved {
		return errorsmod.Wrap(pledgeway.ErrState, "the guard is already approved")
	}
	if !bytes.Equal(next.Commitment, msg.Commitment) {
		return errorsmod.Wrap(pledgeway.ErrConflict, "the approval names another guard")
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	earliest := ctx.BlockHeight() + int64(p.NoticeBlocks)
	if msg.EffectiveHeight < earliest || msg.EffectiveHeight > earliest+int64(params.MaxNoticeBlocks) {
		return errorsmod.Wrapf(pledgeway.ErrLimit, "effective_height must be %d to %d", earliest, earliest+int64(params.MaxNoticeBlocks))
	}
	// It has to work on the state of today. Whether it still does is checked
	// again when it applies.
	if _, err := migrate(ctx, p, next.Guard); err != nil {
		return err
	}
	next.Approved, next.EffectiveHeight = true, msg.EffectiveHeight
	if err := k.Due.Set(ctx, collections.Join(next.EffectiveHeight, p.Id)); err != nil {
		return err
	}
	emit(ctx, "GuardApproved", p.Id, attr("version", strconv.FormatUint(next.Guard.Version, 10)), attr("effective_height", strconv.FormatInt(next.EffectiveHeight, 10)))
	return k.Pending.Set(ctx, p.Id, next)
}

func (k *Keeper) cancelGuard(ctx sdk.Context, msg *types.MsgCancelGuard) error {
	p, err := k.load(ctx, msg.Pool)
	if err != nil {
		return err
	}
	if msg.Signer != p.Owner && msg.Signer != p.GuardAuthority {
		return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q cannot cancel a guard of pool %s", msg.Signer, p.Id)
	}
	next, err := k.Pending.Get(ctx, p.Id)
	if err != nil {
		return market.NotFound(err, "pending guard of pool", p.Id)
	}
	if next.Approved {
		if err := k.Due.Remove(ctx, collections.Join(next.EffectiveHeight, p.Id)); err != nil {
			return err
		}
	}
	emit(ctx, "GuardCancelled", p.Id, attr("version", strconv.FormatUint(next.Guard.Version, 10)))
	return k.Pending.Remove(ctx, p.Id)
}
