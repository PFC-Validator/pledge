package keeper

import (
	"errors"
	"math"
	"slices"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/expected"
	"github.com/terra-money/core/v2/x/vaults/types"
)

func (k *Keeper) shares(ctx sdk.Context, pool, owner string) (types.Shares, error) {
	s, err := k.Shares.Get(ctx, collections.Join(pool, owner))
	if errors.Is(err, collections.ErrNotFound) {
		return types.Shares{Pool: pool, Owner: owner, Amount: zero(), Locked: zero()}, nil
	}
	return s, err
}

// changeShares adds to what an owner has and has locked.
func (k *Keeper) changeShares(ctx sdk.Context, pool, owner string, amount, locked sdkmath.Int) error {
	s, err := k.shares(ctx, pool, owner)
	if err != nil {
		return err
	}
	s.Amount, s.Locked = s.Amount.Add(amount), s.Locked.Add(locked)
	if s.Locked.IsNegative() || s.Amount.LT(s.Locked) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "%s does not have that many free shares of pool %s", owner, pool)
	}
	key := collections.Join(pool, owner)
	if s.Amount.IsZero() {
		return k.Shares.Remove(ctx, key)
	}
	return k.Shares.Set(ctx, key, s)
}

func queueOf(r types.Request) queueKey { return collections.Join3(r.Pool, int32(r.Kind), r.Id) }

// setRequest stores a request and keeps its indexes.
func (k *Keeper) setRequest(ctx sdk.Context, r types.Request) error {
	if err := k.Requests.Set(ctx, collections.Join(r.Pool, r.Id), r); err != nil {
		return err
	}
	owner := collections.Join3(r.Pool, r.Owner, r.Id)
	if r.IsOpen() {
		if err := k.OpenByOwner.Set(ctx, owner); err != nil {
			return err
		}
	} else if err := k.OpenByOwner.Remove(ctx, owner); err != nil {
		return err
	}
	if !r.IsPending() {
		return k.Queue.Remove(ctx, queueOf(r))
	}
	if err := k.Queue.Set(ctx, queueOf(r)); err != nil {
		return err
	}
	return k.WaitingPools.Set(ctx, r.Pool)
}

func (k *Keeper) request(ctx sdk.Context, pool string, id uint64) (types.Request, error) {
	r, err := k.Requests.Get(ctx, collections.Join(pool, id))
	return r, notFound(err, "request %d of pool %.260q", id, pool)
}

// head returns the first pending request of a kind.
func (k *Keeper) head(ctx sdk.Context, pool string, kind types.RequestKind) (types.Request, bool, error) {
	it, err := k.Queue.Iterate(ctx, collections.NewSuperPrefixedTripleRange[string, int32, uint64](pool, int32(kind)))
	if err != nil {
		return types.Request{}, false, err
	}
	defer it.Close()
	if !it.Valid() {
		return types.Request{}, false, nil
	}
	key, err := it.Key()
	if err != nil {
		return types.Request{}, false, err
	}
	r, err := k.request(ctx, pool, key.K3())
	return r, err == nil, err
}

// exitsWait reports whether an exit is due that could not be paid. Such exits
// come before loans and purchases.
func (k *Keeper) exitsWait(ctx sdk.Context, p types.Pool) error {
	r, found, err := k.head(ctx, p.Id, types.RequestKind_REQUEST_KIND_EXIT)
	if err == nil && found && r.DueUnixTime <= ctx.BlockTime().Unix() {
		err = errorsmod.Wrapf(pledgeway.ErrState, "exit %d of pool %s is due first", r.Id, p.Id)
	}
	return err
}

