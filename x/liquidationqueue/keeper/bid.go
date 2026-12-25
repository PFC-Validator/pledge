package keeper

import (
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/terra-money/core/v2/x/liquidationqueue/types"
	"github.com/terra-money/core/v2/x/pledgeway"
	"github.com/terra-money/core/v2/x/pledgeway/exact"
	"github.com/terra-money/core/v2/x/pledgeway/market"
	policytypes "github.com/terra-money/core/v2/x/policy/types"
)

// CreateQueue opens an empty queue. The queue and its market share a
// namespace, whose owner signs.
func (k *Keeper) CreateQueue(ctx sdk.Context, msg *types.MsgCreateQueue) (string, error) {
	p, err := k.Params.Get(ctx)
	if err != nil {
		return "", err
	}
	namespace, _, err := pledgeway.ParseRef(msg.Id, p.MaxIdLength)
	if err != nil {
		return "", err
	}
	if err := msg.Terms.Validate(p); err != nil {
		return "", err
	}
	if pledgeway.Namespace(msg.Terms.Market) != namespace {
		return "", errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a queue and its market must be in one namespace")
	}
	owner, err := k.policy.NamespaceOwner(ctx, namespace)
	if err != nil {
		return "", err
	}
	if owner.String() != msg.Owner {
		return "", errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q does not own namespace %s", msg.Owner, namespace)
	}
	if has, err := k.Queues.Has(ctx, msg.Id); err != nil {
		return "", err
	} else if has {
		return "", errorsmod.Wrapf(pledgeway.ErrConflict, "queue %s", msg.Id)
	}
	if err := k.policy.ClaimScope(ctx, msg.Id, owner); err != nil {
		return "", err
	}
	zero := sdkmath.ZeroInt()
	q := types.Queue{
		Id: msg.Id, Owner: msg.Owner, Terms: msg.Terms, Custody: k.escrow.Address(msg.Id).String(),
		Waiting: zero, Active: zero, Residual: zero, Collateral: zero, SettlementDust: zero, CollateralDust: zero,
		Deposited: zero, Spent: zero, Returned: zero, Received: zero, Paid: zero, CreatedHeight: ctx.BlockHeight(),
	}
	k.emit(ctx, "QueueCreated", q.Id, attr("market", q.Terms.Market), attr("custody", q.Custody))
	return q.Custody, k.Queues.Set(ctx, q.Id, q)
}

func (k *Keeper) placeBid(ctx sdk.Context, msg *types.MsgPlaceBid) (types.Bid, error) {
	fail := func(err error) (types.Bid, error) { return types.Bid{}, err }
	bidder, err := pledgeway.Address("bidder", msg.Bidder)
	if err != nil {
		return fail(err)
	}
	q, err := k.GetQueue(ctx, msg.Queue)
	if err != nil {
		return fail(err)
	}
	if _, err := q.Terms.Slot(msg.Slot); err != nil {
		return fail(err)
	}
	if msg.Amount.Denom != q.Terms.SettlementDenom || !exact.Positive(msg.Amount.Amount) || msg.Amount.Amount.LT(q.Terms.MinBid) {
		return fail(errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "a bid must be %s%s to 2^128", q.Terms.MinBid, q.Terms.SettlementDenom))
	}
	// The sum bounds every product that a sale computes.
	if q.SettlementOwed().Add(msg.Amount.Amount).GT(exact.MaxAmount()) {
		return fail(errorsmod.Wrap(pledgeway.ErrLimit, "the queue would hold more than 2^128"))
	}
	p, err := k.Params.Get(ctx)
	if err != nil {
		return fail(err)
	}
	open, err := market.Keys(ctx, k.OpenBids, collections.NewPrefixedPairRange[string, uint64](openBids(q.Id, msg.Bidder)), int(p.MaxOpenBids))
	if err != nil {
		return fail(err)
	}
	if len(open) >= int(p.MaxOpenBids) {
		return fail(errorsmod.Wrapf(pledgeway.ErrLimit, "%s already has %d open bids", msg.Bidder, len(open)))
	}
	if _, err := k.policy.Authorize(ctx, policytypes.Action{
		Scope: q.Id, Action: types.ActionBid, Principal: msg.Bidder, Signer: msg.Bidder, Denom: msg.Amount.Denom, Amount: msg.Amount.Amount,
		Recipient: q.Custody, Operation: types.ModuleName + "/" + msg.Bidder + "/" + msg.OperationId,
	}); err != nil {
		return fail(err)
	}
	q.LastBid++
	zero := sdkmath.ZeroInt()
	b := types.Bid{
		Queue: q.Id, Id: q.LastBid, Bidder: msg.Bidder, Slot: msg.Slot, Amount: msg.Amount.Amount,
		Returned: zero, Waiting: zero, Shares: zero, Index: zero, Settled: zero, Claimable: zero, Paid: zero,
	}
	q.Deposited = q.Deposited.Add(b.Amount)
	if err := k.wait(ctx, &q, &b, b.Amount); err != nil {
		return fail(err)
	}
	if err := k.save(ctx, q, b); err != nil {
		return fail(err)
	}
	if err := k.escrow.Receive(ctx, q.Id, bidder, msg.Amount); err != nil {
		return fail(err)
	}
	k.emit(ctx, "BidPlaced", q.Id, attr("bid", id(b.Id)), attr("operation_id", msg.OperationId), attr("bidder", b.Bidder),
		attr("slot", id(uint64(b.Slot))), attr("amount", msg.Amount.String()), attr("active_unix_time", strconv.FormatInt(b.ActiveUnixTime, 10)))
	return b, k.backed(ctx, q)
}