// openRequest adds a request to its queue. An immediate one can settle in this
// transaction. Any other settles at a price that nobody can know yet.
func (k *Keeper) openRequest(ctx sdk.Context, p *types.Pool, r types.Request, notice int64) (types.Request, bool, error) {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return r, false, err
	}
	open := 0
	if err := k.OpenByOwner.Walk(ctx, collections.NewSuperPrefixedTripleRange[string, string, uint64](p.Id, r.Owner), func(ownerKey) (bool, error) {
		open++
		return open >= int(params.MaxOpenRequests), nil
	}); err != nil {
		return r, false, err
	}
	if open >= int(params.MaxOpenRequests) {
		return r, false, errorsmod.Wrapf(pledgeway.ErrLimit, "%s has %d open requests in pool %s", r.Owner, open, p.Id)
	}
	_, waiting, err := k.head(ctx, p.Id, r.Kind)
	if err != nil {
		return r, false, err
	}
	_, _, unpriced := k.value(ctx, *p)
	immediate := notice == 0 && !waiting && !p.IsPriced() && unpriced == nil
	if !immediate {
		notice = max(notice, 1)
	}
	p.LastRequest++
	r.Pool, r.Id, r.State = p.Id, p.LastRequest, types.RequestState_REQUEST_STATE_PENDING
	r.Remaining, r.Out, r.Payable, r.Paid = r.Amount, zero(), zero(), zero()
	r.RequestedUnixTime = ctx.BlockTime().Unix()
	r.DueUnixTime = r.RequestedUnixTime + notice
	event := types.EventDepositRequested
	if r.Kind == types.RequestKind_REQUEST_KIND_EXIT {
		event = types.EventExitRequested
	}
	emit(ctx, event, p.Id,
		attribute(types.AttributeRequest, strconv.FormatUint(r.Id, 10)),
		attribute(types.AttributeOperationID, r.OperationId),
		attribute(types.AttributeOwner, r.Owner),
		attribute(types.AttributeAmount, r.Amount.String()),
		attribute(types.AttributeDue, strconv.FormatInt(r.DueUnixTime, 10)))
	return r, immediate, nil
}

// Deposit takes coins and gives shares for them, now or at the next price.
func (k *Keeper) Deposit(ctx sdk.Context, msg *types.MsgDeposit) (*types.MsgDepositResponse, error) {
	if err := errors.Join(types.ValidateAmount(msg.Amount.Amount), types.ValidateBound(msg.MinShares)); err != nil {
		return nil, err
	}
	res := &types.MsgDepositResponse{Shares: zero()}
	err := k.once(ctx, msg.Owner, msg.OperationId, msg, res, func(ctx sdk.Context) error {
		p, err := k.pool(ctx, msg.Pool)
		if err != nil {
			return err
		}
		switch {
		case msg.Amount.Denom != p.Terms.Denom:
			return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "pool %s takes %s", p.Id, p.Terms.Denom)
		case p.DepositsClosed:
			return errorsmod.Wrapf(pledgeway.ErrState, "deposits to pool %s are closed", p.Id)
		case msg.Amount.Amount.LT(p.Terms.MinDeposit):
			return errorsmod.Wrapf(pledgeway.ErrLimit, "pool %s takes at least %s", p.Id, p.Terms.MinDeposit)
		}
		if err := k.authorize(ctx, p.Id, expected.ActionVaultDeposit, msg.Owner, types.CustodyAddress().String(), msg.Amount, msg.Owner+"/"+msg.OperationId); err != nil {
			return err
		}
		r, immediate, err := k.openRequest(ctx, &p, types.Request{
			Owner: msg.Owner, Kind: types.RequestKind_REQUEST_KIND_DEPOSIT, Amount: msg.Amount.Amount, MinOut: msg.MinShares, OperationId: msg.OperationId,
		}, 0)
		if err != nil {
			return err
		}
		if err := k.collect(ctx, &p, msg.Owner, msg.Amount); err != nil {
			return err
		}
		p.PendingDeposits = p.PendingDeposits.Add(msg.Amount.Amount)
		if immediate {
			v, _, err := k.value(ctx, p)
			if err != nil {
				return err
			}
			if err := k.settleDeposit(ctx, &p, &r, &v); err != nil {
				return err
			}
		}
		res.Request, res.Shares = r.Id, r.Out
		return errors.Join(k.setRequest(ctx, r), k.setPool(ctx, p))
	})
	return res, err
}

// Redeem locks shares until they are paid. They share the pool's gains and
// losses until then.
func (k *Keeper) Redeem(ctx sdk.Context, msg *types.MsgRedeem) (*types.MsgRedeemResponse, error) {
	if err := errors.Join(types.ValidateShares(msg.Shares), types.ValidateBound(msg.MinAmount)); err != nil {
		return nil, err
	}
	res := &types.MsgRedeemResponse{SettledShares: zero(), Amount: zero()}
	err := k.once(ctx, msg.Owner, msg.OperationId, msg, res, func(ctx sdk.Context) error {
		p, err := k.pool(ctx, msg.Pool)
		if err != nil {
			return err
		}
		if err := k.changeShares(ctx, p.Id, msg.Owner, zero(), msg.Shares); err != nil {
			return err
		}
		r, immediate, err := k.openRequest(ctx, &p, types.Request{
			Owner: msg.Owner, Kind: types.RequestKind_REQUEST_KIND_EXIT, Amount: msg.Shares, MinOut: msg.MinAmount, OperationId: msg.OperationId,
		}, p.Terms.ExitDelaySeconds)
		if err != nil {
			return err
		}
		if immediate {
			v, _, err := k.value(ctx, p)
			if err != nil {
				return err
			}
			if err := k.settleExit(ctx, &p, &r, &v); err != nil {
				return err
			}
			if err := k.payRequest(ctx, &p, &r); err != nil {
				return err
			}
		}
		res.Request, res.SettledShares, res.Amount = r.Id, r.Amount.Sub(r.Remaining), r.Out
		return errors.Join(k.setRequest(ctx, r), k.setPool(ctx, p))
	})
	return res, err
}

// RedeemInKind pays an owner's part of every asset. It compares no values, so
// it cannot be used against a wrong price and needs neither a price nor
// notice. Loans cannot be handed out, so there may be none.
//
// Exits that are due are settled first, as at the end of the block, so that
// they get the cash that waits for them. Any that still wait, for a price or
// for more cash, stop nobody. Their shares count like all others, so their part
// of every asset stays in the pool, whoever goes first.
func (k *Keeper) RedeemInKind(ctx sdk.Context, msg *types.MsgRedeemInKind) (*types.MsgRedeemInKindResponse, error) {
	if err := types.ValidateShares(msg.Shares); err != nil {
		return nil, err
	}
	res := new(types.MsgRedeemInKindResponse)
	err := k.once(ctx, msg.Owner, msg.OperationId, msg, res, func(ctx sdk.Context) error {
		p, err := k.pool(ctx, msg.Pool)
		if err != nil {
			return err
		}
		if !p.Principal.IsZero() {
			return errorsmod.Wrapf(pledgeway.ErrState, "pool %s has loans", p.Id)
		}
		if err := k.settleBefore(ctx, p.Id); err != nil {
			return err
		}
		if p, err = k.pool(ctx, p.Id); err != nil {
			return err
		}
		denoms := p.Terms.Denoms()
		for i, c := range msg.MinAmounts {
			if c.Amount.IsNil() || !slices.Contains(denoms, c.Denom) || slices.ContainsFunc(msg.MinAmounts[:i], func(o sdk.Coin) bool { return o.Denom == c.Denom }) {
				return errorsmod.Wrapf(pledgeway.ErrNotAllowed, "pool %s has no one asset %.80q", p.Id, c.Denom)
			}
		}
		for _, denom := range denoms {
			held := &p.Cash
			if i := p.HoldingIndex(denom); i >= 0 {
				held = &p.Holdings[i].Amount
			}
			part, err := p.PartOf(msg.Shares, *held)
			if err != nil {
				return err
			}
			for _, c := range msg.MinAmounts {
				if c.Denom == denom && part.LT(c.Amount) {
					return errorsmod.Wrapf(pledgeway.ErrInsufficient, "the shares get %s%s, not %s", part, denom, c)
				}
			}
			if part.IsPositive() {
				*held = held.Sub(part)
				res.Amounts = append(res.Amounts, sdk.NewCoin(denom, part))
			}
		}
		if len(res.Amounts) == 0 {
			return errorsmod.Wrap(pledgeway.ErrInsufficient, "the shares are worth nothing")
		}
		if err := k.changeShares(ctx, p.Id, msg.Owner, msg.Shares.Neg(), zero()); err != nil {
			return err
		}
		p.TotalShares = p.TotalShares.Sub(msg.Shares)
		for _, c := range res.Amounts {
			if err := k.authorize(ctx, p.Id, expected.ActionVaultRedeem, msg.Owner, msg.Owner, c, msg.Owner+"/"+msg.OperationId+"/"+c.Denom); err != nil {
				return err
			}
			if err := k.pay(ctx, &p, msg.Owner, c); err != nil {
				return err
			}
		}
		emit(ctx, types.EventRedeemedInKind, p.Id,
			attribute(types.AttributeOperationID, msg.OperationId),
			attribute(types.AttributeOwner, msg.Owner),
			attribute(types.AttributeShares, msg.Shares.String()),
			attribute(types.AttributeAmount, sdk.Coins(res.Amounts).String()))
		return k.setPool(ctx, p)
	})
	return res, err
}