func id(n uint64) string { return strconv.FormatUint(n, 10) }

func (k *Keeper) save(ctx sdk.Context, q types.Queue, b types.Bid) error {
	if err := k.setBid(ctx, b); err != nil {
		return err
	}
	return k.Queues.Set(ctx, q.Id, q)
}

// wait starts a bid's activation clock.
func (k *Keeper) wait(ctx sdk.Context, q *types.Queue, b *types.Bid, amount sdkmath.Int) error {
	b.Waiting, b.ActiveUnixTime = amount, ctx.BlockTime().Unix()+q.Terms.ActivationDelaySeconds
	q.Waiting = q.Waiting.Add(amount)
	return k.Due.Set(ctx, collections.Join3(b.ActiveUnixTime, b.Queue, b.Id))
}

// activate moves a bid's waiting funds into its slot's current round.
func (k *Keeper) activate(ctx sdk.Context, queue string, bid uint64) error {
	q, err := k.GetQueue(ctx, queue)
	if err != nil {
		return err
	}
	b, err := k.getBid(ctx, queue, bid)
	if err != nil {
		return err
	}
	if !b.Waiting.IsPositive() || ctx.BlockTime().Unix() < b.ActiveUnixTime {
		return errorsmod.Wrapf(pledgeway.ErrState, "bid %d is not due", bid)
	}
	r, found, err := k.current(ctx, queue, b.Slot)
	if err != nil {
		return err
	}
	if !found {
		q.LastRound++
		r = types.NewRound(queue, b.Slot, q.LastRound)
		if err := k.Current.Set(ctx, collections.Join(queue, b.Slot), r.Round); err != nil {
			return err
		}
	}
	amount := b.Waiting
	q.Waiting, q.Active, b.Waiting = q.Waiting.Sub(amount), q.Active.Add(amount), sdkmath.ZeroInt()
	b.Round, b.Index, b.Settled, b.Shares = r.Round, r.Start(), sdkmath.ZeroInt(), r.Join(amount)
	if !b.Shares.IsPositive() {
		return errorsmod.Wrapf(sdkerrors.ErrLogic, "bid %d has no part of its round", bid)
	}
	if err := k.Due.Remove(ctx, collections.Join3(b.ActiveUnixTime, queue, bid)); err != nil {
		return err
	}
	if err := k.setRound(ctx, &q, r); err != nil {
		return err
	}
	k.emit(ctx, "BidActivated", queue, attr("bid", id(bid)), attr("slot", id(uint64(b.Slot))), attr("round", id(b.Round)), attr("amount", amount.String()))
	return k.save(ctx, q, b)
}