// settleBefore settles what is due in a pool. A pool that cannot be settled
// stays as it was, because the way out in kind must not depend on that.
func (k *Keeper) settleBefore(ctx sdk.Context, id string) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if err := atomic(ctx, func(ctx sdk.Context) error {
		_, err := k.settlePool(ctx, id, int(params.MaxBlockSettlements), params.PaymentGas)
		return err
	}); err != nil {
		ctx.Logger().Error("cannot settle a pool", "pool", id, "error", err)
	}
	return nil
}

// CancelRequest gives back what has not settled. A request that could settle
// at the prices there are now stays, because its owner could otherwise choose
// between the price and none.
func (k *Keeper) CancelRequest(ctx sdk.Context, msg *types.MsgCancelRequest) (returned sdkmath.Int, err error) {
	err = atomic(ctx, func(ctx sdk.Context) error {
		r, err := k.request(ctx, msg.Pool, msg.Request)
		if err != nil {
			return err
		}
		if r.Owner != msg.Owner {
			return errorsmod.Wrapf(pledgeway.ErrUnauthorized, "request %d is not %.80q's", r.Id, msg.Owner)
		}
		if !r.IsPending() {
			return errorsmod.Wrapf(pledgeway.ErrState, "request %d is not pending", r.Id)
		}
		if settles, err := k.settlesNow(ctx, r); err != nil {
			return err
		} else if settles {
			return errorsmod.Wrapf(pledgeway.ErrState, "the price of request %d is known", r.Id)
		}
		p, err := k.pool(ctx, r.Pool)
		if err != nil {
			return err
		}
		returned = r.Remaining
		r.State = types.RequestState_REQUEST_STATE_CANCELLED
		if err := k.giveBack(ctx, &p, &r, "cancelled"); err != nil {
			return err
		}
		if err := k.payRequest(ctx, &p, &r); err != nil {
			return err
		}
		return errors.Join(k.setRequest(ctx, r), k.setPool(ctx, p))
	})
	return returned, err
}

// settlesNow tries out whether a request would settle now if the block had no
// limits. A pool that cannot be settled keeps nobody from leaving the queue.
func (k *Keeper) settlesNow(ctx sdk.Context, r types.Request) (bool, error) {
	trial, _ := ctx.CacheContext()
	if _, err := k.settlePool(trial, r.Pool, math.MaxInt, 0); err != nil {
		return false, nil
	}
	after, err := k.request(trial, r.Pool, r.Id)
	return !after.IsPending() || !after.Remaining.Equal(r.Remaining), err
}

// Claim pays what an earlier attempt could not.
func (k *Keeper) Claim(ctx sdk.Context, msg *types.MsgClaim) (paid sdkmath.Int, err error) {
	err = atomic(ctx, func(ctx sdk.Context) error {
		p, err := k.pool(ctx, msg.Pool)
		if err != nil {
			return err
		}
		r, err := k.request(ctx, msg.Pool, msg.Request)
		if err != nil {
			return err
		}
		if paid = r.Payable; !paid.IsPositive() {
			return errorsmod.Wrapf(pledgeway.ErrState, "request %d has nothing to pay", r.Id)
		}
		if err := k.payRequest(ctx, &p, &r); err != nil {
			return err
		}
		return errors.Join(k.setRequest(ctx, r), k.setPool(ctx, p))
	})
	return paid, err
}