// BeginBlocker activates the bids that are due, the oldest first.
func (k *Keeper) BeginBlocker(ctx sdk.Context) error {
	p, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	due, err := market.Keys(ctx, k.Due, collections.NewPrefixUntilTripleRange[int64, string, uint64](ctx.BlockTime().Unix()), int(p.MaxBlockActivations))
	if err != nil {
		return err
	}
	for _, d := range due {
		if err := market.Atomic(ctx, func(ctx sdk.Context) error { return k.activate(ctx, d.K2(), d.K3()) }); err != nil {
			// A block must not fail, and the bid must not hold up the ones
			// behind it. Its owner can still activate or retract it.
			ctx.Logger().Error("cannot activate a bid", "queue", d.K2(), "bid", d.K3(), "err", err)
			k.emit(ctx, "BidActivationFailed", d.K2(), attr("bid", id(d.K3())))
			if err := k.Due.Remove(ctx, d); err != nil {
				return err
			}
		}
	}
	return nil
}

// take settles a bid's round so far and takes unspent funds out of it. A zero
// amount takes everything. The funds are the caller's to place.
func (k *Keeper) take(ctx sdk.Context, q *types.Queue, b *types.Bid, amount sdkmath.Int) (sdkmath.Int, error) {
	fail := func(err error) (sdkmath.Int, error) { return sdkmath.Int{}, err }
	if b.Waiting.IsPositive() {
		if amount.IsZero() {
			amount = b.Waiting
		}
		if err := k.leaves(*q, b.Waiting, amount); err != nil {
			return fail(err)
		}
		b.Waiting, q.Waiting = b.Waiting.Sub(amount), q.Waiting.Sub(amount)
		if b.Waiting.IsZero() {
			return amount, k.Due.Remove(ctx, collections.Join3(b.ActiveUnixTime, b.Queue, b.Id))
		}
		return amount, nil
	}
	if b.Shares.IsZero() {
		return fail(errorsmod.Wrapf(pledgeway.ErrState, "bid %d has nothing unspent", b.Id))
	}
	r, err := k.Rounds.Get(ctx, collections.Join3(b.Queue, b.Slot, b.Round))
	if err != nil {
		return fail(err)
	}
	unspent := r.Unspent(b.Shares)
	if amount.IsZero() {
		amount = unspent
	}
	if amount.LT(unspent) {
		r.Split(b)
	} else {
		r.Settle(b)
	}
	if err := k.leaves(*q, unspent, amount); err != nil {
		return fail(err)
	}
	b.Shares = b.Shares.Sub(r.Leave(b.Shares, amount))
	if r.Over {
		q.Residual = q.Residual.Sub(amount)
	} else {
		q.Active = q.Active.Sub(amount)
	}
	return amount, k.setRound(ctx, q, r)
}

// leaves checks that a bid keeps nothing or enough to count as one.
func (k *Keeper) leaves(q types.Queue, unspent, amount sdkmath.Int) error {
	if rest := unspent.Sub(amount); rest.IsNegative() || rest.IsPositive() && rest.LT(q.Terms.MinBid) {
		return errorsmod.Wrapf(pledgeway.ErrInsufficient, "the bid has %s unspent and must keep nothing or at least %s", unspent, q.Terms.MinBid)
	}
	return nil
}

func (k *Keeper) ownBid(ctx sdk.Context, queue string, bid uint64, bidder string) (types.Queue, types.Bid, error) {
	q, err := k.GetQueue(ctx, queue)
	if err != nil {
		return q, types.Bid{}, err
	}
	b, err := k.getBid(ctx, queue, bid)
	if err == nil && b.Bidder != bidder {
		err = errorsmod.Wrapf(pledgeway.ErrUnauthorized, "%.80q did not place bid %d", bidder, bid)
	}
	return q, b, err
}

func (k *Keeper) retractBid(ctx sdk.Context, msg *types.MsgRetractBid) (sdkmath.Int, error) {
	fail := func(err error) (sdkmath.Int, error) { return sdkmath.Int{}, err }
	if !exact.NotNegative(msg.Amount) {
		return fail(errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "amount must be zero or more"))
	}
	q, b, err := k.ownBid(ctx, msg.Queue, msg.Bid, msg.Bidder)
	if err != nil {
		return fail(err)
	}
	amount, err := k.take(ctx, &q, &b, msg.Amount)
	if err != nil {
		return fail(err)
	}
	b.Returned, q.Returned = b.Returned.Add(amount), q.Returned.Add(amount)
	if err := k.pay(ctx, q, b, msg.Bidder, sdkmath.ZeroInt(), amount); err != nil {
		return fail(err)
	}
	k.emit(ctx, "BidRetracted", q.Id, attr("bid", id(b.Id)), attr("operation_id", msg.OperationId), attr("returned", amount.String()))
	return amount, nil
}

// pay saves the records and then sends a bidder what they were lowered by.
func (k *Keeper) pay(ctx sdk.Context, q types.Queue, b types.Bid, signer string, collateral, settlement sdkmath.Int) error {
	if err := k.save(ctx, q, b); err != nil {
		return err
	}
	to, err := pledgeway.Address("bidder", b.Bidder)
	if err != nil {
		return err
	}
	for _, c := range []sdk.Coin{{Denom: q.Terms.CollateralDenom, Amount: collateral}, {Denom: q.Terms.SettlementDenom, Amount: settlement}} {
		if err := market.Payout(ctx, k.policy, types.ActionPayout, b.Bidder, signer, c); err != nil {
			return err
		}
		if err := k.escrow.Pay(ctx, q.Id, to, c); err != nil {
			return err
		}
	}
	return k.backed(ctx, q)
}

func (k *Keeper) repriceBid(ctx sdk.Context, msg *types.MsgRepriceBid) (types.Bid, error) {
	fail := func(err error) (types.Bid, error) { return types.Bid{}, err }
	q, b, err := k.ownBid(ctx, msg.Queue, msg.Bid, msg.Bidder)
	if err != nil {
		return fail(err)
	}
	if _, err := q.Terms.Slot(msg.Slot); err != nil {
		return fail(err)
	}
	amount, err := k.take(ctx, &q, &b, sdkmath.ZeroInt())
	if err != nil {
		return fail(err)
	}
	if amount.LT(q.Terms.MinBid) {
		return fail(errorsmod.Wrapf(pledgeway.ErrInsufficient, "a bid needs at least %s, and %s is unspent", q.Terms.MinBid, amount))
	}
	b.Slot = msg.Slot
	if err := k.wait(ctx, &q, &b, amount); err != nil {
		return fail(err)
	}
	k.emit(ctx, "BidRepriced", q.Id, attr("bid", id(b.Id)), attr("operation_id", msg.OperationId), attr("slot", id(uint64(b.Slot))), attr("amount", amount.String()))
	return b, k.save(ctx, q, b)
}

// ClaimCollateral pays what a bid has earned. It needs no operation ID: what
// was paid is no longer claimable.
func (k *Keeper) ClaimCollateral(ctx sdk.Context, msg *types.MsgClaimCollateral) (collateral, returned sdkmath.Int, err error) {
	fail := func(err error) (sdkmath.Int, sdkmath.Int, error) { return sdkmath.Int{}, sdkmath.Int{}, err }
	if _, err := pledgeway.Address("signer", msg.Signer); err != nil {
		return fail(err)
	}
	q, err := k.GetQueue(ctx, msg.Queue)
	if err != nil {
		return fail(err)
	}
	b, err := k.getBid(ctx, msg.Queue, msg.Bid)
	if err != nil {
		return fail(err)
	}
	returned = sdkmath.ZeroInt()
	if b.Shares.IsPositive() {
		r, err := k.Rounds.Get(ctx, collections.Join3(b.Queue, b.Slot, b.Round))
		if err != nil {
			return fail(err)
		}
		r.Settle(&b)
		if r.Over {
			returned = r.Unspent(b.Shares)
			r.Leave(b.Shares, returned)
			b.Shares, b.Returned = sdkmath.ZeroInt(), b.Returned.Add(returned)
			q.Residual, q.Returned = q.Residual.Sub(returned), q.Returned.Add(returned)
		}
		if err := k.setRound(ctx, &q, r); err != nil {
			return fail(err)
		}
	}
	collateral = b.Claimable
	if collateral.IsZero() && returned.IsZero() && b.Open() {
		return fail(errorsmod.Wrapf(pledgeway.ErrState, "bid %d has nothing to claim", b.Id))
	}
	b.Claimable, b.Paid = sdkmath.ZeroInt(), b.Paid.Add(collateral)
	q.Collateral, q.Paid = q.Collateral.Sub(collateral), q.Paid.Add(collateral)
	if err := k.pay(ctx, q, b, msg.Signer, collateral, returned); err != nil {
		return fail(err)
	}
	k.emit(ctx, "CollateralClaimed", q.Id, attr("bid", id(b.Id)), attr("bidder", b.Bidder), attr("collateral", collateral.String()), attr("returned", returned.String()))
	return collateral, returned, nil
}
